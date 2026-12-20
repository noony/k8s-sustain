package recommender

import (
	"cmp"
	"context"
	"math"
	"math/big"
	"slices"
	"strconv"
	"time"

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
	// factCandidates is how many nodes the pod can land on, the one it was
	// fitted to among them: those of the member the capacity comes from, for
	// an identity with several. A DaemonSet's variant, fitted to the nodes of
	// its size, records none.
	factCandidates = "candidates"
	// factPlacement is where what the pod asks of a node was read
	// (docs/adr/0019): the member's pods, or its pod template when it has
	// none. Recorded beside factCandidates, for the same member.
	factPlacement     = "placement"
	placementPods     = "pods"
	placementTemplate = "template"
)

// daemonSetKind is never fitted to a node its pod can land on: a DaemonSet's
// pods must fit every node the DaemonSet targets (docs/adr/0014). Its
// all-nodes Recommendation stays unfitted, and each of its variants is fitted
// to the nodes of its own size (docs/adr/0016).
const daemonSetKind = "DaemonSet"

// Capacity reads what a pod can request on the cluster's nodes now: what the
// nodes a pod can land on offer, and the nodes by size. capacity.Reader reads
// both from the cluster.
type Capacity interface {
	// Candidates is the nodes a pod of every one of pods can land on at at.
	Candidates(ctx context.Context, at time.Time, pods []capacity.Placement) (capacity.Candidates, error)
	Sizes(ctx context.Context) (capacity.Sizes, error)
}

// landing is the nodes the pods of an identity asking one thing of a node can
// land on.
type landing struct {
	capacity.Candidates
	// placement is where the ask was read, placementPods or
	// placementTemplate; empty for an identity without a member, which asks
	// nothing.
	placement string
}

// podFit is what the node fit judges a Request's containers against, as one
// pod.
type podFit struct {
	// members holds, for each distinct placement of each member of the
	// identity, the nodes a pod asking it can land on; one entry of every
	// node for an identity without a member. The pod is fitted to the node of
	// each that holds its floors on which it keeps the most (on). None for a
	// DaemonSet's variant.
	members []landing
	// capacity is what the pod is fitted to: for a DaemonSet's variant the
	// nodes of its size, otherwise what on settled: unset before, and empty
	// when no node holds the pod's floors.
	capacity capacity.Room
	// from is, per resource of capacity, the entry of members it comes from.
	// Unset for a DaemonSet's variant.
	from map[corev1.ResourceName]landing
	// alone names the Request's classic init containers. Each runs before the
	// pod's long-running containers, so it is fitted on its own.
	alone map[string]struct{}
	// unsized are the pod's long-running containers the Request does not
	// size: sidecars the Policy excludes. They count with the requests they
	// run with (declared), the namespace defaults included.
	unsized []corev1.Container
}

// readCandidates starts reading, for each of ids spec fits, the nodes its
// pods can land on at at, once per distinct placement of each of its members,
// and returns what waits for them and answers them in ids' order: nil for an
// identity that is not fitted. Placements asking the same of a node share one
// answer. A failed read is logged once and leaves every identity unfitted, as
// a failed autoscaler read leaves one uncoordinated.
func readCandidates(ctx context.Context, nodes Capacity, at time.Time, spec sustainv1alpha1.RightSizingSpec, ids []*inventory.Identity) (wait func() [][]landing) {
	out := make([][]landing, len(ids))
	if !slices.ContainsFunc(ids, func(id *inventory.Identity) bool { return fits(spec, id) }) {
		return func() [][]landing { return out }
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		asked := map[string]capacity.Candidates{}
		for i, id := range ids {
			if !fits(spec, id) {
				continue
			}
			for _, a := range asksOf(id) {
				key := ""
				if len(a.pods) > 0 {
					key = a.pods[0].Key()
				}
				candidates, ok := asked[key]
				if !ok {
					var err error
					if candidates, err = nodes.Candidates(ctx, at, a.pods); err != nil {
						log.FromContext(ctx).Error(err, "reading the nodes' capacity failed; requests are not fitted to a node")
						clear(out)
						return
					}
					asked[key] = candidates
				}
				out[i] = append(out[i], landing{Candidates: candidates, placement: a.placement})
			}
		}
	}()
	return func() [][]landing {
		<-done
		return out
	}
}

// ask is one question to the nodes: which of them a pod asking pods, one
// placement or none, can land on.
type ask struct {
	pods      []capacity.Placement
	placement string
}

// asksOf is what to ask the nodes for id: once per distinct placement of each
// member its containers come from (docs/adr/0019). An identity without a
// member, Departed or one the inventory has not seen, asks once and nothing
// of a node, so every node counts.
func asksOf(id *inventory.Identity) []ask {
	members := id.Contributors()
	if len(members) == 0 {
		return []ask{{}}
	}
	var out []ask
	for _, m := range members {
		placement := placementTemplate
		if m.PlacedByPods {
			placement = placementPods
		}
		for _, p := range m.Placements {
			out = append(out, ask{pods: []capacity.Placement{p}, placement: placement})
		}
	}
	return out
}

func fits(spec sustainv1alpha1.RightSizingSpec, id *inventory.Identity) bool {
	return spec.NodeFit != sustainv1alpha1.NodeFitDisabled && id.Key.OwnerKind != daemonSetKind
}

// podFitOf is how id's pod is fitted under spec to the nodes its members' pods
// can land on, nil when it is not: an identity spec does not fit, or one none
// of whose placements has a candidate node, for which no capacity is known. A
// placement without a candidate bounds nothing: a pool scaled to zero is not
// a capacity of zero. An identity the inventory has not seen is one pod of
// long-running containers.
func podFitOf(spec sustainv1alpha1.RightSizingSpec, id *inventory.Identity, members []landing, bounds limitrange.Bounds) *podFit {
	members = slices.DeleteFunc(slices.Clone(members), func(l landing) bool { return len(l.Offers) == 0 })
	if len(members) == 0 {
		return nil
	}
	fit := fitOf(spec, id, bounds)
	fit.members = members
	return fit
}

// fitTo is how id's pod is fitted to room under spec, nil when no capacity is
// known.
func fitTo(spec sustainv1alpha1.RightSizingSpec, id *inventory.Identity, room capacity.Room, bounds limitrange.Bounds) *podFit {
	if len(room) == 0 {
		return nil
	}
	fit := fitOf(spec, id, bounds)
	fit.capacity = room
	return fit
}

func fitOf(spec sustainv1alpha1.RightSizingSpec, id *inventory.Identity, bounds limitrange.Bounds) *podFit {
	fit := &podFit{alone: map[string]struct{}{}}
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

// on is fit with its capacity settled for pod, whose request sides ran
// (docs/adr/0018). Only a candidate node that holds the pod's floors counts:
// the fit lowers no request below its floor, so the pod trimmed to any other
// node still would not fit it. For each member it is, among those, the node
// on which pod keeps the most of what it wants: the highest min(1, free CPU /
// wanted CPU, free memory / wanted memory), then the same with the CPU
// keepIntegerCPU would round the requests up to, so of the nodes that hold
// the pod one with room for the rounding wins, then the higher sum of the two
// ratios, then the larger CPU. One node bounds both resources, so the bound
// is a node the pod can run on, and a node that holds the pod as it is always
// wins: nothing is trimmed then. The pod must fit wherever one of its
// members' pods asks to land, so with several placements the capacity is, per
// resource, the tightest of their nodes. A placement none of whose nodes
// holds the floors bounds nothing, and with none left the pod is not fitted. fit itself is left as it is: a Request's
// fit serves every instant of a history.
func (fit *podFit) on(req Request, pod []containerSizing) *podFit {
	if fit == nil || len(fit.members) == 0 {
		return fit
	}
	request := func(res resourceKind, _ containerSizing, s *sizing) int64 { return res.units(s.request) }
	floor := func(res resourceKind, _ containerSizing, s *sizing) int64 { return res.units(s.floor) }
	cpu, memory := fit.asks(cpuResource, pod, request), fit.asks(memoryResource, pod, request)
	floorCPU, floorMemory := fit.asks(cpuResource, pod, floor), fit.asks(memoryResource, pod, floor)
	rounded := fit.asks(cpuResource, pod, req.roundedUp)
	out := *fit
	out.capacity, out.from = capacity.Room{}, map[corev1.ResourceName]landing{}
	for _, member := range fit.members {
		holding := slices.DeleteFunc(slices.Clone(member.Offers), func(o capacity.Offer) bool {
			return cpuResource.units(o.CPU) < floorCPU || memoryResource.units(o.Memory) < floorMemory
		})
		if len(holding) == 0 {
			continue
		}
		best := slices.MaxFunc(holding, func(a, b capacity.Offer) int {
			aLeast, aSum := kept(a, cpu, memory)
			bLeast, bSum := kept(b, cpu, memory)
			aRounded, _ := kept(a, rounded, memory)
			bRounded, _ := kept(b, rounded, memory)
			return cmp.Or(cmp.Compare(aLeast, bLeast), cmp.Compare(aRounded, bRounded), cmp.Compare(aSum, bSum), a.CPU.Cmp(b.CPU))
		})
		for name, free := range best.Room() {
			if tightest, ok := out.capacity[name]; !ok || free.Cmp(tightest) < 0 {
				out.capacity[name], out.from[name] = free, member
			}
		}
	}
	return &out
}

// kept is how much of a pod wanting cpu millicores and memory bytes o holds:
// the lower of the two parts, at most all of it, and their sum. A resource
// the pod wants none of is held without end.
func kept(o capacity.Offer, cpu, memory int64) (least, sum float64) {
	part := func(free, wanted int64) float64 {
		if wanted <= 0 {
			return math.Inf(1)
		}
		return float64(free) / float64(wanted)
	}
	c, m := part(cpuResource.units(o.CPU), cpu), part(memoryResource.units(o.Memory), memory)
	return min(1, c, m), c + m
}

// asks is what pod asks a node for of res, as fitNodes counts it, each
// container the Request sizes counting for what of reads of it: the
// containers that run together, or the init container asking the most on its
// own when that is more.
func (fit *podFit) asks(res resourceKind, pod []containerSizing, of func(resourceKind, containerSizing, *sizing) int64) int64 {
	var together, alone int64
	for i := range pod {
		s := pod[i].resources[res]
		_, runsAlone := fit.alone[pod[i].container.Name]
		switch {
		case runsAlone && s != nil:
			alone = max(alone, of(res, pod[i], s))
		case runsAlone:
		case s != nil:
			together += of(res, pod[i], s)
		default:
			together += res.declared(pod[i].container)
		}
	}
	for _, c := range fit.unsized {
		together += res.declared(c)
	}
	return max(together, alone)
}

func sidecar(c corev1.Container) bool {
	return c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways
}

// fitNodes is the pod-level stage of the request side of res: where
// the requests of the containers that run together exceed what the node fit
// settled on can hold, those the Request sizes are lowered by one common factor
// until they fit. No request goes below its floor, so a container its floor
// holds leaves the others to give up more. Only a DaemonSet's variant is
// fitted to a capacity its floors alone may exceed (on fits no other pod to
// one): every request stays at its floor then.
func fitNodes(res resourceKind, fit *podFit, pod []containerSizing) {
	if fit == nil {
		return
	}
	bound, ok := fit.capacity.Of(corev1.ResourceName(res))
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
			fit.together(res, bound, 0, []*sizing{s})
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
	fit.together(res, bound, declared, together)
}

// room is the most the request of res of pod[i] can be for the containers it
// runs with to fit the node fit settled on, as fitNodes counts them: negative when
// the others alone exceed it. False when the pod is not fitted.
func (fit *podFit) room(res resourceKind, pod []containerSizing, i int) (int64, bool) {
	if fit == nil {
		return 0, false
	}
	bound, ok := fit.capacity.Of(corev1.ResourceName(res))
	if !ok {
		return 0, false
	}
	room := res.units(bound)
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

// together fits sized, which run together beside containers declaring
// declared units of res between them, to bound.
func (fit *podFit) together(res resourceKind, bound resource.Quantity, declared int64, sized []*sizing) {
	podRequest := declared
	for _, s := range sized {
		podRequest += res.units(s.request)
	}
	budget := res.units(bound)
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
		st.Facts = map[string]string{factCapacity: bound.String(), factPodRequest: before.String()}
		if held[i] {
			st.Facts[factFloor] = s.floor.String()
		}
		if from, ok := fit.from[corev1.ResourceName(res)]; ok {
			st.Facts[factCandidates] = strconv.Itoa(from.Nodes)
			if from.placement != "" {
				st.Facts[factPlacement] = from.placement
			}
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

// declared is the request of res a container the Request does not size runs
// with, in units: the one c declares, else the limit it declares, which the
// apiserver gives it as its request, and zero when it declares neither.
func (r resourceKind) declared(c corev1.Container) int64 {
	name := corev1.ResourceName(r)
	if q, ok := c.Resources.Requests[name]; ok {
		return r.units(q)
	}
	if q, ok := c.Resources.Limits[name]; ok {
		return r.units(q)
	}
	return 0
}
