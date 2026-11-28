package recommender

import (
	"context"
	"math/big"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/log"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/capacity"
	"github.com/noony/k8s-sustain/internal/inventory"
	"github.com/noony/k8s-sustain/internal/limitrange"
)

const (
	stageNodeFit = "nodeFit"

	factCapacity = "capacity"
	// factPodRequest is what the stage judged against the capacity: the
	// requests of the containers that run together, before it lowered any.
	factPodRequest = "podRequest"
	// factFloor is recorded only when the floor held the container above its
	// share of the capacity.
	factFloor = "floor"
)

// daemonSetKind is never fitted to the largest node: a DaemonSet's pods must
// fit every node the DaemonSet targets (docs/adr/0014). Its all-nodes
// Recommendation stays unfitted, and each of its variants is fitted to the
// nodes of its own size (docs/adr/0016).
const daemonSetKind = "DaemonSet"

// Capacity reads what a pod can request on the cluster's nodes now: the most
// on any node, and the nodes by size. capacity.Reader reads both from the
// cluster.
type Capacity interface {
	Largest(ctx context.Context) (capacity.Largest, error)
	Sizes(ctx context.Context) (capacity.Sizes, error)
}

// podFit is what the node fit judges a Request's containers against, as one
// pod.
type podFit struct {
	// capacity is what the pod is fitted to: the largest node, or for a
	// DaemonSet's variant the nodes of its size.
	capacity capacity.Room
	// alone names the Request's classic init containers. Each runs before the
	// pod's long-running containers, so it is fitted on its own.
	alone map[string]struct{}
	// unsized are the pod's long-running containers the Request does not
	// size: sidecars the Policy excludes. They count with the requests they
	// declare, or the namespace defaults for them.
	unsized []corev1.Container
}

// readCapacity starts reading the capacity ids are fitted to under spec, and
// returns what waits for it: nil when the node fit is disabled, no identity is
// fitted, or the read failed, which is logged once and leaves every identity
// unfitted, as a failed autoscaler read leaves one uncoordinated.
func readCapacity(ctx context.Context, nodes Capacity, spec sustainv1alpha1.RightSizingSpec, ids []*inventory.Identity) (wait func() capacity.Largest) {
	fitted := false
	for _, id := range ids {
		fitted = fitted || fits(spec, id)
	}
	if !fitted {
		return func() capacity.Largest { return nil }
	}
	done := make(chan capacity.Largest, 1)
	go func() {
		largest, err := nodes.Largest(ctx)
		if err != nil {
			log.FromContext(ctx).Error(err, "reading the nodes' capacity failed; requests are not fitted to the largest node")
			largest = nil
		}
		done <- largest
	}()
	return func() capacity.Largest { return <-done }
}

func fits(spec sustainv1alpha1.RightSizingSpec, id *inventory.Identity) bool {
	return spec.NodeFit != sustainv1alpha1.NodeFitDisabled && id.Key.OwnerKind != daemonSetKind
}

// podFitOf is how id's pod is fitted to largest under spec, nil when it is
// not. An identity the inventory has not seen is one pod of long-running
// containers.
func podFitOf(spec sustainv1alpha1.RightSizingSpec, id *inventory.Identity, largest capacity.Largest, bounds limitrange.Bounds) *podFit {
	if !fits(spec, id) {
		return nil
	}
	return fitTo(spec, id, largest, bounds)
}

// fitTo is how id's pod is fitted to room under spec, nil when no capacity is
// known.
func fitTo(spec sustainv1alpha1.RightSizingSpec, id *inventory.Identity, room capacity.Room, bounds limitrange.Bounds) *podFit {
	if len(room) == 0 {
		return nil
	}
	fit := &podFit{capacity: room, alone: map[string]struct{}{}}
	for _, c := range id.InitContainers {
		switch {
		case !sidecar(c):
			fit.alone[c.Name] = struct{}{}
		case spec.ExcludeInitContainers:
			fit.unsized = append(fit.unsized, bounds.Defaulted(c))
		}
	}
	return fit
}

func sidecar(c corev1.Container) bool {
	return c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways
}

// fitNodes is the pod-level stage of the request side of res: where
// the requests of the containers that run together exceed what the largest
// node can hold, those the Request sizes are lowered by one common factor
// until they fit. No request goes below its floor, so a container its floor
// holds leaves the others to give up more, and when the floors alone exceed
// the capacity every request stays at its floor.
func fitNodes(res resourceKind, fit *podFit, pod []containerSizing) {
	if fit == nil {
		return
	}
	largest, ok := fit.capacity.Of(corev1.ResourceName(res))
	if !ok {
		return
	}
	var together []*sizing
	var declared int64
	for i := range pod {
		s := pod[i].resources[res]
		_, alone := fit.alone[pod[i].container.Name]
		switch {
		case alone && s != nil:
			fitTogether(res, largest, 0, []*sizing{s})
		case alone:
		case s != nil:
			together = append(together, s)
		default:
			declared += res.declared(pod[i].container)
		}
	}
	for _, c := range fit.unsized {
		declared += res.declared(c)
	}
	fitTogether(res, largest, declared, together)
}

// room is the most the request of res of pod[i] can be for the containers it
// runs with to fit the largest node, as fitNodes counts them: negative when
// the others alone exceed it. False when the pod is not fitted.
func (fit *podFit) room(res resourceKind, pod []containerSizing, i int) (int64, bool) {
	if fit == nil {
		return 0, false
	}
	largest, ok := fit.capacity.Of(corev1.ResourceName(res))
	if !ok {
		return 0, false
	}
	room := res.units(largest)
	if _, alone := fit.alone[pod[i].container.Name]; alone {
		return room, true
	}
	for j := range pod {
		if _, alone := fit.alone[pod[j].container.Name]; alone || j == i {
			continue
		}
		if s := pod[j].resources[res]; s != nil {
			room -= res.units(s.request)
		} else {
			room -= res.declared(pod[j].container)
		}
	}
	for _, c := range fit.unsized {
		room -= res.declared(c)
	}
	return room, true
}

// fitTogether fits sized, which run together beside containers declaring
// declared units of res between them, to largest.
func fitTogether(res resourceKind, largest resource.Quantity, declared int64, sized []*sizing) {
	podRequest := declared
	for _, s := range sized {
		podRequest += res.units(s.request)
	}
	budget := res.units(largest)
	if podRequest <= budget {
		return
	}
	before := res.fromUnits(podRequest)

	held := make([]bool, len(sized))
	var free, shared int64
	for more := true; more; {
		more = false
		free, shared = budget-declared, 0
		for i, s := range sized {
			if held[i] {
				free -= res.units(s.floor)
			} else {
				shared += res.units(s.request)
			}
		}
		for i, s := range sized {
			if !held[i] && res.share(s.request, free, shared) < res.units(s.floor) {
				held[i], more = true, true
			}
		}
	}

	for i, s := range sized {
		fitted := s.floor
		if !held[i] {
			fitted = res.fromUnits(res.share(s.request, free, shared))
		}
		if fitted.Cmp(s.request) >= 0 {
			continue
		}
		st := quantityStage(stageNodeFit, fitted)
		st.Facts = map[string]string{factCapacity: largest.String(), factPodRequest: before.String()}
		if held[i] {
			st.Facts[factFloor] = s.floor.String()
		}
		s.request, s.winner = fitted, -1
		s.stages = append(s.stages, st)
	}
}

// units is q in the unit the node fit counts res in: millicores or bytes.
func (r resourceKind) units(q resource.Quantity) int64 {
	if r == cpuResource {
		return q.MilliValue()
	}
	return q.Value()
}

func (r resourceKind) fromUnits(n int64) resource.Quantity {
	if r == cpuResource {
		return *resource.NewMilliQuantity(n, resource.DecimalSI)
	}
	return *resource.NewQuantity(n, resource.BinarySI)
}

// share is request's part of free, the units shared units of requests are
// lowered to between them: request × free / shared, rounded down to what a
// request is written in, a whole millicore or MiB, so the fitted requests
// never add up past the capacity. Integer arithmetic: a float factor would
// round a share that is exactly a whole unit down to the one below.
func (r resourceKind) share(request resource.Quantity, free, shared int64) int64 {
	if free <= 0 {
		return 0
	}
	n := new(big.Int).Mul(big.NewInt(r.units(request)), big.NewInt(free))
	units := n.Div(n, big.NewInt(shared)).Int64()
	if r == memoryResource {
		units -= units % mebibyte
	}
	return units
}

// declared is the request of res c declares, in units, zero when it declares
// none.
func (r resourceKind) declared(c corev1.Container) int64 {
	q := r.of(c.Resources.Requests)
	if q == nil {
		return 0
	}
	return r.units(*q)
}
