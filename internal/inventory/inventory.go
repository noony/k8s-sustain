// Package inventory turns the cluster's workload objects into identities: the
// unit a recommendation is computed, stored, applied and shown for. The
// controller and the dashboard both read identities from here, so membership,
// containers, age, Departed and the governing Policy have one definition.
package inventory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/capacity"
	"github.com/noony/k8s-sustain/internal/governance"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/wlrcache"
	"github.com/noony/k8s-sustain/internal/workload"
)

// Basis is what a reader decides and dates every snapshot it takes with,
// whatever the snapshot reads.
type Basis struct {
	// Policies lists the Policies the snapshot decides with, and holds the
	// namespaces no Policy governs. A caller taking snapshots for the life of
	// the process keeps one, so a Policy's selector is compiled once per
	// version of it rather than once per snapshot. Required.
	Policies *governance.PolicyLister
	// Clock dates the snapshot. Required: the reader's own, so a test clock
	// dates what it judges by the snapshot's instant.
	Clock clock.PassiveClock
}

// errNoClock is a snapshot's answer to a Basis without a clock.
var errNoClock = errors.New("inventory: the Basis has no clock to date the snapshot by")

func (b Basis) validate() error {
	switch {
	case b.Policies == nil:
		return fmt.Errorf("inventory: %w", governance.ErrNoPolicyLister)
	case b.Clock == nil:
		return errNoClock
	}
	return nil
}

// Options is a snapshot's Basis and what narrows it. Every member of an
// identity shares its namespace and kind, so a narrowed snapshot still sees
// whole identities.
type Options struct {
	Basis
	// Namespaces limits the snapshot to these namespaces; empty means all.
	Namespaces []string
	// Kinds limits it to these workload.SupportedKinds; empty means all.
	Kinds []string
}

// Snapshot is the identities in scope when it was taken, sorted by key.
type Snapshot struct {
	Identities []Identity
	// TakenAt is when the snapshot began reading: an object created since
	// may be missing from it.
	TakenAt time.Time
	index   map[promclient.WorkloadIdentity]int
}

// Lookup returns the identity with key, if the snapshot has it.
func (s *Snapshot) Lookup(key promclient.WorkloadIdentity) (*Identity, bool) {
	i, ok := s.index[key]
	if !ok {
		return nil, false
	}
	return &s.Identities[i], true
}

// GovernedBy returns the identities policy governs, Departed ones included,
// in key order.
func (s *Snapshot) GovernedBy(policy string) []*Identity {
	var out []*Identity
	for i := range s.Identities {
		if s.Identities[i].Policy == policy {
			out = append(out, &s.Identities[i])
		}
	}
	return out
}

// Identity is one namespace, kind and name, with every live object that
// reports into it.
type Identity struct {
	Key promclient.WorkloadIdentity
	// Members are the live objects of the identity, sorted by name.
	Members []Member
	// Containers and InitContainers are the union of the governed members'
	// containers (of every member when none is governed). A container declared
	// by several members is taken from the newest. A Departed identity's come
	// from its stored observed-resources snapshot.
	Containers     []corev1.Container
	InitContainers []corev1.Container
	// Since is when the identity was first seen: its earliest governed
	// member's creation or its WorkloadRecommendation's, whichever is older.
	Since time.Time
	// Policy is the Policy governing the identity, empty when none does. A
	// Departed identity is governed by its WorkloadRecommendation's Policy
	// while that Policy still covers its namespace and kind and its selector
	// parses.
	Policy string
	// Conflicted is set when members are governed by different Policies; no
	// Policy governs the identity then.
	Conflicted bool
	// Recommendation is the identity's stored WorkloadRecommendation, nil
	// when it has none yet.
	Recommendation *sustainv1alpha1.WorkloadRecommendation
}

// Departed reports whether the identity has no live member left.
func (id *Identity) Departed() bool { return len(id.Members) == 0 }

// MemberPolicies returns the distinct Policies governing the identity's
// members, sorted: one when it is governed, several when it is Conflicted.
func (id *Identity) MemberPolicies() []string {
	var out []string
	for _, m := range id.Members {
		if m.Policy != "" && !slices.Contains(out, m.Policy) {
			out = append(out, m.Policy)
		}
	}
	slices.Sort(out)
	return out
}

// Contributors are the members the identity's containers and age come from:
// those its Policy governs, those any Policy governs when it is Conflicted,
// every member when none is governed.
func (id *Identity) Contributors() []Member {
	switch {
	case id.Policy != "":
		return membersWhere(id.Members, func(m Member) bool { return m.Policy == id.Policy })
	case id.Conflicted:
		return membersWhere(id.Members, func(m Member) bool { return m.Policy != "" })
	}
	return id.Members
}

// Member is one live object of an identity: a workload object, or a Pod for a
// bare-pod identity. A finished standalone Job and a CronJob's Jobs are never
// members.
type Member struct {
	Object client.Object
	// Policy governs this member: the Policy it opts into, when that Policy
	// exists, manages its kind and selects its pod template. Empty otherwise.
	Policy         string
	Containers     []corev1.Container
	InitContainers []corev1.Container
	// Placements is what the member's pods ask of the node they land on
	// (docs/adr/0019): one for each distinct ask among its pods, or its pod
	// template's when it has no pod. A DaemonSet's is always its template's,
	// a bare pod's its own.
	Placements []capacity.Placement
	// PlacedByPods reports whether Placements was read from the member's pods
	// rather than from its pod template.
	PlacedByPods bool
}

// Take reads every identity in scope through r. Reads go through whatever r
// is backed by; the controller passes its informer cache. A kind the cluster
// does not serve (no Argo Rollouts CRD) has no identities rather than failing
// the snapshot.
func Take(ctx context.Context, r client.Reader, opts Options) (*Snapshot, error) {
	if err := opts.validate(); err != nil {
		return nil, err
	}
	takenAt := opts.Clock.Now()
	b := &builder{
		reader:      r,
		opts:        opts,
		namespaces:  dedupe(opts.Namespaces),
		byKey:       map[promclient.WorkloadIdentity]*Identity{},
		nsAnn:       map[string]map[string]string{},
		controllers: map[types.UID]types.UID{},
	}
	if err := b.listPolicies(ctx); err != nil {
		return nil, err
	}
	for _, kind := range workload.SupportedKinds {
		if !b.inScope(kind) {
			continue
		}
		var err error
		if kind == "Pod" {
			err = b.addBarePods(ctx)
		} else {
			err = b.addWorkloads(ctx, kind)
		}
		if err != nil {
			return nil, fmt.Errorf("listing %ss: %w", strings.ToLower(kind), err)
		}
	}
	if err := b.addRecommendations(ctx); err != nil {
		return nil, fmt.Errorf("listing WorkloadRecommendations: %w", err)
	}
	if err := b.place(ctx); err != nil {
		return nil, fmt.Errorf("reading the members' pods: %w", err)
	}
	snap := b.snapshot()
	snap.TakenAt = takenAt
	return snap, nil
}

// TakeForPolicy reads the identities policy can govern: Take narrowed to its
// selector's namespaces and the kinds it manages. Every identity it returns
// has a kind policy manages, and is whole: its members share its namespace and
// kind, so the narrowed read also sees what makes one Conflicted. A Policy
// managing no kind reads nothing.
func TakeForPolicy(ctx context.Context, r client.Reader, policy *sustainv1alpha1.Policy, b Basis) (*Snapshot, error) {
	if err := b.validate(); err != nil {
		return nil, err
	}
	opts := Options{Basis: b, Namespaces: policy.Spec.Selector.Namespaces}
	for _, kind := range workload.SupportedKinds {
		if policy.Spec.RightSizing.Update.Types.ModeForKind(kind) != nil {
			opts.Kinds = append(opts.Kinds, kind)
		}
	}
	// An empty Kinds would read every kind.
	if len(opts.Kinds) == 0 {
		return &Snapshot{TakenAt: b.Clock.Now()}, nil
	}
	return Take(ctx, r, opts)
}

// builder is the governance.Reader of its snapshot: it serves the Policies it
// listed and memoised Namespace annotations.
type builder struct {
	reader     client.Reader
	opts       Options
	namespaces []string
	policies   *governance.Policies
	byKey      map[promclient.WorkloadIdentity]*Identity
	// nsAnn memoises Namespace annotations, read only for objects whose own
	// annotations leave the opt-in undecided.
	nsAnn       map[string]map[string]string
	nsAnnListed bool
	// pods memoises the pods in scope, which bare-pod identities and the
	// members' placements are both read from.
	pods       []*corev1.Pod
	podsListed bool
	// controllers is the controller of each object read that stands between
	// a pod and its workload, a ReplicaSet or a Job, by that object's UID:
	// what leads a pod to its member. The Jobs are in it once they were
	// listed as members (jobsListed).
	controllers map[types.UID]types.UID
	jobsListed  bool
}

func (b *builder) inScope(kind string) bool {
	return len(b.opts.Kinds) == 0 || slices.Contains(b.opts.Kinds, kind)
}

func (b *builder) listPolicies(ctx context.Context) error {
	ps, err := b.opts.Policies.List(ctx, b.reader)
	b.policies = ps
	return err
}

// list runs one List per namespace in scope, or one cluster-wide.
func (b *builder) list(ctx context.Context, newList func() client.ObjectList, visit func(client.Object) error) error {
	scopes := b.namespaces
	if len(scopes) == 0 {
		scopes = []string{""}
	}
	for _, ns := range scopes {
		l := newList()
		var opts []client.ListOption
		if ns != "" {
			opts = append(opts, client.InNamespace(ns))
		}
		if err := b.reader.List(ctx, l, opts...); err != nil {
			if meta.IsNoMatchError(err) {
				return nil
			}
			return err
		}
		if err := meta.EachListItem(l, func(o runtime.Object) error { return visit(o.(client.Object)) }); err != nil {
			return err
		}
	}
	return nil
}

func (b *builder) addWorkloads(ctx context.Context, kind string) error {
	err := b.list(ctx, func() client.ObjectList { return workload.ListForKind(kind) }, func(obj client.Object) error {
		if job, ok := obj.(*batchv1.Job); ok {
			if ref := metav1.GetControllerOf(job); ref != nil {
				b.controllers[job.UID] = ref.UID
			}
			if workload.IsOwnedByKind(job.OwnerReferences, "CronJob") || workload.JobFinished(job) {
				return nil
			}
		}
		tmpl, ok := workload.PodTemplateOf(obj)
		if !ok {
			return nil
		}
		d, err := governance.Decide(ctx, governance.PodTemplate(obj, kind, tmpl), b)
		if err != nil {
			return err
		}
		b.addMember(d.Identity, Member{
			Object:         obj,
			Policy:         d.PolicyName(),
			Containers:     tmpl.Spec.Containers,
			InitContainers: tmpl.Spec.InitContainers,
			Placements:     []capacity.Placement{capacity.PlacementOf(obj.GetNamespace(), &tmpl.Spec)},
		})
		return nil
	})
	if err == nil && kind == "Job" {
		b.jobsListed = true
	}
	return err
}

// addBarePods adds every pod without a controller owner that names an
// identity through a valid owner-name annotation. A bare pod has no
// template: its own annotations are the most specific opt-in level.
func (b *builder) addBarePods(ctx context.Context) error {
	pods, err := b.podsInScope(ctx)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if metav1.GetControllerOf(pod) != nil {
			continue
		}
		d, err := governance.Decide(ctx, governance.Pod(pod), b)
		if err != nil {
			return err
		}
		if d.Refusal == governance.NoOwner {
			continue
		}
		b.addMember(d.Identity, Member{
			Object:         pod,
			Policy:         d.PolicyName(),
			Containers:     pod.Spec.Containers,
			InitContainers: pod.Spec.InitContainers,
			Placements:     []capacity.Placement{capacity.PlacementOfPod(pod)},
			PlacedByPods:   true,
		})
	}
	return nil
}

func (b *builder) podsInScope(ctx context.Context) ([]*corev1.Pod, error) {
	if b.podsListed {
		return b.pods, nil
	}
	var pods []*corev1.Pod
	err := b.list(ctx, func() client.ObjectList { return &corev1.PodList{} }, func(obj client.Object) error {
		pods = append(pods, obj.(*corev1.Pod))
		return nil
	})
	if err != nil {
		return nil, err
	}
	b.pods, b.podsListed = pods, true
	return pods, nil
}

// addRecommendations runs after every kind's members are in: only then is an
// identity without one Departed, and governed by its object's Policy.
func (b *builder) addRecommendations(ctx context.Context) error {
	return b.list(ctx, func() client.ObjectList { return &sustainv1alpha1.WorkloadRecommendationList{} }, func(obj client.Object) error {
		wlr := obj.(*sustainv1alpha1.WorkloadRecommendation)
		ref := wlr.Spec.WorkloadRef
		if !b.inScope(ref.Kind) {
			return nil
		}
		key := promclient.WorkloadIdentity{Namespace: ref.Namespace, OwnerKind: ref.Kind, OwnerName: ref.Name}
		id := b.identity(key)
		id.Recommendation = wlr
		if !id.Departed() {
			return nil
		}
		d, err := governance.Decide(ctx, governance.Departed(key, wlr.Spec.Policy), b)
		if err != nil {
			return err
		}
		id.Policy = d.PolicyName()
		return nil
	})
}

func (b *builder) identity(key promclient.WorkloadIdentity) *Identity {
	id, ok := b.byKey[key]
	if !ok {
		id = &Identity{Key: key}
		b.byKey[key] = id
	}
	return id
}

func (b *builder) addMember(key promclient.WorkloadIdentity, m Member) {
	id := b.identity(key)
	id.Members = append(id.Members, m)
}

// Policies serves the Policies listed when the snapshot began.
func (b *builder) Policies(context.Context) (*governance.Policies, error) {
	return b.policies, nil
}

// PodOwner is never called: the only pods the inventory decides are bare
// pods, which have no controller to resolve.
func (b *builder) PodOwner(_ context.Context, pod *corev1.Pod) (string, string, error) {
	return "", "", fmt.Errorf("pod %s/%s: the inventory resolves no controller owner", pod.Namespace, pod.Name)
}

// WorkloadAnnotations is never called: a pod template carries its workload's
// annotations, and a bare pod has no workload.
func (b *builder) WorkloadAnnotations(_ context.Context, namespace, kind, name string) (map[string]string, error) {
	return nil, fmt.Errorf("%s %s/%s: the inventory reads no workload annotations", kind, namespace, name)
}

// NamespaceAnnotations reads one Namespace per name when the snapshot is
// narrowed to namespaces, and lists them all once otherwise. A missing
// Namespace has no annotations: namespaces are deleted while snapshots are
// taken.
func (b *builder) NamespaceAnnotations(ctx context.Context, name string) (map[string]string, error) {
	if a, ok := b.nsAnn[name]; ok || b.nsAnnListed {
		return a, nil
	}
	if len(b.namespaces) == 0 {
		var list corev1.NamespaceList
		if err := b.reader.List(ctx, &list); err != nil {
			return nil, fmt.Errorf("listing namespaces: %w", err)
		}
		for i := range list.Items {
			b.nsAnn[list.Items[i].Name] = list.Items[i].Annotations
		}
		b.nsAnnListed = true
		return b.nsAnn[name], nil
	}
	var ns corev1.Namespace
	if err := b.reader.Get(ctx, types.NamespacedName{Name: name}, &ns); err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("reading namespace %s: %w", name, err)
	}
	b.nsAnn[name] = ns.Annotations
	return ns.Annotations, nil
}

func (b *builder) snapshot() *Snapshot {
	s := &Snapshot{
		Identities: make([]Identity, 0, len(b.byKey)),
		index:      make(map[promclient.WorkloadIdentity]int, len(b.byKey)),
	}
	for _, id := range b.byKey {
		b.settle(id)
		s.Identities = append(s.Identities, *id)
	}
	slices.SortFunc(s.Identities, func(a, b Identity) int { return promclient.CompareIdentity(a.Key, b.Key) })
	for i := range s.Identities {
		s.index[s.Identities[i].Key] = i
	}
	return s
}

// settle derives everything an identity's members decide together.
func (b *builder) settle(id *Identity) {
	slices.SortFunc(id.Members, func(a, b Member) int {
		return strings.Compare(a.Object.GetName(), b.Object.GetName())
	})
	if id.Departed() {
		id.Containers, id.InitContainers = wlrcache.ContainersFromObserved(id.Recommendation.Status.ObservedResources)
		id.Since = id.Recommendation.CreationTimestamp.Time
		return
	}

	switch policies := id.MemberPolicies(); len(policies) {
	case 0:
	case 1:
		id.Policy = policies[0]
	default:
		id.Conflicted = true
	}
	contributors := id.Contributors()
	id.Containers, id.InitContainers = unionContainers(contributors)
	if id.Recommendation != nil {
		id.Since = id.Recommendation.CreationTimestamp.Time
	}
	for _, m := range contributors {
		id.Since = earlier(id.Since, m.Object.GetCreationTimestamp().Time)
	}
}

func membersWhere(members []Member, keep func(Member) bool) []Member {
	var out []Member
	for _, m := range members {
		if keep(m) {
			out = append(out, m)
		}
	}
	return out
}

// unionContainers merges members' containers newest member first, so a
// container several members declare keeps the newest declaration: an older
// member's spec may predate a change the newer ones already run.
func unionContainers(members []Member) (containers, initContainers []corev1.Container) {
	newestFirst := slices.Clone(members)
	slices.SortStableFunc(newestFirst, func(a, b Member) int {
		return cmp.Compare(b.Object.GetCreationTimestamp().UnixNano(), a.Object.GetCreationTimestamp().UnixNano())
	})
	seen := map[string]bool{}
	seenInit := map[string]bool{}
	for _, m := range newestFirst {
		containers = appendUnseen(containers, m.Containers, seen)
		initContainers = appendUnseen(initContainers, m.InitContainers, seenInit)
	}
	return containers, initContainers
}

func appendUnseen(dst, src []corev1.Container, seen map[string]bool) []corev1.Container {
	for _, c := range src {
		if !seen[c.Name] {
			seen[c.Name] = true
			dst = append(dst, c)
		}
	}
	return dst
}

func earlier(a, b time.Time) time.Time {
	if b.IsZero() {
		return a
	}
	if a.IsZero() || b.Before(a) {
		return b
	}
	return a
}

// dedupe drops repeated namespaces: a Policy's selector accepts
// [prod, prod], and listing it verbatim would add every object twice.
func dedupe(namespaces []string) []string {
	var out []string
	for _, ns := range namespaces {
		if !slices.Contains(out, ns) {
			out = append(out, ns)
		}
	}
	return out
}
