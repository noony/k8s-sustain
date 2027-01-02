package workload

import (
	"maps"

	corev1 "k8s.io/api/core/v1"

	"github.com/noony/k8s-sustain/internal/maintenance"
)

// allowedOn narrows recs to what level lets an in-place resize change on pod,
// and reports whether that leaves a change out. It judges each resource of
// each container on its own: a container that restarts for its memory still
// gets its CPU (docs/adr/0024).
//
// A decrease is one from what the spec carries and from what the container
// runs alike: bringing a resize the kubelet could not enact back to what it can
// still raises what the pod gets.
//
// What it leaves out is held, not tolerated: the pod's plan, and so whether it
// is stale, is read from the whole Recommendation.
func allowedOn(pod *corev1.Pod, recs map[string]ContainerRecommendation, level maintenance.Level) (map[string]ContainerRecommendation, bool) {
	if level == maintenance.Everything {
		return recs, false
	}
	out := maps.Clone(recs)
	held := false
	enacted := map[string]corev1.ResourceRequirements{}
	if verdict, _ := resizeVerdict(pod); verdict != "" {
		enacted = enactedResources(pod)
	}
	for _, c := range resizable(pod) {
		rec, ok := recs[c.Name]
		if !ok {
			continue
		}
		target, _, changed := applyTo(c.Resources, rec)
		if !changed {
			continue
		}
		for _, name := range cpuAndMemory {
			to := target.Requests[name]
			request := to.Cmp(c.Resources.Requests[name])
			limit := limitMove(c.Resources.Limits, target.Limits, name)
			if request == 0 && limit == unchanged {
				continue
			}
			runs, staged := enacted[c.Name]
			lowers, tightens := request < 0, limit == tightened
			if staged {
				lowers = lowers && to.Cmp(runs.Requests[name]) < 0
				tightens = tightens && limitMove(runs.Limits, target.Limits, name) == tightened
			}
			all := level == maintenance.Nothing || restartsFor(c, name)
			if all || (level == maintenance.IncreaseInPlace && lowers) {
				rec = rec.withoutRequest(name)
				held = held || request != 0
			}
			if all || (level == maintenance.IncreaseInPlace && tightens) {
				rec = rec.withoutLimit(name)
				held = held || limit != unchanged
			}
		}
		out[c.Name] = rec
	}
	return out, held
}

// move is which way a limit changes for the container under it.
type move int

const (
	unchanged move = iota
	raised
	// tightened: lowered, set where there was none, or removed. A removed limit
	// constrains nothing, but taking it off is no increase either: only what
	// rises is applied while increases alone are.
	tightened
)

func limitMove(from, to corev1.ResourceList, name corev1.ResourceName) move {
	before, after := from[name], to[name]
	switch cmp := after.Cmp(before); {
	case cmp == 0:
		return unchanged
	case cmp > 0 && !before.IsZero():
		return raised
	}
	return tightened
}

// restartsFor reports whether the kubelet restarts c to change its name.
func restartsFor(c corev1.Container, name corev1.ResourceName) bool {
	for _, p := range c.ResizePolicy {
		if p.ResourceName == name {
			return p.RestartPolicy == corev1.RestartContainer
		}
	}
	return false
}

func (r ContainerRecommendation) withoutRequest(name corev1.ResourceName) ContainerRecommendation {
	if name == corev1.ResourceMemory {
		r.MemoryRequest = nil
	} else {
		r.CPURequest = nil
	}
	return r
}

func (r ContainerRecommendation) withoutLimit(name corev1.ResourceName) ContainerRecommendation {
	if name == corev1.ResourceMemory {
		r.MemoryLimit, r.RemoveMemoryLimit = nil, false
	} else {
		r.CPULimit, r.RemoveCPULimit = nil, false
	}
	return r
}
