// Package wlrcache owns the WorkloadRecommendation lifecycle. Every write goes
// through it, and so does every verdict on a stored object; callers never patch
// a WorkloadRecommendation themselves, so which writer owns which field is
// decided in one place:
//
//   - Request is the webhook's ask for an identity it admits a pod of: it
//     creates the object when absent, with the pod's container snapshot.
//   - Ensure is the governing Policy's claim on a live identity, each cycle: it
//     creates or adopts the object, refreshes the snapshot and clears departed.
//   - Record stores one pass's decision for the identity, departed included.
//     It alone writes the Recommendation, its trace, observedAt, the outcome
//     and computedBy, the Policy the Recommendation is served to (ADR 0003).
//   - Read is what a stored object means to a pod being admitted, and Expired
//     whether a sweep deletes it.
//   - Sweep, Release and Reap are the only deletes: a Policy's objects judged
//     against where their identities stand, a deleted Policy's objects, and
//     objects naming a Policy that no longer exists.
//
// Every status write of Ensure and Record stamps servableUntil from the same
// formula over the status it writes (ADR 0008), so Read needs no setting of
// its own and a wedged controller stops injection; only a Computed record
// gives an object without a stamp its first. Request writes only the
// snapshot, which the formula does not read.
//
// # Never re-read after a write
//
// Every writer runs against a CACHE-BACKED client, so a Get issued right after
// a Create races the informer's watch event and reliably returns NotFound. The
// result is not a retried write but an object stranded half-written — for a
// once-a-day bare pod, for a day. So nothing re-reads an object it just wrote:
// Create and Patch return the stored object, each write patches off the object
// the previous one returned, and Ensure hands its object to Record. A Get is
// reserved for the initial lookup; a Create that loses the race to another
// writer claims that writer's object with a patch, whose response carries it.
// The tests use a lagging-reader interceptor because fake.NewClientBuilder is
// read-your-writes and cannot express cache lag.
package wlrcache

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

// maxNameLength is the Kubernetes object-name limit (DNS subdomain).
const maxNameLength = 253

// Name builds the WorkloadRecommendation object name for a workload identity:
// "<lowercase-kind>-<name>", truncated with a short stable hash when it exceeds
// the 253-char limit.
func Name(kind, name string) string {
	n := fmt.Sprintf("%s-%s", strings.ToLower(kind), name)
	if len(n) <= maxNameLength {
		return n
	}
	sum := sha256.Sum256([]byte(n))
	hash := hex.EncodeToString(sum[:])[:10]
	return n[:maxNameLength-len(hash)-1] + "-" + hash
}

// WorkloadRef is how id's WorkloadRecommendation names its identity.
func WorkloadRef(id promclient.WorkloadIdentity) sustainv1alpha1.WorkloadReference {
	return sustainv1alpha1.WorkloadReference{Kind: id.OwnerKind, Namespace: id.Namespace, Name: id.OwnerName}
}

// Key is the object key of id's WorkloadRecommendation.
func Key(id promclient.WorkloadIdentity) types.NamespacedName {
	return keyOf(WorkloadRef(id))
}

func keyOf(ref sustainv1alpha1.WorkloadReference) types.NamespacedName {
	return types.NamespacedName{Namespace: ref.Namespace, Name: Name(ref.Kind, ref.Name)}
}

// RefreshInterval bounds how long an unchanged WorkloadRecommendation status
// may keep its old ObservedAt before a writer rewrites it just to bump the
// timestamp, and with it servableUntil. Must stay well under
// MinStalenessBudget: a Recommendation is up to RefreshInterval plus one
// reconcile interval old when a pass refreshes it, and must outlive a pass
// that runs late.
const RefreshInterval = 10 * time.Minute

// MinStalenessBudget is the shortest a live identity's Recommendation stays
// servable past its last computation, whatever the reconcile interval: room
// for a backed-up controller and small clock skew.
const MinStalenessBudget = 30 * time.Minute

// DefaultRetention is the default --recommendation-retention.
const DefaultRetention = 168 * time.Hour

// Lifetimes are the controller's settings that decide how long a stored
// Recommendation is served, and how long a sweep keeps the object of an
// identity nothing refreshes.
type Lifetimes struct {
	// ReconcileInterval is --reconcile-interval, which sizes the staleness
	// budget.
	ReconcileInterval time.Duration
	// Retention is --recommendation-retention: how long a Departed or
	// Conflicted identity's Recommendation is served and its object kept,
	// past its last computation.
	Retention time.Duration
}

// StalenessBudget is how long a live identity's Recommendation stays servable
// past its last computation: three reconcile intervals, so a pass can run late
// or fail before the webhook stops injecting it, and never less than
// MinStalenessBudget.
func (l Lifetimes) StalenessBudget() time.Duration {
	return max(MinStalenessBudget, 3*l.ReconcileInterval)
}

// servableUntil is the time status's Recommendation stays servable: the
// staleness budget past its last computation for a live identity, the
// retention window for a Departed or Conflicted one, whose Recommendation
// nothing refreshes. Unset without a Recommendation. Truncated to the second
// the API stores, so restamping a stored status reproduces the stored value.
func (l Lifetimes) servableUntil(created metav1.Time, status sustainv1alpha1.WorkloadRecommendationStatus) metav1.Time {
	if len(status.Containers) == 0 {
		return metav1.Time{}
	}
	last := lastComputed(created, status.ObservedAt)
	window := l.StalenessBudget()
	if status.Departed || status.Outcome == sustainv1alpha1.OutcomeConflicted {
		window = l.Retention
	}
	return metav1.NewTime(last.Rfc3339Copy().Add(window)).Rfc3339Copy()
}

// stamp is servableUntil for status written over known. Only a Computed
// record creates the stamp: an object without one, written before it
// existed, is served nothing, and any other write stamping it would extend
// what its Recommendation is served for (ADR 0008).
func (l Lifetimes) stamp(known *sustainv1alpha1.WorkloadRecommendation, status sustainv1alpha1.WorkloadRecommendationStatus, computed bool) metav1.Time {
	if known.Status.ServableUntil.IsZero() && !computed {
		return metav1.Time{}
	}
	return l.servableUntil(known.CreationTimestamp, status)
}

// lastComputed is observedAt, or the creation time when nothing was computed
// since.
func lastComputed(created, observedAt metav1.Time) metav1.Time {
	if created.After(observedAt.Time) {
		return created
	}
	return observedAt
}

// BuildObservedResources snapshots per-container requests/limits so the
// recommendation record keeps showing what the workload actually ran with
// after its object is deleted.
func BuildObservedResources(containers, initContainers []corev1.Container) map[string]sustainv1alpha1.ObservedContainerResources {
	out := make(map[string]sustainv1alpha1.ObservedContainerResources, len(containers)+len(initContainers))
	add := func(cs []corev1.Container, init bool) {
		for _, c := range cs {
			out[c.Name] = sustainv1alpha1.ObservedContainerResources{
				Init:          init,
				CPURequest:    quantityFrom(c.Resources.Requests, corev1.ResourceCPU),
				MemoryRequest: quantityFrom(c.Resources.Requests, corev1.ResourceMemory),
				CPULimit:      quantityFrom(c.Resources.Limits, corev1.ResourceCPU),
				MemoryLimit:   quantityFrom(c.Resources.Limits, corev1.ResourceMemory),
			}
		}
	}
	add(containers, false)
	add(initContainers, true)
	return out
}

func quantityFrom(rl corev1.ResourceList, name corev1.ResourceName) *resource.Quantity {
	q, ok := rl[name]
	if !ok {
		return nil
	}
	return &q
}

// ContainersFromObserved rebuilds the container lists from an observed-
// resources snapshot, the only source left once the workload object is gone.
// Both lists are sorted by name; map order is random.
func ContainersFromObserved(obs map[string]sustainv1alpha1.ObservedContainerResources) (containers, initContainers []corev1.Container) {
	for name, o := range obs {
		c := corev1.Container{Name: name}
		setQuantity(&c.Resources.Requests, corev1.ResourceCPU, o.CPURequest)
		setQuantity(&c.Resources.Requests, corev1.ResourceMemory, o.MemoryRequest)
		setQuantity(&c.Resources.Limits, corev1.ResourceCPU, o.CPULimit)
		setQuantity(&c.Resources.Limits, corev1.ResourceMemory, o.MemoryLimit)
		if o.Init {
			initContainers = append(initContainers, c)
		} else {
			containers = append(containers, c)
		}
	}
	byName := func(a, b corev1.Container) int { return strings.Compare(a.Name, b.Name) }
	slices.SortFunc(containers, byName)
	slices.SortFunc(initContainers, byName)
	return containers, initContainers
}

func setQuantity(rl *corev1.ResourceList, name corev1.ResourceName, q *resource.Quantity) {
	if q == nil {
		return
	}
	if *rl == nil {
		*rl = corev1.ResourceList{}
	}
	(*rl)[name] = *q
}

// observedEqual compares two snapshots container by container.
func observedEqual(a, b map[string]sustainv1alpha1.ObservedContainerResources) bool {
	if len(a) != len(b) {
		return false
	}
	for name, av := range a {
		bv, ok := b[name]
		if !ok || av.Init != bv.Init ||
			!quantityEqual(av.CPURequest, bv.CPURequest) ||
			!quantityEqual(av.MemoryRequest, bv.MemoryRequest) ||
			!quantityEqual(av.CPULimit, bv.CPULimit) ||
			!quantityEqual(av.MemoryLimit, bv.MemoryLimit) {
			return false
		}
	}
	return true
}

// statusEquivalent compares two statuses ignoring ObservedAt, ServableUntil
// and Trace, so write amplification scales with change rather than workload
// count. The trace moves with every sample (a percentile that rounds to the
// same request) and is only worth a write together with the values it
// explains. A variant is compared the same way, its lastSeen and trace
// ignored.
func statusEquivalent(a, b sustainv1alpha1.WorkloadRecommendationStatus) bool {
	if a.Outcome != b.Outcome || a.ComputedBy != b.ComputedBy || a.Departed != b.Departed {
		return false
	}
	return containersEqual(a.Containers, b.Containers) &&
		variantsEquivalent(a.Variants, b.Variants) &&
		observedEqual(a.ObservedResources, b.ObservedResources)
}

func containersEqual(a, b map[string]sustainv1alpha1.ContainerRecommendation) bool {
	if len(a) != len(b) {
		return false
	}
	for name, av := range a {
		bv, ok := b[name]
		if !ok ||
			!quantityEqual(av.CPURequest, bv.CPURequest) ||
			!quantityEqual(av.MemoryRequest, bv.MemoryRequest) ||
			!quantityEqual(av.CPULimit, bv.CPULimit) ||
			!quantityEqual(av.MemoryLimit, bv.MemoryLimit) ||
			av.RemoveCPULimit != bv.RemoveCPULimit ||
			av.RemoveMemoryLimit != bv.RemoveMemoryLimit {
			return false
		}
	}
	return true
}

// quantityEqual treats a nil pointer and an explicit zero as the same "unset"
// value. Deliberately not workload's comparison of a live container against a
// Recommendation, where a nil field means "leave alone" rather than unset.
func quantityEqual(a, b *resource.Quantity) bool {
	aZero := a == nil || a.IsZero()
	bZero := b == nil || b.IsZero()
	if aZero || bZero {
		return aZero == bZero
	}
	return a.Cmp(*b) == 0
}
