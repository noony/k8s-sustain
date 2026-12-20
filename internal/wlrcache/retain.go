package wlrcache

import (
	"maps"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/workload"
)

const (
	stageRetained = "retained"
	factSince     = "since"
)

// RetainedSince reads the retained stage of a resource's stored trace: since
// when the resource has kept its request and limit for lack of data. False
// for a resource the last Computed record computed.
func RetainedSince(t *sustainv1alpha1.ResourceTrace) (time.Time, bool) {
	if t == nil {
		return time.Time{}, false
	}
	i := slices.IndexFunc(t.Request, func(s sustainv1alpha1.TraceStage) bool { return s.Stage == stageRetained })
	if i < 0 {
		return time.Time{}, false
	}
	since, _ := time.Parse(time.RFC3339, t.Request[i].Facts[factSince])
	return since, true
}

// retains reports whether a Computed record into known at now may keep what
// known holds for a resource without data: only a Recommendation the Policy
// the object names computed (ADR 0003) and that is still servable (ADR 0008),
// the two rules it is served under.
func retains(known *sustainv1alpha1.WorkloadRecommendation, now time.Time) bool {
	return known.Status.ComputedBy == known.Spec.Policy && now.Before(known.Status.ServableUntil.Time)
}

// computation is what one Compute found for an identity, or for one of its
// variants.
type computation struct {
	recs        map[string]workload.ContainerRecommendation
	traces      map[string]sustainv1alpha1.ContainerTrace
	withoutData map[string][]corev1.ResourceName
}

// merged is the containers and trace a Computed record of c stores at now
// over held and heldTrace, what the object holds and may retain (nil when it
// retains nothing): what c computed, and for each resource c had no data for
// the request, limit and trace held, closed by the retained stage
// (docs/adr/0017). The stage is dated by the first record that retained the
// resource; a later one leaves it alone. A container c names nowhere is
// dropped. held and heldTrace must be the caller's own copies.
func merged(
	held map[string]sustainv1alpha1.ContainerRecommendation,
	heldTrace map[string]sustainv1alpha1.ContainerTrace,
	c computation,
	now time.Time,
) (map[string]sustainv1alpha1.ContainerRecommendation, map[string]sustainv1alpha1.ContainerTrace) {
	containers := containersOf(c.recs)
	trace := maps.Clone(c.traces)
	for name, resources := range c.withoutData {
		from, ok := held[name]
		if !ok {
			continue
		}
		fromTrace := heldTrace[name]
		rec, tr := containers[name], trace[name]
		kept := false
		for _, res := range resources {
			heldRequest, heldLimit, heldRemove, heldStages := resourceOf(res, &from, &fromTrace)
			if *heldRequest == nil {
				continue
			}
			request, limit, remove, stages := resourceOf(res, &rec, &tr)
			*request, *limit, *remove = *heldRequest, *heldLimit, *heldRemove
			*stages = *heldStages
			if *stages == nil {
				*stages = &sustainv1alpha1.ResourceTrace{}
			}
			if _, already := RetainedSince(*stages); !already {
				value := (*request).DeepCopy()
				(*stages).Request = append((*stages).Request, sustainv1alpha1.TraceStage{
					Stage: stageRetained,
					Value: &value,
					Facts: map[string]string{factSince: now.UTC().Format(time.RFC3339)},
				})
			}
			kept = true
		}
		if !kept {
			continue
		}
		if trace == nil {
			trace = make(map[string]sustainv1alpha1.ContainerTrace, len(c.withoutData))
		}
		containers[name], trace[name] = rec, tr
	}
	return containers, trace
}

// resourceOf points at res's request, limit and limit removal in c and at its
// trace in t.
func resourceOf(
	res corev1.ResourceName,
	c *sustainv1alpha1.ContainerRecommendation,
	t *sustainv1alpha1.ContainerTrace,
) (request, limit **resource.Quantity, removeLimit *bool, trace **sustainv1alpha1.ResourceTrace) {
	if res == corev1.ResourceCPU {
		return &c.CPURequest, &c.CPULimit, &c.RemoveCPULimit, &t.CPU
	}
	return &c.MemoryRequest, &c.MemoryLimit, &c.RemoveMemoryLimit, &t.Memory
}

// retainedAlike reports whether a and b retain the same resources, variants
// included. statusEquivalent cannot tell: a resource retained at the value it
// was computed at changes nothing but its trace.
func retainedAlike(a, b sustainv1alpha1.WorkloadRecommendationStatus) bool {
	return slices.Equal(retainedIn(a), retainedIn(b))
}

func retainedIn(status sustainv1alpha1.WorkloadRecommendationStatus) []string {
	var out []string
	add := func(size string, traces map[string]sustainv1alpha1.ContainerTrace) {
		for name, tr := range traces {
			if _, ok := RetainedSince(tr.CPU); ok {
				out = append(out, size+"/"+name+"/cpu")
			}
			if _, ok := RetainedSince(tr.Memory); ok {
				out = append(out, size+"/"+name+"/memory")
			}
		}
	}
	add("", status.Trace)
	for size, v := range status.Variants {
		add(size, v.Trace)
	}
	slices.Sort(out)
	return out
}
