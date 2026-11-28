package workload

import (
	"fmt"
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
	// limitChange: the requests already match and only limits differ. It
	// never evicts a pod (docs/adr/0009).
	limitChange
	// requestChange: a request differs. A limit the guard raises along with
	// a rising request is part of it, not a change to limits alone.
	requestChange
)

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
func containerChange(current corev1.ResourceRequirements, rec ContainerRecommendation) podChange {
	out, _, changed := applyTo(current, rec)
	switch {
	case !changed:
		return noChange
	case !requestsEqual(current, out):
		return requestChange
	}
	return limitChange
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
}

// planFor plans applying recs to pod under tol. Only regular and sidecar
// containers count: a classic init container has already exited.
func planFor(pod *corev1.Pod, recs map[string]ContainerRecommendation, tol Tolerance) podPlan {
	pl := podPlan{recs: clampRecsToTolerance(podContainers(pod), recs, tol)}
	pl.staged.verdict, pl.staged.since = resizeVerdict(pod)
	enacted := enactedResources(pod)
	for _, c := range resizable(pod) {
		target := c.Resources
		if rec, ok := pl.recs[c.Name]; ok {
			target, _, _ = applyTo(c.Resources, rec)
			pl.change = max(pl.change, containerChange(c.Resources, rec))
		}
		if pl.staged.verdict != "" {
			running, reported := enacted[c.Name]
			pl.staged.observe(c.Resources, target, running, reported)
		}
	}
	return pl
}

// stale reports whether the pod counts stale: a request it runs differs from
// the Recommendation by more than the Policy tolerates. Its spec differs, or
// its spec carries a request the kubelet has not enacted and reports a
// verdict on (docs/adr/0011). A change to limits alone is resized in place or
// waits for the pod's replacement, and like a suppressed decrease it is not
// drift.
func (pl podPlan) stale() bool { return pl.change == requestChange || pl.staged.unenacted() }

// settledByResize reports whether a resize submitted on the plan leaves the
// pod counted as fixed for the pass. One submitted onto a request the kubelet
// had not enacted does not: the pod still runs something else, and the count
// after the pass reads it again.
func (pl podPlan) settledByResize() bool { return !pl.staged.unenacted() }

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
	// requests: the staged resize changes a request, or the kubelet reports
	// no resources for a container, which may hide one.
	requests bool
	// raises: the staged resize raises a request the kubelet reports.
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
func (s *stagedResize) observe(spec, target, running corev1.ResourceRequirements, reported bool) {
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		staged, asked, ran := spec.Requests[name], target.Requests[name], running.Requests[name]
		raised := reported && staged.Cmp(ran) > 0
		s.requests = s.requests || !reported || staged.Cmp(ran) != 0
		s.raises = s.raises || raised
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
// fit. A decrease, a change to limits alone and a verdict the kubelet did not
// date are left to the kubelet for as long as it takes.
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

// Default downsize threshold of a Policy that configures none: 5% of the
// current value, at least 10m CPU or 15Mi memory.
const defaultDownsizePercent int32 = 5

var (
	defaultCPUDownsizeFloor    = resource.MustParse("10m")
	defaultMemoryDownsizeFloor = resource.MustParse("15Mi")
)

// Tolerance carries the per-resource asymmetric downsize bands. The zero value
// disables suppression (band 0 => every decrease is acted on).
type Tolerance struct {
	CPUPercent int32
	CPUFloor   resource.Quantity
	MemPercent int32
	MemFloor   resource.Quantity
}

// toleranceOf resolves a Policy's per-resource downsize thresholds, each unset
// value taking its default. Setting both percent and minDecrease to 0 acts on
// every decrease of that resource.
func toleranceOf(rs sustainv1alpha1.ResourcesConfigs) Tolerance {
	cp, cf := downsizeThreshold(rs.CPU.DownsizeThreshold, defaultCPUDownsizeFloor)
	mp, mf := downsizeThreshold(rs.Memory.DownsizeThreshold, defaultMemoryDownsizeFloor)
	return Tolerance{CPUPercent: cp, CPUFloor: cf, MemPercent: mp, MemFloor: mf}
}

func downsizeThreshold(t *sustainv1alpha1.DownsizeThreshold, defFloor resource.Quantity) (int32, resource.Quantity) {
	pct, floor := defaultDownsizePercent, defFloor
	if t != nil {
		if t.Percent != nil {
			pct = *t.Percent
		}
		if t.MinDecrease != nil {
			floor = *t.MinDecrease
		}
	}
	return pct, floor
}

// withinDecrease reports whether rec is a DECREASE from current that is smaller
// than the band max(percent% of current, floor) and should therefore be left
// alone. A nil rec, an increase, or an exact match return false — those are
// handled unchanged downstream (nil = leave alone; increase/equal flow through
// containerChange).
//
// Arithmetic is in milli-units (MilliValue) so CPU (millicores) and memory
// (milli-bytes) share one code path. percent is divided into current first to
// keep the multiplication well clear of int64 overflow for realistic sizes.
func withinDecrease(current, rec *resource.Quantity, percent int32, floor resource.Quantity) bool {
	if rec == nil {
		return false
	}
	delta := current.MilliValue() - rec.MilliValue()
	if delta <= 0 {
		return false // increase or exact match
	}
	// /100 before *percent keeps the product clear of int64 overflow; it rounds
	// the band down by sub-percent amounts, which errs toward acting (the floor
	// rescues small workloads where the rounding would otherwise bite).
	band := current.MilliValue() / 100 * int64(percent)
	if fm := floor.MilliValue(); fm > band {
		band = fm
	}
	return delta < band
}

// clampDecreaseToTolerance returns a copy of rec in which each dimension that is
// a sub-threshold decrease vs current is cleared to nil ("leave alone").
// Increases and above-threshold decreases pass through unchanged; limit
// removals are always significant and never cleared. containerChange and
// Inject treat the cleared (nil) dimensions as no-ops, so this is the single
// enforcement point for the asymmetric downsize threshold.
func clampDecreaseToTolerance(current corev1.ResourceRequirements, rec ContainerRecommendation, tol Tolerance) ContainerRecommendation {
	out := rec
	if withinDecrease(current.Requests.Cpu(), out.CPURequest, tol.CPUPercent, tol.CPUFloor) {
		out.CPURequest = nil
	}
	if !out.RemoveCPULimit && withinDecrease(current.Limits.Cpu(), out.CPULimit, tol.CPUPercent, tol.CPUFloor) {
		out.CPULimit = nil
	}
	if withinDecrease(current.Requests.Memory(), out.MemoryRequest, tol.MemPercent, tol.MemFloor) {
		out.MemoryRequest = nil
	}
	if !out.RemoveMemoryLimit && withinDecrease(current.Limits.Memory(), out.MemoryLimit, tol.MemPercent, tol.MemFloor) {
		out.MemoryLimit = nil
	}
	return out
}

// clampRecsToTolerance applies clampDecreaseToTolerance to every recommendation
// whose container is present in current, keyed by container name. Recs whose
// container is not found pass through unchanged (tolerance can't be evaluated
// without a current value). The input map is never mutated.
func clampRecsToTolerance(current []corev1.Container, recs map[string]ContainerRecommendation, tol Tolerance) map[string]ContainerRecommendation {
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
			out[name] = clampDecreaseToTolerance(c.Resources, rec, tol)
		} else {
			out[name] = rec
		}
	}
	return out
}

// observeSuppressed reports every dimension cleared between orig and clamped
// (same keys) through observe — observe("cpu") and/or observe("memory") once
// each for any dimension present in orig but cleared in clamped. observe may be
// nil.
func observeSuppressed(orig, clamped map[string]ContainerRecommendation, observe func(resource string)) {
	if observe == nil {
		return
	}
	for name, o := range orig {
		c := clamped[name]
		if (o.CPURequest != nil && c.CPURequest == nil) || (o.CPULimit != nil && c.CPULimit == nil) {
			observe("cpu")
		}
		if (o.MemoryRequest != nil && c.MemoryRequest == nil) || (o.MemoryLimit != nil && c.MemoryLimit == nil) {
			observe("memory")
		}
	}
}
