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
	// factBounded names what held a stage's value under what it was going
	// for: here what stopped the stage rounding up, recorded when it rounded
	// down or left the request as it was.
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
// holds beside the containers it runs with, the request is rounded down, and
// left as the chain bounded it when no integer CPU fits: below its floor, what
// the signals read (docs/adr/0014), one CPU, the Policy's minAllowed or the
// namespace's min. The node is the one on picked knowing what the stage would
// round up to, so it is never held to a node with less room for it than
// another that holds the pod as well. Containers are rounded in order, each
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
		most, by := s.cpuCeiling()
		if room, ok := fit.room(cpuResource, pod, i); ok && room < most {
			most, by = room, boundedByCapacity
		}
		least := max(int64(milliCPU), s.floor.MilliValue())
		for _, q := range []*resource.Quantity{s.sc.config.Requests.MinAllowed, s.sc.bound.Min} {
			// A min the request is already below lost to a stronger bound.
			if q != nil && q.Cmp(s.request) <= 0 {
				least = max(least, q.MilliValue())
			}
		}
		s.roundToIntegerCPU(least, most, by)
	}
}

// cpuCeiling is the most millicores the container's own bounds let its CPU
// request be rounded up to, on whatever node: the lower of the Policy's
// maxAllowed and the namespace's max, named by.
func (s *sizing) cpuCeiling() (most int64, by string) {
	most = math.MaxInt64
	if q := s.sc.config.Requests.MaxAllowed; q != nil {
		most, by = cpuResource.units(cpuResource.atMost(*q)), boundedByMaxAllowed
	}
	if q := s.sc.bound.Max; q != nil {
		if units := cpuResource.units(cpuResource.atMost(*q)); units < most {
			most, by = units, boundedByLimitRange
		}
	}
	return most, by
}

// roundedUp is the CPU request, in millicores, c asks a node for once
// keepIntegerCPU ran on one with room for it: the next integer CPU for a
// container the stage rounds whose own bounds admit it, the request as it is
// for any other.
func (req Request) roundedUp(_ resourceKind, c containerSizing, s *sizing) int64 {
	request := s.request.MilliValue()
	if !req.integerCPU || !declaresIntegerCPU(c.container) {
		return request
	}
	up := (request + milliCPU - 1) / milliCPU * milliCPU
	if most, _ := s.cpuCeiling(); up > most {
		return request
	}
	return up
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
