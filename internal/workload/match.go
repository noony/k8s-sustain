package workload

import (
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
)

// podChange is what applying a Recommendation changes on a pod, ordered so
// the larger of two changes is the pod's.
type podChange int

const (
	noChange podChange = iota
	// nonEvictingChange: only limits differ (docs/adr/0009), or requests rise
	// by less than the upsize threshold (docs/adr/0012). It is resized in
	// place where the pod can be, never evicts a pod and is not stale.
	nonEvictingChange
	// requestChange: a request falls, or rises by at least the upsize
	// threshold. Everything else the Recommendation changes on the pod is
	// applied with it: a limit the guard raises along with the request, a
	// smaller increase of another request.
	requestChange
)

var cpuAndMemory = []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory}

// containerChange is what applying rec to a container changes in its
// CPU/memory requests and limits, the limit Inject raises to a request
// included.
//
// It is the single source of truth for "is this container already at the
// recommended size?": the stale count and the resize decision both gate on
// it, or they oscillate against each other.
//
// A nil rec field means "leave alone" and never changes anything. An unset
// request/limit reads as a zero Quantity, so unset and explicit zero compare
// equal. Remove*Limit changes nothing when the current limit is unset or zero.
// Comparison is numeric, so 1000m and 1 match while 100m and 101m do not.
//
// rec is read as it is: a decrease the downsize threshold withholds must
// already be cleared from it.
func containerChange(current corev1.ResourceRequirements, rec ContainerRecommendation, upsize Thresholds) podChange {
	out, _, changed := applyTo(current, rec)
	if !changed {
		return noChange
	}
	for _, name := range cpuAndMemory {
		from, to := current.Requests[name], out.Requests[name]
		if moved := to.Cmp(from); moved < 0 || (moved > 0 && !upsize.of(name).smallIncrease(from, to)) {
			return requestChange
		}
	}
	return nonEvictingChange
}

// podPlan is what applying a Recommendation means for one pod. Both what the
// pass applies to a pod and whether the pod counts stale read it, so the two
// cannot disagree.
type podPlan struct {
	// recs is the Recommendation with the decreases the tolerance withholds
	// on this pod cleared.
	recs map[string]ContainerRecommendation
	// change is what applying recs changes in the pod's spec.
	change podChange
	// staged is the kubelet's verdict on the resize the spec carries, which
	// counts whether or not recs changes the spec: a Recommendation that
	// moves between passes must not hide a request the pod never got
	// (docs/adr/0011).
	staged stagedResize
	// submit is what of recs the Policy's maintenance windows let an in-place
	// resize apply now, and held whether that leaves a change out.
	submit map[string]ContainerRecommendation
	held   bool
	// small lists the request increases below the upsize threshold: those
	// applying recs makes, and those of a staged resize the kubelet reports a
	// verdict on.
	small []smallIncrease
}

// smallIncrease is a request of a container rising by less than the upsize
// threshold.
type smallIncrease struct {
	container string
	resource  corev1.ResourceName
}

// planFor plans applying recs to pod under tol. Only regular and sidecar
// containers count: a classic init container has already exited.
func planFor(pod *corev1.Pod, recs map[string]ContainerRecommendation, tol Tolerance) podPlan {
	pl := podPlan{recs: clampRecsToTolerance(podContainers(pod), recs, tol.Downsize)}
	pl.submit = pl.recs
	pl.staged.verdict, pl.staged.since = resizeVerdict(pod)
	enacted := enactedResources(pod)
	for _, c := range resizable(pod) {
		target := c.Resources
		if rec, ok := pl.recs[c.Name]; ok {
			target, _, _ = applyTo(c.Resources, rec)
			pl.change = max(pl.change, containerChange(c.Resources, rec, tol.Upsize))
		}
		var (
			running  corev1.ResourceRequirements
			reported bool
		)
		if pl.staged.verdict != "" {
			running, reported = enacted[c.Name]
			pl.staged.observe(c.Resources, target, running, reported, tol.Upsize)
		}
		for _, name := range cpuAndMemory {
			band, staged := tol.Upsize.of(name), c.Resources.Requests[name]
			if band.smallIncrease(staged, target.Requests[name]) || (reported && band.smallIncrease(running.Requests[name], staged)) {
				pl.small = append(pl.small, smallIncrease{container: c.Name, resource: name})
			}
		}
	}
	return pl
}

// stale reports whether the pod counts stale: a request it runs differs from
// the Recommendation by more than the Policy tolerates. Its spec differs, or
// its spec carries a request the kubelet has not enacted and reports a
// verdict on (docs/adr/0011). A change that never evicts (limits alone, a
// request increase below the upsize threshold) is resized in place or waits
// for the pod's replacement, and like a suppressed decrease it is not drift.
func (pl podPlan) stale() bool { return pl.change == requestChange || pl.staged.unenacted() }

// heldIncreases names the resources whose small request increase the upsize
// threshold left unapplied on the pod, in a pass that evicted nothing and
// resized the containers written. A stale pod has none: the threshold is not
// what keeps it as it is.
func (pl podPlan) heldIncreases(written []string) []corev1.ResourceName {
	if pl.stale() {
		return nil
	}
	var out []corev1.ResourceName
	for _, inc := range pl.small {
		if !slices.Contains(written, inc.container) && !slices.Contains(out, inc.resource) {
			out = append(out, inc.resource)
		}
	}
	return out
}

// settledByResize reports whether a resize submitted on the plan leaves the
// pod counted as fixed for the pass. One submitted onto a request the kubelet
// had not enacted does not, nor one that left a change out: the pod still runs
// something else, and the count after the pass reads it again.
func (pl podPlan) settledByResize() bool { return !pl.staged.unenacted() && !pl.held }

// resizable returns the containers of pod a resize can change: the regular
// ones and the sidecars.
func resizable(pod *corev1.Pod) []corev1.Container {
	out := make([]corev1.Container, 0, len(pod.Spec.Containers)+len(pod.Spec.InitContainers))
	out = append(out, pod.Spec.Containers...)
	for _, c := range pod.Spec.InitContainers {
		if isRestartableInitContainer(c) {
			out = append(out, c)
		}
	}
	return out
}

// stagedResize is the kubelet's verdict on a resize a pod's spec carries and
// the pod does not run yet.
type stagedResize struct {
	// verdict is Deferred, Infeasible or Error. It is empty when the kubelet
	// reports none: nothing is staged, or the resize is in progress.
	verdict string
	// since is when the kubelet gave a pending verdict. The kubelet keeps it
	// while the reason stays the same, a newer resize deferred too included,
	// and loses it when it restarts.
	since time.Time
	// requests: the staged resize lowers a request or raises one by at least
	// the upsize threshold, measured from what the kubelet enacted, or the
	// kubelet reports no resources for a container, which may hide either. A
	// smaller raise is no more a reason to evict the pod, or to count it
	// stale, staged than it was when it was submitted (docs/adr/0012).
	requests bool
	// raises: the staged resize raises a request the kubelet reports by at
	// least the upsize threshold.
	raises bool
	// eased: the Recommendation now asks less than the staged value for a
	// request the staged resize raised, or may have in a container the
	// kubelet reports no resources for. The kubelet may enact that where it
	// could not the staged resize.
	eased bool
}

// resizeVerdict reads the kubelet's verdict on pod and when a pending one was
// given. A pending verdict wins over an in-progress error since it refers to
// the latest spec.
func resizeVerdict(pod *corev1.Pod) (string, time.Time) {
	errored := false
	for _, c := range pod.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch {
		case c.Type == corev1.PodResizePending && c.Reason != "":
			return c.Reason, c.LastTransitionTime.Time
		case c.Type == corev1.PodResizeInProgress && c.Reason == corev1.PodReasonError:
			errored = true
		}
	}
	if errored {
		return corev1.PodReasonError, time.Time{}
	}
	return "", time.Time{}
}

// observe adds one container to s: the resources its spec carries, those the
// Recommendation asks for it, and those the kubelet reports it runs, if any.
func (s *stagedResize) observe(spec, target, running corev1.ResourceRequirements, reported bool, upsize Thresholds) {
	for _, name := range cpuAndMemory {
		staged, asked, ran := spec.Requests[name], target.Requests[name], running.Requests[name]
		raised := reported && staged.Cmp(ran) > 0
		small := raised && upsize.of(name).smallIncrease(ran, staged)
		s.requests = s.requests || !reported || (staged.Cmp(ran) != 0 && !small)
		s.raises = s.raises || (raised && !small)
		s.eased = s.eased || ((raised || !reported) && asked.Cmp(staged) < 0)
	}
}

// unenacted reports whether the spec carries a request the pod does not run
// and the kubelet is not enacting.
func (s stagedResize) unenacted() bool { return s.verdict != "" && s.requests }

// givenUp is why, at now, the pod is no longer resized in place, or "" while
// it is: the kubelet reports the staged resize of a request Infeasible or
// Error, or has Deferred a request increase for longer than deferredTimeout
// (docs/adr/0011). A Recommendation asking at least as much cannot fare
// better, so it is not submitted; one that eases a request is, since it may
// fit. A decrease, a change that never evicts and a verdict the kubelet did
// not date are left to the kubelet for as long as it takes.
func (s stagedResize) givenUp(now time.Time, deferredTimeout time.Duration) string {
	if !s.unenacted() || s.eased {
		return ""
	}
	switch s.verdict {
	case corev1.PodReasonInfeasible, corev1.PodReasonError:
		return "in-place resize verdict " + s.verdict
	case corev1.PodReasonDeferred:
		if age := now.Sub(s.since); s.raises && !s.since.IsZero() && age > deferredTimeout {
			return fmt.Sprintf("in-place resize of a request increase deferred for %s", age.Round(time.Second))
		}
	}
	return ""
}

// Default thresholds of a Policy that configures none, downsize and upsize
// alike: 5% of the current value, at least 10m CPU or 15Mi memory.
const defaultThresholdPercent int32 = 5

var (
	defaultCPUThresholdFloor    = resource.MustParse("10m")
	defaultMemoryThresholdFloor = resource.MustParse("15Mi")
)

// DefaultThresholdFloor is the least change of a request of name a Policy
// that configures no threshold acts on, whatever the percentage: the default
// of upsizeThreshold.minIncrease and downsizeThreshold.minDecrease. A reader
// that holds no Policy judges a rise by it.
func DefaultThresholdFloor(name corev1.ResourceName) resource.Quantity {
	if name == corev1.ResourceMemory {
		return defaultMemoryThresholdFloor
	}
	return defaultCPUThresholdFloor
}

// Band is the size below which a change is too small to act on:
// max(Percent% of the current value, Floor).
type Band struct {
	Percent int32
	Floor   resource.Quantity
}

// Thresholds holds one Band per resource.
type Thresholds struct {
	CPU, Memory Band
}

func (t Thresholds) of(name corev1.ResourceName) Band {
	if name == corev1.ResourceMemory {
		return t.Memory
	}
	return t.CPU
}

// Tolerance carries a Policy's thresholds for the changes too small to disturb
// a pod for. The zero value tolerates nothing: every decrease is acted on and
// every request increase may evict.
type Tolerance struct {
	// Downsize withholds a decrease of a request or a limit below its band.
	Downsize Thresholds
	// Upsize keeps a pod from being evicted, and from counting stale, for a
	// request increase below its band. A resize in place applies the increase
	// all the same (docs/adr/0012).
	Upsize Thresholds
}

// toleranceOf resolves a Policy's per-resource thresholds, each unset value
// taking its default. Setting both the percent and the minimum of one to 0
// tolerates nothing in that direction for that resource.
func toleranceOf(rs sustainv1alpha1.ResourcesConfigs) Tolerance {
	return Tolerance{
		Downsize: Thresholds{CPU: downsizeBand(rs.CPU, defaultCPUThresholdFloor), Memory: downsizeBand(rs.Memory, defaultMemoryThresholdFloor)},
		Upsize:   Thresholds{CPU: upsizeBand(rs.CPU, defaultCPUThresholdFloor), Memory: upsizeBand(rs.Memory, defaultMemoryThresholdFloor)},
	}
}

func downsizeBand(rc sustainv1alpha1.ResourceConfig, defFloor resource.Quantity) Band {
	if t := rc.DownsizeThreshold; t != nil {
		return bandOf(t.Percent, t.MinDecrease, defFloor)
	}
	return bandOf(nil, nil, defFloor)
}

func upsizeBand(rc sustainv1alpha1.ResourceConfig, defFloor resource.Quantity) Band {
	if t := rc.UpsizeThreshold; t != nil {
		return bandOf(t.Percent, t.MinIncrease, defFloor)
	}
	return bandOf(nil, nil, defFloor)
}

func bandOf(percent *int32, floor *resource.Quantity, defFloor resource.Quantity) Band {
	b := Band{Percent: defaultThresholdPercent, Floor: defFloor}
	if percent != nil {
		b.Percent = *percent
	}
	if floor != nil {
		b.Floor = *floor
	}
	return b
}

// covers reports whether a change of delta from current is smaller than the
// band.
//
// Arithmetic is in milli-units (MilliValue) so CPU (millicores) and memory
// (milli-bytes) share one code path.
func (b Band) covers(current, delta int64) bool {
	// /100 before *percent keeps the product clear of int64 overflow; it rounds
	// the band down by sub-percent amounts, which errs toward acting (the floor
	// rescues small workloads where the rounding would otherwise bite).
	return delta < max(current/100*int64(b.Percent), b.Floor.MilliValue())
}

// smallIncrease reports whether to is an increase from from that the band
// covers.
func (b Band) smallIncrease(from, to resource.Quantity) bool {
	delta := to.MilliValue() - from.MilliValue()
	return delta > 0 && b.covers(from.MilliValue(), delta)
}

// withinDecrease reports whether rec is a DECREASE from current that the band
// covers and should therefore be left alone. A nil rec, an increase, or an
// exact match return false — those are handled unchanged downstream (nil =
// leave alone; increase/equal flow through containerChange).
func withinDecrease(current, rec *resource.Quantity, band Band) bool {
	if rec == nil {
		return false
	}
	delta := current.MilliValue() - rec.MilliValue()
	return delta > 0 && band.covers(current.MilliValue(), delta)
}

// clampDecreaseToTolerance returns a copy of rec in which each dimension that is
// a sub-threshold decrease vs current is cleared to nil ("leave alone").
// Increases and above-threshold decreases pass through unchanged; limit
// removals are always significant and never cleared. containerChange and
// Inject treat the cleared (nil) dimensions as no-ops, so this is the single
// enforcement point for the asymmetric downsize threshold.
func clampDecreaseToTolerance(current corev1.ResourceRequirements, rec ContainerRecommendation, downsize Thresholds) ContainerRecommendation {
	out := rec
	if withinDecrease(current.Requests.Cpu(), out.CPURequest, downsize.CPU) {
		out.CPURequest = nil
	}
	if !out.RemoveCPULimit && withinDecrease(current.Limits.Cpu(), out.CPULimit, downsize.CPU) {
		out.CPULimit = nil
	}
	if withinDecrease(current.Requests.Memory(), out.MemoryRequest, downsize.Memory) {
		out.MemoryRequest = nil
	}
	if !out.RemoveMemoryLimit && withinDecrease(current.Limits.Memory(), out.MemoryLimit, downsize.Memory) {
		out.MemoryLimit = nil
	}
	return out
}

// clampRecsToTolerance applies clampDecreaseToTolerance to every recommendation
// whose container is present in current, keyed by container name. Recs whose
// container is not found pass through unchanged (tolerance can't be evaluated
// without a current value). The input map is never mutated.
func clampRecsToTolerance(current []corev1.Container, recs map[string]ContainerRecommendation, downsize Thresholds) map[string]ContainerRecommendation {
	if len(recs) == 0 {
		return recs
	}
	byName := make(map[string]corev1.Container, len(current))
	for _, c := range current {
		byName[c.Name] = c
	}
	out := make(map[string]ContainerRecommendation, len(recs))
	for name, rec := range recs {
		if c, ok := byName[name]; ok {
			out[name] = clampDecreaseToTolerance(c.Resources, rec, downsize)
		} else {
			out[name] = rec
		}
	}
	return out
}

// suppressedDecreases names the resources with a decrease, of a request or a
// limit of any container, present in orig and cleared in clamped (same keys).
func suppressedDecreases(orig, clamped map[string]ContainerRecommendation) []corev1.ResourceName {
	var cpu, memory bool
	for name, o := range orig {
		c := clamped[name]
		cpu = cpu || (o.CPURequest != nil && c.CPURequest == nil) || (o.CPULimit != nil && c.CPULimit == nil)
		memory = memory || (o.MemoryRequest != nil && c.MemoryRequest == nil) || (o.MemoryLimit != nil && c.MemoryLimit == nil)
	}
	var out []corev1.ResourceName
	if cpu {
		out = append(out, corev1.ResourceCPU)
	}
	if memory {
		out = append(out, corev1.ResourceMemory)
	}
	return out
}
