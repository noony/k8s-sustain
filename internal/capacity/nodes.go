package capacity

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	schedulingv1 "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Placement is what a pod asks of the node it lands on: the part of a pod
// spec, a pod's own or a pod template's, the node fit reads (docs/adr/0018,
// 0019). Pod affinity and anti-affinity, topology spread, host ports, the
// number of volumes a node attaches and runtime class overhead are not part
// of it. It aliases the spec it was read from: never modify it.
type Placement struct {
	NodeSelector map[string]string
	// Required is the node affinity required during scheduling; nil when the
	// spec has none.
	Required    *corev1.NodeSelector
	Tolerations []corev1.Toleration
	// Requests is what the pod requests of every resource other than CPU and
	// memory, which the node fit sizes: an extended resource, huge pages,
	// ephemeral storage. Nil when it requests none.
	Requests corev1.ResourceList
	// Claims names the PersistentVolumeClaims of Namespace the pod mounts:
	// the node must be one their volumes can be used from. Both unset when it
	// mounts none.
	Namespace string
	Claims    []string
}

// PlacementOf is the Placement a pod template of namespace asks for through
// spec. Of the claims its pods mount it holds only those spec names: a claim
// created per pod, a StatefulSet's or a generic ephemeral volume's, is known
// by its pod alone (PlacementOfPod).
func PlacementOf(namespace string, spec *corev1.PodSpec) Placement {
	return placementOf(namespace, spec, func(v corev1.Volume) (string, bool) {
		if v.PersistentVolumeClaim == nil {
			return "", false
		}
		return v.PersistentVolumeClaim.ClaimName, true
	})
}

// PlacementOfPod is the Placement pod asks for, with every claim it mounts.
func PlacementOfPod(pod *corev1.Pod) Placement {
	return placementOf(pod.Namespace, &pod.Spec, func(v corev1.Volume) (string, bool) {
		switch {
		case v.PersistentVolumeClaim != nil:
			return v.PersistentVolumeClaim.ClaimName, true
		case v.Ephemeral != nil:
			// The name the ephemeral volume controller gives the claim it
			// creates for the pod.
			return pod.Name + "-" + v.Name, true
		}
		return "", false
	})
}

func placementOf(namespace string, spec *corev1.PodSpec, claimOf func(corev1.Volume) (string, bool)) Placement {
	p := Placement{NodeSelector: spec.NodeSelector, Tolerations: spec.Tolerations}
	if spec.Affinity != nil && spec.Affinity.NodeAffinity != nil {
		p.Required = spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	}
	for name, q := range specRequests(spec) {
		if name == corev1.ResourceCPU || name == corev1.ResourceMemory || q.Sign() <= 0 {
			continue
		}
		if p.Requests == nil {
			p.Requests = corev1.ResourceList{}
		}
		p.Requests[name] = q
	}
	for _, v := range spec.Volumes {
		if claim, ok := claimOf(v); ok && !slices.Contains(p.Claims, claim) {
			p.Claims = append(p.Claims, claim)
		}
	}
	if len(p.Claims) > 0 {
		p.Namespace = namespace
	}
	return p
}

// Key tells placements apart: two with the same key ask the same of a node.
// Two that differ only in how they are written, the order of their
// tolerations say, have different keys and are matched separately.
func (p Placement) Key() string {
	key, err := json.Marshal(p)
	if err != nil {
		return fmt.Sprintf("%p", &p)
	}
	return string(key)
}

// Distinct is placements without those asking the same of a node as an
// earlier one, in order.
func Distinct(placements []Placement) []Placement {
	seen := make(map[string]struct{}, len(placements))
	var out []Placement
	for _, p := range placements {
		key := p.Key()
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

// admits reports whether a pod asking for p can be scheduled on o's node: its
// labels and name satisfy the node selector and the required affinity, as the
// scheduler matches them, p tolerates every taint of the node that keeps a
// pod away, and the node has left what p requests of every resource besides
// CPU and memory. An affinity the scheduler cannot parse matches no node.
func (p Placement) admits(o offering) bool {
	var affinity *corev1.Affinity
	if p.Required != nil {
		affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: p.Required}}
	}
	if ok, err := nodeaffinity.NewRequiredNodeAffinity(p.NodeSelector, affinity).Match(o.node); err != nil || !ok {
		return false
	}
	if _, untolerated := schedulingv1.FindMatchingUntoleratedTaint(logr.Discard(), o.node.Spec.Taints, p.Tolerations, repels, true); untolerated {
		return false
	}
	for name, wanted := range p.Requests {
		if wanted.Cmp(o.others[name]) > 0 {
			return false
		}
	}
	return true
}

// repels reports whether t keeps a pod that does not tolerate it off its
// node: PreferNoSchedule only ranks nodes.
func repels(t *corev1.Taint) bool {
	return t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute
}

// ReadNodeReady reads through r whether the node named name is Ready,
// cordoned or not. It is false, without an error, for a node r does not hold.
func ReadNodeReady(ctx context.Context, r client.Reader, name string) (bool, error) {
	var node corev1.Node
	switch err := r.Get(ctx, client.ObjectKey{Name: name}, &node); {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("reading node %s: %w", name, err)
	}
	return ready(&node), nil
}

// Nodes is the cluster's nodes that hold new pods, those Ready and not
// cordoned, each with what it offers a pod, and the storage that ties a pod
// to some of them. The zero value knows no node. A Nodes a Reader returned is
// shared with its other callers.
type Nodes struct {
	nodes   []offering
	storage storage
	// answered memoises Candidates by what was asked once the claims are
	// resolved: the replicas of a StatefulSet each mount claims of their own,
	// which mostly ask the same of a node, and each would otherwise cost a
	// pass over every node. Nil for the zero value.
	answered *sync.Map
}

type offering struct {
	// node carries only what a Placement is matched against: the node's
	// name, labels and taints.
	node       *corev1.Node
	readySince time.Time
	offer      Offer
	// others is what the node has left of every resource besides CPU and
	// memory: its allocatable less the requests of its DaemonSet pods and
	// mirror pods, without a margin (docs/adr/0019), negative or zero when
	// they hold it all.
	others corev1.ResourceList
}

// NodesOf is the Nodes of a cluster holding nodes, pods and storage, as a
// Reader reads it.
func NodesOf(nodes []corev1.Node, pods []corev1.Pod, storage Storage) Nodes {
	return nodesOf(nodes, reservedOn(pods), storageOf(storage))
}

func nodesOf(nodes []corev1.Node, reserved map[string]reservation, storage storage) Nodes {
	out := Nodes{storage: storage, answered: &sync.Map{}}
	for i := range nodes {
		n := &nodes[i]
		since, isReady := readySince(n)
		if !isReady || n.Spec.Unschedulable {
			continue
		}
		held := reserved[n.Name].except()
		free := freeOf(n.Status.Allocatable, held)
		cpu, hasCPU := free[corev1.ResourceCPU]
		memory, hasMemory := free[corev1.ResourceMemory]
		if !hasCPU || !hasMemory {
			continue
		}
		out.nodes = append(out.nodes, offering{
			// Copies: the Node may be the informer cache's own.
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: n.Name, Labels: n.Labels},
				Spec:       corev1.NodeSpec{Taints: slices.Clone(n.Spec.Taints)},
			},
			readySince: since,
			offer:      Offer{CPU: cpu, Memory: memory},
			others:     othersOf(n.Status.Allocatable, held),
		})
	}
	return out
}

// othersOf is what allocatable has left, once reserved is served, of every
// resource besides CPU and memory. No margin: these are counted in whole
// units, and 1% off one device would leave none.
func othersOf(allocatable, reserved corev1.ResourceList) corev1.ResourceList {
	out := corev1.ResourceList{}
	for name, q := range allocatable {
		if name == corev1.ResourceCPU || name == corev1.ResourceMemory {
			continue
		}
		// A copy: the Node may be the informer cache's own.
		free := q.DeepCopy()
		free.Sub(reserved[name])
		out[name] = free
	}
	return out
}

// Candidates is the nodes a pod of every one of pods can land on at at
// (docs/adr/0018, 0019): those that have been Ready for ReadyFor by then,
// that each of pods admits, and from which the volumes each of pods mounts
// can be used. A node that only just became Ready is no candidate yet, so
// when every node that would do is that young there is none. With no
// Placement at all, every node Ready that long is one.
func (n Nodes) Candidates(at time.Time, pods ...Placement) Candidates {
	var pins []pin
	for _, p := range pods {
		pins = append(pins, n.storage.pinning(p)...)
	}
	slices.SortFunc(pins, func(a, b pin) int { return strings.Compare(a.key, b.key) })
	pins = slices.CompactFunc(pins, func(a, b pin) bool { return a.key == b.key })
	asked := question(at, pods, pins)
	if n.answered != nil {
		if answer, ok := n.answered.Load(asked); ok {
			return answer.(Candidates)
		}
	}
	var out Candidates
	var offers []Offer
	for _, o := range n.nodes {
		if at.Sub(o.readySince) < ReadyFor {
			continue
		}
		if slices.ContainsFunc(pods, func(p Placement) bool { return !p.admits(o) }) ||
			slices.ContainsFunc(pins, func(p pin) bool { return !p.admits(o.node.Labels) }) {
			continue
		}
		out.Nodes++
		offers = append(offers, o.offer)
	}
	out.Offers = undominated(offers)
	if n.answered != nil {
		n.answered.Store(asked, out)
	}
	return out
}

// question tells apart what Candidates is asked: the instant, what each of
// pods asks apart from its claims, and what those claims resolved to.
func question(at time.Time, pods []Placement, pins []pin) string {
	var b strings.Builder
	b.WriteString(strconv.FormatInt(at.UnixNano(), 10))
	for _, p := range pods {
		p.Namespace, p.Claims = "", nil
		b.WriteByte('\n')
		b.WriteString(p.Key())
	}
	b.WriteByte('\n')
	for _, p := range pins {
		b.WriteByte('\n')
		b.WriteString(p.key)
	}
	return b.String()
}

// undominated is offers without those another offer equals or exceeds on
// both resources, the most CPU first: a pod keeps at least as much on the
// offer that exceeds it.
func undominated(offers []Offer) []Offer {
	slices.SortFunc(offers, func(a, b Offer) int {
		return cmp.Or(b.CPU.Cmp(a.CPU), b.Memory.Cmp(a.Memory))
	})
	var out []Offer
	for _, o := range offers {
		if len(out) == 0 || o.Memory.Cmp(out[len(out)-1].Memory) > 0 {
			out = append(out, o)
		}
	}
	return out
}
