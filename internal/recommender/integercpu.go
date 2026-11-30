package recommender

import (
	"math"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	stageIntegerCPU = "integerCPU"

	// factFrom is the request before the stage rounded it.
	factFrom = "from"
	// factBounded names what stopped the stage rounding up, recorded when it
	// rounded down or left the request as it was.
	factBounded = "bounded"

	boundedByMaxAllowed = "maxAllowed"
	boundedByCapacity   = "capacity"
	boundedByLimitRange = "limitRange"
)

const milliCPU = 1000

// declaresIntegerCPU reports whether c declares a whole number of CPUs, at
// least one, as both its CPU request and its CPU limit: the only shape of
// container the kubelet's static CPU manager gives exclusive cores, in a
// Guaranteed pod. No API exposes a node's CPU manager policy, so the shape is
// all there is to read.
func declaresIntegerCPU(c corev1.Container) bool {
	request, limit := cpuResource.of(c.Resources.Requests), cpuResource.of(c.Resources.Limits)
	if request == nil || limit == nil || request.Cmp(*limit) != 0 {
		return false
	}
	return request.Cmp(*resource.NewQuantity(request.Value(), resource.DecimalSI)) == 0
}

// keepIntegerCPU is the pod-level stage that closes the CPU request side, for
// a Request whose Policy asks for it: the request of each container declaring
// integer CPU is rounded up to the next integer CPU. Where that would pass the
// Policy's maxAllowed, the namespace's max or what the node fit settled on
// holds beside the containers it runs with, the request is rounded down, and left
// as the chain bounded it when no integer CPU fits: below one CPU, the Policy's
// minAllowed or the namespace's min. Containers are rounded in order, each
// judged against the others as they stand, so one rounded up leaves the next
// less room.
func keepIntegerCPU(req Request, fit *podFit, pod []containerSizing) {
	if !req.integerCPU {
		return
	}
	for i := range pod {
		s := pod[i].resources[cpuResource]
		if s == nil || !declaresIntegerCPU(pod[i].container) {
			continue
		}
		most, by := int64(math.MaxInt64), ""
		lower := func(units int64, name string) {
			if units < most {
				most, by = units, name
			}
		}
		if q := s.sc.config.Requests.MaxAllowed; q != nil {
			lower(cpuResource.units(cpuResource.atMost(*q)), boundedByMaxAllowed)
		}
		if room, ok := fit.room(cpuResource, pod, i); ok {
			lower(room, boundedByCapacity)
		}
		if q := s.sc.bound.Max; q != nil {
			lower(cpuResource.units(cpuResource.atMost(*q)), boundedByLimitRange)
		}
		least := int64(milliCPU)
		for _, q := range []*resource.Quantity{s.sc.config.Requests.MinAllowed, s.sc.bound.Min} {
			// A min the request is already below lost to a stronger bound.
			if q != nil && q.Cmp(s.request) <= 0 {
				least = max(least, q.MilliValue())
			}
		}
		s.roundToIntegerCPU(least, most, by)
	}
}

// roundToIntegerCPU rounds the request up to an integer CPU, or down when that
// passes most, the bound named by, and leaves it when rounding down goes
// below least. It leaves a stage unless the request was an integer already.
func (s *sizing) roundToIntegerCPU(least, most int64, by string) {
	request := s.request.MilliValue()
	down := request - request%milliCPU
	if down == request {
		return
	}
	rounded, facts := down+milliCPU, map[string]string{factFrom: s.request.String()}
	if rounded > most {
		rounded, facts[factBounded] = down, by
		if down < least {
			rounded = request
		}
	}
	q := cpuResource.fromUnits(rounded)
	st := quantityStage(stageIntegerCPU, q)
	st.Facts = facts
	s.stages = append(s.stages, st)
	if rounded != request {
		s.request, s.winner = q, -1
	}
}
