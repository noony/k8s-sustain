package workload

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/noony/k8s-sustain/internal/capacity"
	"github.com/noony/k8s-sustain/internal/limitrange"
	"github.com/noony/k8s-sustain/internal/maintenance"
	"github.com/noony/k8s-sustain/internal/quota"
)

// ContainerRecommendation holds computed resource changes for a single
// container. Its field sequence mirrors v1alpha1.ContainerRecommendation so
// wlrcache can convert between the two with a plain struct conversion; the
// compiler rejects any drift.
type ContainerRecommendation struct {
	CPURequest        *resource.Quantity
	MemoryRequest     *resource.Quantity
	CPULimit          *resource.Quantity
	MemoryLimit       *resource.Quantity
	RemoveCPULimit    bool
	RemoveMemoryLimit bool
}

// SafeToEvictAnnotation is the cluster-autoscaler annotation whose literal
// value "false" blocks eviction. In-place resizes are never gated by it.
const SafeToEvictAnnotation = "cluster-autoscaler.kubernetes.io/safe-to-evict"

// PodCounts reports live pods still differing from the recommendation after a
// pass (Stale) out of all live pods owned by the workload (Total).
type PodCounts struct {
	Total int
	Stale int
}

func countable(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp == nil && pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed
}

func liveCount(pods []*corev1.Pod) int {
	n := 0
	for _, pod := range pods {
		if countable(pod) {
			n++
		}
	}
	return n
}

func countPods(pods []*corev1.Pod, t targets, tol Tolerance, fixed map[types.UID]bool) PodCounts {
	var pc PodCounts
	for _, pod := range pods {
		if !countable(pod) {
			continue
		}
		pc.Total++
		if !fixed[pod.UID] && planFor(pod, t.of(pod), tol).stale() {
			pc.Stale++
		}
	}
	return pc
}

func podContainers(pod *corev1.Pod) []corev1.Container {
	out := make([]corev1.Container, 0, len(pod.Spec.Containers)+len(pod.Spec.InitContainers))
	out = append(out, pod.Spec.Containers...)
	out = append(out, pod.Spec.InitContainers...)
	return out
}

// Patcher drives running pods toward the latest recommendation, either via
// the pods/resize subresource (k8s >= 1.33) or by PDB-respecting eviction so
// the webhook re-injects on the replacement. It never modifies workload
// specs, which keeps it GitOps-safe.
type Patcher struct {
	client  client.Client
	inPlace bool
	clock   clock.Clock

	readyPollInterval     time.Duration
	readyTimeout          time.Duration
	resizeDeferredTimeout time.Duration
}

// Option configures a Patcher at construction time.
type Option func(*Patcher)

// WithReadyPollInterval sets how often the patcher polls pod state while
// waiting for a replacement after an eviction.
func WithReadyPollInterval(d time.Duration) Option {
	return func(p *Patcher) {
		if d > 0 {
			p.readyPollInterval = d
		}
	}
}

// WithReadyTimeout caps how long a replacement may take to arrive: how long
// the patcher waits for one after an eviction, and how long a pod carrying
// the Recommendation may stay not Ready before the pass fails.
func WithReadyTimeout(d time.Duration) Option {
	return func(p *Patcher) {
		if d > 0 {
			p.readyTimeout = d
		}
	}
}

// WithResizeDeferredTimeout sets how long the kubelet may defer a request
// increase before the pod is evicted as if the resize were Infeasible.
func WithResizeDeferredTimeout(d time.Duration) Option {
	return func(p *Patcher) {
		if d > 0 {
			p.resizeDeferredTimeout = d
		}
	}
}

// WithClock sets the clock every wait and every age is measured on: the wait
// for a replacement, how long a pod has not been Ready, how long a resize
// has been deferred.
func WithClock(c clock.Clock) Option {
	return func(p *Patcher) {
		if c != nil {
			p.clock = c
		}
	}
}

// The 5m timeout covers node provisioning plus image pull on a fresh node,
// so a normal scale-up does not read as a failed replacement.
const (
	defaultReadyPollInterval     = 2 * time.Second
	defaultReadyTimeout          = 5 * time.Minute
	defaultResizeDeferredTimeout = 5 * time.Minute
)

// New returns a Patcher; inPlace enables the pods/resize path.
func New(c client.Client, inPlace bool, opts ...Option) *Patcher {
	p := &Patcher{
		client:                c,
		inPlace:               inPlace,
		clock:                 clock.RealClock{},
		readyPollInterval:     defaultReadyPollInterval,
		readyTimeout:          defaultReadyTimeout,
		resizeDeferredTimeout: defaultResizeDeferredTimeout,
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// InPlace reports whether the patcher uses in-place pod resource updates.
func (p *Patcher) InPlace() bool { return p.inPlace }

// targets is the Recommendation each pod of one member is driven toward and
// judged against. Everything a pass decides about a pod reads it through of,
// so no step can compare a pod with another pod's Recommendation.
type targets struct {
	allNodes map[string]ContainerRecommendation
	// byNode holds, by node name, the Recommendation of the pods on the nodes
	// whose size has a variant. Nil unless the member is a DaemonSet holding
	// variants.
	byNode map[string]map[string]ContainerRecommendation
}

// of is pod's Recommendation: its node's size's variant, or the one over all
// nodes for a pod that names no single node, or whose node has no variant.
func (t targets) of(pod *corev1.Pod) map[string]ContainerRecommendation {
	if len(t.byNode) == 0 {
		return t.allNodes
	}
	if node, ok := NodeOf(pod); ok {
		if recs, ok := t.byNode[node]; ok {
			return recs
		}
	}
	return t.allNodes
}

// targetsOf resolves rec for pods. With variants it reads the node of each
// pod once, sizes it as the recording rules do (capacity.NodeSize) and gives
// the pod the variant of that size, as the webhook does at admission
// (docs/adr/0016). A node that no longer exists, or reports no capacity, has
// no size, and its pod keeps the Recommendation over all nodes. A node that
// cannot be read fails the member instead: judged against the Recommendation
// over all nodes, every pod running its variant would be resized or evicted
// away from what the webhook gives its replacement.
func (p *Patcher) targetsOf(ctx context.Context, rec Recommendation, pods []*corev1.Pod) (targets, error) {
	t := targets{allNodes: rec.AllNodes}
	if len(rec.Variants) == 0 {
		return t, nil
	}
	t.byNode = map[string]map[string]ContainerRecommendation{}
	bySize := map[string]map[string]ContainerRecommendation{}
	read := map[string]bool{}
	for _, pod := range pods {
		node, ok := NodeOf(pod)
		if !ok || read[node] {
			continue
		}
		read[node] = true
		size, sized, err := capacity.ReadNodeSize(ctx, p.client, node)
		if err != nil {
			return targets{}, fmt.Errorf("sizing the node of pod %s: %w", pod.Name, err)
		}
		if _, held := rec.Variants[size]; !sized || !held {
			continue
		}
		if _, ok := bySize[size]; !ok {
			bySize[size] = rec.ForNodeSize(size)
		}
		t.byNode[node] = bySize[size]
	}
	return t, nil
}

// changes collects what one pass did to a member's pods.
type changes struct {
	res                                  Result
	fixed                                map[types.UID]bool
	resizedContainers, evictedContainers map[string]bool
}

func newChanges() *changes {
	return &changes{fixed: map[types.UID]bool{}, resizedContainers: map[string]bool{}, evictedContainers: map[string]bool{}}
}

// resized records an in-place resize of pod that changed containers, planned
// by plan. One that withheld a part of it, by outcome, leaves the pod to be
// counted by what it still runs.
func (c *changes) resized(pod *corev1.Pod, containers []string, plan podPlan, outcome podOutcome) {
	_, withheld := outcome.withheld()
	c.res.Resized = append(c.res.Resized, pod.Name)
	c.fixed[pod.UID] = plan.settledByResize() && !withheld
	for _, name := range containers {
		c.resizedContainers[name] = true
	}
}

// evicted records the eviction of pod, whose replacement the webhook gives
// recs: a container changes where recs changes the resources it runs with.
func (c *changes) evicted(pod *corev1.Pod, recs map[string]ContainerRecommendation) {
	c.res.Evicted = append(c.res.Evicted, pod.Name)
	c.fixed[pod.UID] = true
	containers, initContainers := running(pod)
	for _, w := range Inject(containers, initContainers, false, recs).Writes {
		c.evictedContainers[w.Name] = true
	}
}

// asOf returns pods as latest, a later read of the member's pods, holds them.
// A pod latest does not hold is gone and left out, unless the pass evicted
// it: that one stands for its replacement in the count.
func (c *changes) asOf(pods, latest []*corev1.Pod) []*corev1.Pod {
	read := make(map[types.UID]*corev1.Pod, len(latest))
	for _, pod := range latest {
		read[pod.UID] = pod
	}
	out := make([]*corev1.Pod, 0, len(pods))
	for _, pod := range pods {
		switch fresh, ok := read[pod.UID]; {
		case ok:
			out = append(out, fresh)
		case slices.Contains(c.res.Evicted, pod.Name):
			out = append(out, pod)
		}
	}
	return out
}

// suppressedDecreases counts, once per resource, the decreases of recs the
// downsize threshold withheld on the pod of plan.
func (c *changes) suppressedDecreases(recs map[string]ContainerRecommendation, plan podPlan) {
	for _, name := range suppressedDecreases(recs, plan.recs) {
		c.res.countSuppressed(name, Decrease)
	}
}

// heldIncreases counts, once per resource, the small request increases left
// unapplied on the pod of plan, which the pass did not evict and of which it
// resized the containers written.
func (c *changes) heldIncreases(plan podPlan, written []string) {
	for _, name := range plan.heldIncreases(written) {
		c.res.countSuppressed(name, Increase)
	}
}

// settled records what the pass left undone on pod, planned by plan, of which
// it resized the containers written. A pod kept as the last Ready one is asked
// again later in the pass, and recorded then.
func (c *changes) settled(pod *corev1.Pod, plan podPlan, written []string, outcome podOutcome) {
	if plan.held && outcome != evictionCreated {
		c.res.withhold(pod, WithheldMaintenance)
	}
	switch why, ok := outcome.withheld(); {
	case outcome == evictionCreated:
	case ok && why != WithheldLastReady:
		c.res.withhold(pod, why)
	case !plan.held:
		c.heldIncreases(plan, written)
	}
}

// result is the pass's Result, counted against pods unless it failed.
func (c *changes) result(pods []*corev1.Pod, t targets, tol Tolerance, err error) (Result, error) {
	c.res.ResizedContainers = slices.Sorted(maps.Keys(c.resizedContainers))
	c.res.EvictedContainers = slices.Sorted(maps.Keys(c.evictedContainers))
	if err == nil {
		c.res.Pods, c.res.Counted = countPods(pods, t, tol, c.fixed), true
	}
	return c.res, err
}

// resizeInPlaceOnly resizes running pods in place and never evicts, for kinds
// where eviction would destroy work nothing redoes. Without in-place support
// it only counts.
func (p *Patcher) resizeInPlaceOnly(ctx context.Context, pods []*corev1.Pod, t targets, s ApplySettings) (Result, error) {
	c := newChanges()
	logger := log.FromContext(ctx)
	if !p.inPlace {
		logger.V(1).Info("in-place resize disabled on this cluster; deferring to next pod creation via webhook")
		return c.result(pods, t, s.Tolerance, nil)
	}

	var errs []error
	processed, skipped := 0, 0
	for _, pod := range pods {
		if ctx.Err() != nil {
			return c.result(pods, t, s.Tolerance, ctx.Err())
		}
		if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
			logger.V(1).Info("skipping pod", "pod", pod.Name, "phase", pod.Status.Phase, "deleting", pod.DeletionTimestamp != nil)
			skipped++
			continue
		}
		recs := t.of(pod)
		plan := planFor(pod, recs, s.Tolerance)
		c.suppressedDecreases(recs, plan)
		processed++
		if why := p.givenUp(plan); why != "" {
			logger.Info("staged in-place resize of a request given up on, the pod keeps its resources until it ends", "pod", pod.Name, "reason", why)
			continue
		}
		plan.submit, plan.held = allowedOn(pod, plan.recs, s.Maintenance.At(p.clock.Now()))
		written, outcome, err := p.resizePodInPlaceNoEvict(ctx, pod, plan)
		if err != nil {
			errs = append(errs, fmt.Errorf("pod %s: %w", pod.Name, err))
		}
		c.settled(pod, plan, written, outcome)
		if len(written) > 0 {
			c.resized(pod, written, plan, outcome)
		}
	}
	logger.Info("in-place resize pass complete", "processed", processed, "skipped", skipped, "resized", len(c.res.Resized), "errors", len(errs))
	return c.result(pods, t, s.Tolerance, errors.Join(errs...))
}

// givenUp is why the pass no longer resizes the pod of plan in place, or ""
// while it does.
func (p *Patcher) givenUp(plan podPlan) string {
	return plan.staged.givenUp(p.clock.Now(), p.resizeDeferredTimeout)
}

// unapplyStrategy decides what happens when the apiserver rejects an
// in-place resize as invalid for the pod. The hook returns what became of the
// eviction it fell back to, if it did.
type unapplyStrategy struct {
	unappliedLog string
	onUnapplied  func(ctx context.Context, pod *corev1.Pod) (podOutcome, error)
}

// resizePodInPlaceNoEvict mirrors patchPodInPlace but never evicts, for
// in-place-only kinds and for a change that never evicts: a pod it cannot
// resize keeps its resources until it is replaced.
func (p *Patcher) resizePodInPlaceNoEvict(ctx context.Context, pod *corev1.Pod, plan podPlan) ([]string, podOutcome, error) {
	return p.resizePodInPlaceWith(ctx, pod, plan, unapplyStrategy{
		unappliedLog: "in-place resize not applied, the pod keeps its resources until it is replaced",
		onUnapplied: func(context.Context, *corev1.Pod) (podOutcome, error) {
			return evictionNone, nil
		},
	})
}

// resizePodInPlaceWith is the in-place resize body shared by patchPodInPlace
// and resizePodInPlaceNoEvict, for a pod the pass has not given up resizing.
// It returns the containers the resizes it submitted changed, what became of
// the eviction it fell back to instead, if it did, or why it withheld a
// resize, and the error.
func (p *Patcher) resizePodInPlaceWith(ctx context.Context, pod *corev1.Pod, plan podPlan, strat unapplyStrategy) (written []string, outcome podOutcome, err error) {
	logger := log.FromContext(ctx).WithValues("pod", pod.Name, "namespace", pod.Namespace)

	base := pod.DeepCopy()
	r := resized(logger, pod, plan.submit)
	if plan.held {
		logger.Info("in-place resize withheld, or a part of it: no maintenance window allows it now", "resized", slices.Concat(r.regular, r.sidecars))
	}
	if len(r.regular) == 0 && len(r.sidecars) == 0 {
		switch staged := plan.staged; {
		case plan.held:
		case staged.unenacted():
			logger.Info("staged in-place resize of a request not enacted, left to the kubelet", "verdict", staged.verdict)
		case staged.verdict != "":
			logger.Info("the staged resize is one a pod is never evicted for, left to the kubelet or the pod's replacement", "verdict", staged.verdict)
		default:
			logger.V(1).Info("pod already at target resources, no in-place patch needed")
		}
		return nil, evictionNone, nil
	}

	// Each /resize call is judged on its own, as the apiserver judges it, and
	// on one read: the second call must not count the first twice.
	room := p.roomFor(ctx, pod)
	fits := func(after *corev1.Pod) bool {
		refusing := room.ForResize(base, after)
		if refusing != "" {
			logger.Info("in-place resize withheld: the namespace's quota has no room for it", "quota", refusing)
		}
		return refusing == ""
	}

	// Sidecars are resized in a separate /resize call: they need extra feature
	// gates and a rejection must not block the regular containers.
	after := base.DeepCopy()
	after.Spec.Containers = r.containers
	switch {
	case len(r.regular) == 0:
	case !fits(after):
		outcome = withheldNoRoom
	default:
		pod.Spec.Containers = r.containers
		switch answer, err := p.submitInPlaceResize(ctx, pod, base); {
		case err != nil:
			return nil, evictionNone, err
		case answer == resizeGone:
			return nil, evictionNone, nil
		// Never an eviction instead: its replacement would not fit either.
		case answer == resizeNoRoom:
			outcome = withheldNoRoom
		case answer == resizeInvalid:
			logger.Info(strat.unappliedLog)
			outcome, err = strat.onUnapplied(ctx, pod)
			return nil, outcome, err
		default:
			written = r.regular
		}
	}

	if len(r.sidecars) == 0 {
		return written, outcome, nil
	}
	if outcome == withheldNoRoom {
		after.Spec.Containers = base.Spec.Containers
	}
	after.Spec.InitContainers = r.initContainers
	if !fits(after) {
		return written, withheldNoRoom, nil
	}
	if p.applySidecarResize(ctx, pod, base, r.initContainers) {
		written = append(written, r.sidecars...)
	}
	return written, outcome, nil
}

// staleResources is why a pod is evicted when the kubelet gave no verdict on
// it: what it runs differs from the Recommendation.
const staleResources = "stale resources"

// keptPod is a pod the pass did not evict because it was its member's last
// Ready one, and why the pass wanted it evicted.
type keptPod struct {
	pod *corev1.Pod
	why string
}

// stillKept returns kept as latest, a later read of the member's pods, leaves
// it: each pod as latest holds it, without the pods that are gone or ending
// and those the pass would no longer evict. A pod kept on the kubelet's
// verdict is evicted only while latest still shows a verdict the pass gives
// up on, and one kept on stale resources only while its requests still change.
func (p *Patcher) stillKept(kept []keptPod, latest []*corev1.Pod, t targets, tol Tolerance) []keptPod {
	read := make(map[types.UID]*corev1.Pod, len(latest))
	for _, pod := range latest {
		read[pod.UID] = pod
	}
	out := make([]keptPod, 0, len(kept))
	for _, k := range kept {
		pod, ok := read[k.pod.UID]
		if !ok || !countable(pod) {
			continue
		}
		plan := planFor(pod, t.of(pod), tol)
		var givenUp string
		if p.inPlace && pod.Status.Phase == corev1.PodRunning {
			givenUp = p.givenUp(plan)
		}
		switch {
		case givenUp != "":
			out = append(out, keptPod{pod: pod, why: givenUp})
		case k.why == staleResources && plan.change == requestChange:
			out = append(out, keptPod{pod: pod, why: staleResources})
		}
	}
	return out
}

// recycle resizes or evicts stale pods one at a time. It evicts only past
// the gate and waits after each eviction for the pods the member wants, so a
// recommendation whose replacements crash, never turn Ready or are never
// created costs the member one pod, within a pass or across passes. A pod
// kept as the member's last Ready one is asked again once the pass has
// replaced others.
func (p *Patcher) recycle(ctx context.Context, rule applyRule, m Member, pods []*corev1.Pod, t targets, s ApplySettings) (Result, error) {
	c := newChanges()
	logger := log.FromContext(ctx).WithValues("namespace", m.Object.GetNamespace(), "member", m.Object.GetName())
	strategy := "eviction"
	if p.inPlace {
		strategy = "inPlace"
	}
	logger.V(1).Info("listed pods for recycle", "count", len(pods), "strategy", strategy)

	sortPodsForRecycle(pods)
	// Read before the loop: an in-place resize rewrites the spec of the pod it
	// resizes, and a stale pod resized this pass is no proof against the
	// recommendation.
	gate := p.evictionGateFor(ctx, rule, m, pods, t, s)
	stale := func(pod *corev1.Pod) bool { return planFor(pod, t.of(pod), s.Tolerance).stale() }
	known := pods

	var (
		errs []error
		kept []keptPod
	)
	processed, skipped := 0, 0
	refused, halted := false, false
	var judged []*corev1.Pod
	rest := pods
	replaced := func(pod *corev1.Pod) bool {
		c.evicted(pod, t.of(pod))
		after, waitErr := p.waitForReplacement(ctx, rule, m, pod, known, stale)
		if waitErr != nil {
			errs = append(errs, fmt.Errorf("after evicting %s: %w", pod.Name, waitErr))
			logger.Info("halting eviction loop for this reconcile", "reason", waitErr.Error())
			return false
		}
		// A wait lasts as long as a replacement takes, and the eviction it
		// follows frees room on the node: meanwhile the kubelet enacts a resize
		// it had deferred, a pod ends, a spec changes. No pod is judged or
		// counted on a read older than the last wait.
		known = after
		judged, rest = c.asOf(judged, after), c.asOf(rest, after)
		kept = p.stillKept(kept, after, t, s.Tolerance)
		return true
	}
	for len(rest) > 0 {
		pod := rest[0]
		judged, rest = append(judged, pod), rest[1:]
		if ctx.Err() != nil {
			return c.result(judged, t, s.Tolerance, ctx.Err())
		}
		if pod.DeletionTimestamp != nil {
			logger.V(1).Info("skipping terminating pod", "pod", pod.Name)
			skipped++
			continue
		}
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			logger.V(1).Info("skipping terminal pod", "pod", pod.Name, "phase", pod.Status.Phase)
			skipped++
			continue
		}
		// Plan per pod: siblings may carry different current allocations, and
		// a DaemonSet's the Recommendation of another node size.
		recs := t.of(pod)
		plan := planFor(pod, recs, s.Tolerance)
		c.suppressedDecreases(recs, plan)
		var (
			written []string
			outcome podOutcome
			err     error
		)
		inPlace := p.inPlace && pod.Status.Phase == corev1.PodRunning
		var givenUp string
		if inPlace {
			givenUp = p.givenUp(plan)
			plan.submit, plan.held = allowedOn(pod, plan.recs, s.Maintenance.At(p.clock.Now()))
		}
		why := cmp.Or(givenUp, staleResources)
		switch {
		// Before anything is submitted: the Recommendation moving between
		// passes must not keep a pod from its eviction.
		case givenUp != "":
			outcome, err = p.submitEviction(ctx, pod, why, gate)
		case inPlace && plan.change == nonEvictingChange:
			written, outcome, err = p.resizePodInPlaceNoEvict(ctx, pod, plan)
		case inPlace:
			written, outcome, err = p.patchPodInPlace(ctx, pod, plan, gate)
		// A pod that is not Running cannot be resized in place, so one whose
		// requests change is evicted in both modes: one stuck Pending on an
		// oversized request is exactly what the webhook should re-inject.
		case plan.change == requestChange:
			outcome, err = p.submitEviction(ctx, pod, why, gate)
		case plan.change == nonEvictingChange:
			logger.V(1).Info("only limits differ or requests rise by less than the upsize threshold, left to the pod's replacement", "pod", pod.Name)
		default:
			logger.V(1).Info("pod already running recommended resources, eviction skipped", "pod", pod.Name)
		}
		c.settled(pod, plan, written, outcome)
		// The loop goes on past a refused eviction: the gate holds back
		// evictions alone, and the pods after this one may resize in place.
		if err != nil && errors.Is(err, gate.halted) {
			if !refused {
				refused = true
				errs = append(errs, err)
				logger.Info("evicting nothing in this reconcile", "reason", err.Error())
			}
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("pod %s: %w", pod.Name, err))
		}
		processed++
		if len(written) > 0 {
			c.resized(pod, written, plan, outcome)
		}
		if outcome == withheldLastReady {
			kept = append(kept, keptPod{pod: pod, why: why})
		}
		if outcome == evictionCreated && !replaced(pod) {
			halted = true
			break
		}
	}
	// The replacements of the pods evicted since are Ready by now, so a pod
	// kept as the last Ready one may no longer be.
	again := !halted && len(c.res.Evicted) > 0
	for len(kept) > 0 {
		k := kept[0]
		kept = kept[1:]
		if ctx.Err() != nil {
			return c.result(judged, t, s.Tolerance, ctx.Err())
		}
		outcome := withheldLastReady
		if again {
			var err error
			if outcome, err = p.submitEviction(ctx, k.pod, k.why, gate); err != nil {
				errs = append(errs, fmt.Errorf("pod %s: %w", k.pod.Name, err))
			}
		}
		if why, ok := outcome.withheld(); ok {
			c.res.withhold(k.pod, why)
		}
		if outcome == evictionCreated {
			again = replaced(k.pod)
		}
	}
	logger.Info("recycle pass complete", "processed", processed, "skipped", skipped,
		"resized", len(c.res.Resized), "evicted", len(c.res.Evicted), "withheld", c.res.Withheld,
		"errors", len(errs), "strategy", strategy)
	return c.result(judged, t, s.Tolerance, errors.Join(errs...))
}

// patchPodInPlace resizes a pod whose requests change in place, falling back
// to eviction when the resize is rejected as Invalid. It returns what
// resizePodInPlaceWith does.
func (p *Patcher) patchPodInPlace(ctx context.Context, pod *corev1.Pod, plan podPlan, gate evictionGate) ([]string, podOutcome, error) {
	return p.resizePodInPlaceWith(ctx, pod, plan, unapplyStrategy{
		unappliedLog: "falling back to eviction",
		onUnapplied: func(ctx context.Context, pod *corev1.Pod) (podOutcome, error) {
			return p.submitEviction(ctx, pod, staleResources, gate)
		},
	})
}

// resizeAnswer is how the apiserver answered a submitted resize.
type resizeAnswer int

const (
	resizeAccepted resizeAnswer = iota
	// resizeInvalid: rejected for this pod, which is reverted to base.
	resizeInvalid
	// resizeGone: the pod no longer exists.
	resizeGone
	// resizeNoRoom: a ResourceQuota refuses it; the pod is reverted to base.
	resizeNoRoom
	// resizeFailed: the request failed otherwise; the error says why.
	resizeFailed
)

// submitInPlaceResize patches the /resize subresource with the diff from
// base to pod.
func (p *Patcher) submitInPlaceResize(ctx context.Context, pod, base *corev1.Pod) (resizeAnswer, error) {
	logger := log.FromContext(ctx).WithValues("pod", pod.Name, "namespace", pod.Namespace)

	logger.V(1).Info("attempting in-place resize via /resize subresource")
	err := p.client.SubResource("resize").Patch(ctx, pod, client.MergeFrom(base))
	switch {
	case err == nil:
		logger.Info("in-place resize applied")
		return resizeAccepted, nil
	case apierrors.IsInvalid(err):
		logger.Info("in-place resize rejected as invalid for this pod (e.g. QoS class change)", "err", err.Error())
		revertStagedResize(pod, base)
		return resizeInvalid, nil
	case apierrors.IsNotFound(err):
		logger.Info("pod gone before in-place resize, skipping")
		return resizeGone, nil
	// Another pod took the room since the quotas were read.
	case quota.IsRefusal(err):
		logger.Info("in-place resize withheld: the namespace's quota has no room for it", "err", err.Error())
		revertStagedResize(pod, base)
		return resizeNoRoom, nil
	default:
		return resizeFailed, err
	}
}

// revertStagedResize restores the server's container specs so a later staleness
// check compares against what actually runs.
func revertStagedResize(pod, base *corev1.Pod) {
	pod.Spec.Containers = base.Spec.Containers
	pod.Spec.InitContainers = base.Spec.InitContainers
}

// applySidecarResize submits a best-effort /resize for sidecar init
// containers; on rejection the original resources are restored.
func (p *Patcher) applySidecarResize(ctx context.Context, pod, base *corev1.Pod, initContainers []corev1.Container) bool {
	logger := log.FromContext(ctx).WithValues("pod", pod.Name, "namespace", pod.Namespace)
	sidecarBase := pod.DeepCopy()
	sidecarBase.Spec.InitContainers = base.Spec.InitContainers
	pod.Spec.InitContainers = initContainers
	if err := p.client.SubResource("resize").Patch(ctx, pod, client.MergeFrom(sidecarBase)); err != nil {
		logger.Info("sidecar in-place resize not accepted, will apply at next pod creation",
			"err", err.Error())
		pod.Spec.InitContainers = base.Spec.InitContainers
		return false
	}
	logger.Info("sidecar in-place resize applied")
	return true
}

// evictionGate is what can hold back an eviction in one recycle pass.
type evictionGate struct {
	ignoreSafeToEvict bool
	// halted, when set, is returned instead of evicting.
	halted error
	// held, when set, is why nothing is evicted, without failing the pass.
	held string
	// ownPods, when set, lists the member's own pods, and an eviction that
	// would take the last Ready one of them is withheld (docs/adr/0013).
	ownPods func(context.Context) ([]*corev1.Pod, error)
	// noRoom names the ResourceQuota that has no room for the replacement of
	// pod, or "".
	noRoom func(ctx context.Context, pod *corev1.Pod) string
	// maintenance says whether an eviction is allowed when it is asked for.
	maintenance maintenance.Schedule
}

// podOutcome is what became of a pod the pass asked a change of, beside the
// resize it submitted.
type podOutcome int

const (
	// evictionNone: none was created. The gate held it back, the pod is
	// annotated safe-to-evict=false, a PodDisruptionBudget blocks it, the pod
	// is gone, or the request failed.
	evictionNone podOutcome = iota
	// evictionCreated: the apiserver accepted the Eviction.
	evictionCreated
	// withheldLastReady: no eviction was created, the pod being Ready and no
	// other live pod of its member.
	withheldLastReady
	// withheldNoRoom: the pod was not evicted, and not resized or only in
	// part, its namespace's quotas having no room for what it would become.
	withheldNoRoom
	// withheldForWindow: no eviction was created, no maintenance window
	// allowing one now.
	withheldForWindow
)

func (o podOutcome) withheld() (Withholding, bool) {
	switch o {
	case withheldLastReady:
		return WithheldLastReady, true
	case withheldNoRoom:
		return WithheldQuota, true
	case withheldForWindow:
		return WithheldMaintenance, true
	}
	return "", false
}

// submitEviction creates the Eviction without a staleness gate: the caller
// decided the pod's plan allows one. It is the single gate check for every
// eviction trigger.
func (p *Patcher) submitEviction(ctx context.Context, pod *corev1.Pod, why string, gate evictionGate) (podOutcome, error) {
	logger := log.FromContext(ctx).WithValues("pod", pod.Name, "namespace", pod.Namespace)

	// First, so a pass neither fails on its gate nor lists pods for an eviction
	// it may not make at this hour.
	if gate.maintenance.At(p.clock.Now()) != maintenance.Everything {
		logger.Info("eviction withheld: no maintenance window allows one now", "reason", why)
		return withheldForWindow, nil
	}
	if !gate.ignoreSafeToEvict && pod.Annotations[SafeToEvictAnnotation] == "false" {
		logger.Info("eviction skipped: pod annotated safe-to-evict=false",
			"reason", why,
			"override", "spec.rightSizing.update.eviction.ignoreAutoscalerSafeToEvictAnnotations")
		return evictionNone, nil
	}
	if gate.halted != nil {
		return evictionNone, gate.halted
	}
	if gate.held != "" {
		logger.Info("eviction withheld for this reconcile", "reason", why, "withheld", gate.held)
		return evictionNone, nil
	}
	// Its Eviction would be accepted and the pod would stay, terminating, with
	// no kubelet to end it: the wait would time out on it, and a DaemonSet
	// would then stay short of a pod for as long as the node is broken.
	if p.onBrokenNode(ctx, pod) {
		logger.Info("eviction withheld: the pod's node is not Ready", "reason", why, "node", pod.Spec.NodeName)
		return evictionNone, nil
	}
	if refusing := gate.noRoom(ctx, pod); refusing != "" {
		logger.Info("eviction withheld: the namespace's quota has no room for the replacement", "reason", why, "quota", refusing)
		return withheldNoRoom, nil
	}
	// Listed at each eviction: after an eviction and its wait, the Ready pods
	// are no longer those the pass listed.
	if gate.ownPods != nil {
		own, err := gate.ownPods(ctx)
		if err != nil {
			return evictionNone, fmt.Errorf("listing the member's pods before an eviction: %w", err)
		}
		if isLastReady(pod, own) {
			logger.V(1).Info("eviction withheld: the pod is the last Ready one of its workload", "reason", why)
			return withheldLastReady, nil
		}
	}

	eviction := &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pod.Name,
			Namespace: pod.Namespace,
		},
	}

	logger.Info("evicting pod", "reason", why)
	err := p.client.SubResource("eviction").Create(ctx, pod, eviction)
	if err == nil {
		return evictionCreated, nil
	}
	if apierrors.IsNotFound(err) {
		logger.Info("pod already deleted, skipping eviction")
		return evictionNone, nil
	}
	if apierrors.IsTooManyRequests(err) {
		// 429 means a PodDisruptionBudget is blocking; retried next reconcile.
		logger.Info("eviction blocked by PodDisruptionBudget, will retry")
		return evictionNone, nil
	}
	return evictionNone, err
}

// isLastReady reports whether evicting pod would leave its member, whose pods
// are own, with no Ready pod: pod is Ready there and no other live pod is. A
// pod that is not Ready serves nothing, and one that is terminating is on its
// way out.
func isLastReady(pod *corev1.Pod, own []*corev1.Pod) bool {
	ready := false
	for _, o := range own {
		if !countable(o) || !isPodReady(o) {
			continue
		}
		if o.Name != pod.Name || o.UID != pod.UID {
			return false
		}
		ready = true
	}
	return ready
}

// What holds back a pass's evictions, or fails the wait for a replacement.
// Each is wrapped by the error that names the pod or the counts.
var (
	// errCrashLoopBackOff: a pod carrying the recommendation crash-loops,
	// before the loop or during the post-eviction wait.
	errCrashLoopBackOff = errors.New("pod in CrashLoopBackOff; aborting eviction loop")
	// errUnschedulable: a pod already carrying the recommendation has found
	// no node for longer than a replacement may take to arrive.
	errUnschedulable = errors.New("pod carrying the recommendation is unschedulable; evicting nothing")
	// errNotReady: a pod already carrying the recommendation has not been
	// Ready for longer than a replacement may take to arrive.
	errNotReady = errors.New("pod carrying the recommendation is not Ready; evicting nothing")
	// errShortOfPods: before the loop, the member has fewer live pods than
	// it wants and none of its pods is terminating.
	errShortOfPods = errors.New("fewer live pods than the workload wants; evicting nothing")
	// errEvictedPodRemains, errReplacementNotCreated and
	// errReplacementNotReady are what the wait for a replacement timed out
	// on.
	errEvictedPodRemains     = errors.New("evicted pod not gone")
	errReplacementNotCreated = errors.New("replacement not created")
	errReplacementNotReady   = errors.New("replacement not Ready")
)

// evictionGateFor judges once, before a pass's loop, whether the member shows
// that a replacement would arrive healthy. The post-eviction wait only sees
// what happens during the pass that evicted, so without this each pass would
// evict one more pod before halting on the same replacement, missing or not
// Ready. Only a live pod already carrying its Recommendation is evidence: a
// stale one that crash-loops, cannot be scheduled or is not Ready is evicted
// like any other, since the new numbers may be its fix.
//
// One that is not Ready closes the gate whatever keeps it from being Ready,
// unless its node is broken (onBrokenNode): what the pod shows there is the
// node's doing. Crash-looping, it fails the pass at once. Otherwise it may only be starting,
// or waiting for a node an autoscaler is provisioning: the evictions are
// withheld without failing for as long as a replacement may take to arrive,
// and the pass fails past that.
func (p *Patcher) evictionGateFor(ctx context.Context, rule applyRule, m Member, pods []*corev1.Pod, t targets, s ApplySettings) evictionGate {
	gate := evictionGate{
		ignoreSafeToEvict: s.IgnoreSafeToEvict,
		maintenance:       s.Maintenance,
		noRoom: func(ctx context.Context, pod *corev1.Pod) string {
			return p.roomToReplace(ctx, pod, m, t.of(pod))
		},
	}
	if !s.EvictLastReady {
		gate.ownPods = func(ctx context.Context) ([]*corev1.Pod, error) { return rule.podsOf(ctx, p.client, m) }
	}
	var (
		unready *corev1.Pod
		since   time.Time
	)
	for _, pod := range pods {
		if !countable(pod) || planFor(pod, t.of(pod), s.Tolerance).stale() {
			continue
		}
		crashing := hasCrashLoopBackOff(pod)
		if !crashing && isPodReady(pod) {
			continue
		}
		if p.onBrokenNode(ctx, pod) {
			log.FromContext(ctx).Info("pod already running the recommendation is on a node that is not Ready; it does not hold back evictions",
				"pod", pod.Name, "node", pod.Spec.NodeName)
			continue
		}
		if crashing {
			gate.halted = fmt.Errorf("%w: %s already runs the recommendation", errCrashLoopBackOff, pod.Name)
			return gate
		}
		if t := notReadySince(pod); unready == nil || t.Before(since) {
			unready, since = pod, t
		}
	}
	var (
		waited time.Duration
		state  = "not Ready"
	)
	if unready != nil {
		waited = p.clock.Since(since)
		cause := errNotReady
		if isUnschedulable(unready) {
			cause, state = errUnschedulable, "unschedulable"
		}
		if waited >= p.readyTimeout {
			gate.halted = fmt.Errorf("%w: %s, for %s", cause, unready.Name, waited.Round(time.Second))
			return gate
		}
	}
	// A member short of pods while one of its own is terminating is being
	// rolled, restarted or drained: that pod is on its way to being replaced.
	// Short with none terminating, no replacement is being created. Nothing
	// dates that shortfall, so it fails at once: a pass landing between a
	// scale-up and the pod's creation fails once, and the next clears it.
	live := liveCount(pods)
	terminating := slices.IndexFunc(pods, func(pod *corev1.Pod) bool { return pod.DeletionTimestamp != nil })
	switch desired, err := p.desiredPods(ctx, m); {
	case err != nil:
		gate.halted = err
	case live < desired && terminating >= 0:
		gate.held = fmt.Sprintf("%d live pods of %d wanted while %s is terminating", live, desired, pods[terminating].Name)
	case live < desired:
		gate.halted = fmt.Errorf("%w: %d live, %d wanted", errShortOfPods, live, desired)
	case unready != nil:
		gate.held = fmt.Sprintf("%s already runs the recommendation and has been %s for %s", unready.Name, state, waited.Round(time.Second))
	}
	return gate
}

// quotaDeadline bounds what one judgment reads of a namespace. A list through
// an informer that cannot sync fails only when its deadline expires. A
// variable only for the tests, which cannot wait for it.
var quotaDeadline = 2 * time.Second

// roomFor is the Room of pod's namespace. Quotas that cannot be read refuse
// nothing: the apiserver judges the change in any case.
func (p *Patcher) roomFor(ctx context.Context, pod *corev1.Pod) quota.Room {
	ctx, cancel := context.WithTimeout(ctx, quotaDeadline)
	defer cancel()
	room, err := quota.RoomIn(ctx, p.client, pod.Namespace)
	if err != nil {
		log.FromContext(ctx).Info("reading the namespace's quotas failed; they hold nothing back", "pod", pod.Name, "err", err.Error())
		return quota.Room{}
	}
	return room
}

// roomToReplace names the ResourceQuota that has no room for the replacement
// of pod, a pod of m, or "". The webhook injects recs into it only when the
// quotas have room for the result.
//
// The replacement may be admitted while the quotas still charge pod: a
// Deployment creates it while pod terminates, and any kind's can come before
// the quotas' usage is lowered, some time after pod is gone. Had they room then
// for what it declares and not for the Recommendation, it would start on its
// template and be evicted again by the next pass, for ever. With room for
// neither it is refused, and created again once pod is no longer charged.
func (p *Patcher) roomToReplace(ctx context.Context, pod *corev1.Pod, m Member, recs map[string]ContainerRecommendation) string {
	room := p.roomFor(ctx, pod)
	if room.Unlimited() {
		return ""
	}
	readCtx, cancel := context.WithTimeout(ctx, quotaDeadline)
	defer cancel()
	bounds, err := limitrange.NewReader(p.client).ForNamespace(readCtx, pod.Namespace)
	if err != nil {
		log.FromContext(ctx).Info("reading the namespace's LimitRanges failed; its quotas hold nothing back", "pod", pod.Name, "err", err.Error())
		return ""
	}
	declared := m.declares(pod, bounds)
	injected := Inject(declared.Spec.Containers, declared.Spec.InitContainers, false, recs).On(declared)
	if refusing := room.ForReplacement(pod, injected); refusing != "" {
		return refusing
	}
	if room.ForNew(declared) == "" {
		return room.ForNew(injected)
	}
	return ""
}

// declares is pod as m's workload would create it again: with the CPU and
// memory its template declares, completed as the apiserver completes them in a
// namespace of bounds. What pod itself holds where the template declares
// nothing may be an earlier Recommendation. A container the template lacks was
// added at admission, and keeps what it has.
func (m Member) declares(pod *corev1.Pod, bounds limitrange.Bounds) *corev1.Pod {
	out := pod.DeepCopy()
	out.Status = corev1.PodStatus{}
	reset := func(cs, template []corev1.Container) {
		for i := range cs {
			at := slices.IndexFunc(template, func(c corev1.Container) bool { return c.Name == cs[i].Name })
			if at < 0 {
				continue
			}
			for _, name := range cpuAndMemory {
				delete(cs[i].Resources.Requests, name)
				delete(cs[i].Resources.Limits, name)
				if q, ok := template[at].Resources.Limits[name]; ok {
					setQuantity(&cs[i].Resources.Limits, name, &q)
					setQuantity(&cs[i].Resources.Requests, name, &q)
				}
				if q, ok := template[at].Resources.Requests[name]; ok {
					setQuantity(&cs[i].Resources.Requests, name, &q)
				}
			}
			cs[i] = bounds.Defaulted(cs[i])
		}
	}
	reset(out.Spec.Containers, m.Containers)
	reset(out.Spec.InitContainers, m.InitContainers)
	return out
}

// onBrokenNode reports whether pod is bound to a node that is not Ready or no
// longer exists. Nothing such a pod shows says anything of its Recommendation,
// and no kubelet is there to end it. A cordoned node is not broken. A pod bound
// to no node is on none, and neither is one whose node cannot be read: a failed
// read must not open the gate.
func (p *Patcher) onBrokenNode(ctx context.Context, pod *corev1.Pod) bool {
	if pod.Spec.NodeName == "" {
		return false
	}
	ready, err := capacity.ReadNodeReady(ctx, p.client, pod.Spec.NodeName)
	if err != nil {
		log.FromContext(ctx).V(1).Info("reading the node of a pod failed; the pod counts as on a Ready node",
			"pod", pod.Name, "node", pod.Spec.NodeName, "err", err.Error())
		return false
	}
	return !ready
}

// isUnschedulable reports whether the scheduler has found no node for pod.
func isUnschedulable(pod *corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable
	})
}

// notReadySince dates how long pod, which is not Ready, has not been: since
// its Ready condition last left True or the scheduler first found it no
// node, and no earlier than its creation. A pod that carries none of those
// dates reads as not Ready for ever.
func notReadySince(pod *corev1.Pod) time.Time {
	since := pod.CreationTimestamp.Time
	for _, c := range pod.Status.Conditions {
		notReady := c.Type == corev1.PodReady && c.Status != corev1.ConditionTrue
		unscheduled := c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse
		if (notReady || unscheduled) && c.LastTransitionTime.After(since) {
			since = c.LastTransitionTime.Time
		}
	}
	return since
}

// desiredPods reads afresh how many pods m wants: an autoscaler may have
// scaled it since the inventory read m.Object, or since the last poll.
func (p *Patcher) desiredPods(ctx context.Context, m Member) (int, error) {
	obj := ObjectForKind(m.Kind)
	if obj == nil {
		return 0, fmt.Errorf("%w: no object to read the desired pods of kind %q from", ErrRefused, m.Kind)
	}
	key := client.ObjectKeyFromObject(m.Object)
	if err := p.client.Get(ctx, key, obj); err != nil {
		return 0, fmt.Errorf("reading the pods %s %s wants: %w", m.Kind, key, err)
	}
	// Its pods are told apart by its UID: another object under the same name
	// says nothing about them.
	if obj.GetUID() != m.Object.GetUID() {
		return 0, fmt.Errorf("reading the pods %s %s wants: it was replaced by another object", m.Kind, key)
	}
	return DesiredPods(m.Kind, obj)
}

// waitForReplacement blocks until the evicted pod is gone and the member has
// the pods it wants, none of them Pending or not Ready, and returns the
// member's pods as it then read them. It fails when the timeout fires or a pod
// carrying its Recommendation, as a replacement does, enters CrashLoopBackOff.
// before is the member's pods as the pass last read them, the evicted pod
// among them.
//
// The pods it wants are min(live pods in before, desired now): a replacement
// the apiserver rejects never shows up as a pending pod, so "nothing pending"
// alone would pass, while a member an autoscaler scales down during the wait
// wants fewer and passes.
//
// The wait is for the replacement of what was evicted. A pod that is still
// stale says nothing of the Recommendation: crash-looping, it does not abort
// the wait, and already not Ready in before, it does not hold it. Pods are
// told apart by UID because a StatefulSet's replacement takes the evicted
// pod's name.
//
// A pod on a broken node (onBrokenNode) neither aborts nor holds the wait, as
// it does not close the gate: held by it, every pass the gate let through
// would end on the wait's timeout.
func (p *Patcher) waitForReplacement(ctx context.Context, rule applyRule, m Member, evicted *corev1.Pod, before []*corev1.Pod, stale func(*corev1.Pod) bool) ([]*corev1.Pod, error) {
	logger := log.FromContext(ctx).WithValues("namespace", evicted.Namespace, "evictedName", evicted.Name, "evictedUID", evicted.UID)

	liveBefore := liveCount(before)
	notReadyBefore := map[types.UID]bool{}
	for _, pod := range before {
		if pod.UID != "" && isProgressing(pod) {
			notReadyBefore[pod.UID] = true
		}
	}

	deadline := p.clock.Now().Add(p.readyTimeout)
	for {
		pods, err := rule.podsOf(ctx, p.client, m)
		if err != nil {
			return nil, fmt.Errorf("listing pods while waiting for replacement: %w", err)
		}
		desired, err := p.desiredPods(ctx, m)
		if err != nil {
			return nil, err
		}

		evictedGone := true
		live, pending := 0, 0
		for _, pod := range pods {
			if pod.UID == evicted.UID && evicted.UID != "" {
				evictedGone = false
				continue
			}
			if evicted.UID == "" && pod.Name == evicted.Name {
				evictedGone = false
				continue
			}
			isStale := stale(pod)
			crashing := !isStale && hasCrashLoopBackOff(pod)
			alreadyUnwell := isStale && notReadyBefore[pod.UID]
			awaited := isProgressing(pod) && !alreadyUnwell
			if (crashing || awaited) && p.onBrokenNode(ctx, pod) {
				crashing, awaited = false, false
			}
			if crashing {
				logger.Info("crashloop detected during replacement wait", "pod", pod.Name)
				return nil, fmt.Errorf("%w: %s", errCrashLoopBackOff, pod.Name)
			}
			if countable(pod) {
				live++
			}
			if awaited {
				pending++
			}
		}

		wanted := min(liveBefore, desired)
		if evictedGone && live >= wanted && pending == 0 {
			logger.V(1).Info("member has the pods it wants; resuming eviction loop", "live", live, "wanted", wanted)
			return pods, nil
		}

		if p.clock.Now().After(deadline) {
			cause := errReplacementNotReady
			switch {
			case !evictedGone:
				cause = errEvictedPodRemains
			case live < wanted:
				cause = errReplacementNotCreated
			}
			return nil, fmt.Errorf("timed out after %s waiting for replacement: %w (%d live pods, %d wanted, %d pending or not Ready)",
				p.readyTimeout, cause, live, wanted, pending)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.clock.After(p.readyPollInterval):
		}
	}
}

// isProgressing reports whether a pod is Pending or Running but not Ready.
// Terminating and terminal pods do not count, or the wait would deadlock.
func isProgressing(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil {
		return false
	}
	switch pod.Status.Phase {
	case corev1.PodSucceeded, corev1.PodFailed:
		return false
	case corev1.PodPending:
		return true
	}
	return !isPodReady(pod)
}

// hasCrashLoopBackOff reports whether any container, init or ephemeral
// container is waiting in CrashLoopBackOff.
func hasCrashLoopBackOff(pod *corev1.Pod) bool {
	return containersCrashing(pod.Status.ContainerStatuses) ||
		containersCrashing(pod.Status.InitContainerStatuses) ||
		containersCrashing(pod.Status.EphemeralContainerStatuses)
}

func containersCrashing(cs []corev1.ContainerStatus) bool {
	return slices.ContainsFunc(cs, func(c corev1.ContainerStatus) bool {
		return c.State.Waiting != nil && c.State.Waiting.Reason == "CrashLoopBackOff"
	})
}

func isPodReady(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodRunning {
		return false
	}
	return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// sortPodsForRecycle orders StatefulSet pods by descending ordinal, matching
// the StatefulSet update sequence, and everything else by name.
func sortPodsForRecycle(pods []*corev1.Pod) {
	if len(pods) == 0 {
		return
	}
	if anyOwnedByStatefulSet(pods) {
		slices.SortStableFunc(pods, func(a, b *corev1.Pod) int {
			oa, aok := podOrdinal(a)
			ob, bok := podOrdinal(b)
			if !aok || !bok {
				return cmp.Compare(b.Name, a.Name)
			}
			return cmp.Compare(ob, oa)
		})
		return
	}
	slices.SortStableFunc(pods, func(a, b *corev1.Pod) int {
		return cmp.Compare(a.Name, b.Name)
	})
}

// anyOwnedByStatefulSet reports whether any pod in the slice is owned by a
// StatefulSet; one is enough since the slice holds peers of one workload.
func anyOwnedByStatefulSet(pods []*corev1.Pod) bool {
	for _, pod := range pods {
		if IsOwnedByKind(pod.OwnerReferences, "StatefulSet") {
			return true
		}
	}
	return false
}

func podOrdinal(pod *corev1.Pod) (int, bool) {
	idx := strings.LastIndex(pod.Name, "-")
	if idx < 0 || idx == len(pod.Name)-1 {
		return 0, false
	}
	n, err := strconv.Atoi(pod.Name[idx+1:])
	if err != nil {
		return 0, false
	}
	return n, true
}

// isRestartableInitContainer reports whether an init container is a sidecar
// (restartPolicy=Always).
func isRestartableInitContainer(c corev1.Container) bool {
	return c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways
}

// resize is a pod's containers and init containers with a Recommendation
// applied, and the names of the regular and sidecar containers that changed.
type resize struct {
	containers, initContainers []corev1.Container
	regular, sidecars          []string
}

// resized applies recs to the pod's containers and init containers. Of the
// init containers only sidecars are resized: a classic one has already
// exited.
func resized(logger logr.Logger, pod *corev1.Pod, recs map[string]ContainerRecommendation) resize {
	r := resize{containers: slices.Clone(pod.Spec.Containers), initContainers: slices.Clone(pod.Spec.InitContainers)}
	for _, w := range Inject(pod.Spec.Containers, pod.Spec.InitContainers, false, recs).Writes {
		switch {
		case !w.Init:
			r.containers[w.Index].Resources = w.Resources
			r.regular = append(r.regular, w.Name)
		case isRestartableInitContainer(r.initContainers[w.Index]):
			r.initContainers[w.Index].Resources = w.Resources
			r.sidecars = append(r.sidecars, w.Name)
		default:
			continue
		}
		w.LogRaisedLimits(logger)
	}
	return r
}

// running returns the pod's containers and init containers with the
// resources they run with: those the kubelet reports it enacted, or else the
// spec's.
func running(pod *corev1.Pod) (containers, initContainers []corev1.Container) {
	enacted := enactedResources(pod)
	withEnacted := func(cs []corev1.Container) []corev1.Container {
		out := slices.Clone(cs)
		for i := range out {
			if r, ok := enacted[out[i].Name]; ok {
				out[i].Resources = r
			}
		}
		return out
	}
	return withEnacted(pod.Spec.Containers), withEnacted(pod.Spec.InitContainers)
}

// enactedResources maps each container, regular or init, whose status reports
// them to the resources the kubelet enacted, which lag the spec while a resize
// is staged.
func enactedResources(pod *corev1.Pod) map[string]corev1.ResourceRequirements {
	out := map[string]corev1.ResourceRequirements{}
	for _, s := range slices.Concat(pod.Status.ContainerStatuses, pod.Status.InitContainerStatuses) {
		if s.Resources != nil {
			out[s.Name] = *s.Resources
		}
	}
	return out
}
