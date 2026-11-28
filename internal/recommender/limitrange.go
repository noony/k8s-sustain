package recommender

import (
	"context"
	"math"
	"math/big"

	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/noony/k8s-sustain/internal/inventory"
	"github.com/noony/k8s-sustain/internal/limitrange"
)

const (
	stageLimitRange = "limitRange"

	factMin = "min"
	factMax = "max"
	// factDefault is the namespace's default limit, recorded when a limit the
	// Policy removes is set from it.
	factDefault = "default"
	// factLowestDefault is the lowest of the namespace's differing default
	// limits, recorded when the limit is set so that none of them applies.
	factLowestDefault = "lowestDefault"
)

// Bounds reads what a namespace's LimitRanges ask of its containers.
// limitrange.Reader reads it from the cluster.
type Bounds interface {
	ForNamespace(ctx context.Context, namespace string) (limitrange.Bounds, error)
}

// boundsReadConcurrency bounds how many namespaces Assemble reads the
// LimitRanges of at once.
const boundsReadConcurrency = 4

// readBounds starts reading the bounds of each namespace ids live in, once
// per namespace, and returns what waits for them all and answers them by
// namespace. A failed read is logged, once for its namespace, and leaves the
// namespace without bounds: its identities are computed as if it had no
// LimitRange, as a failed autoscaler read leaves one uncoordinated.
func readBounds(ctx context.Context, bounds Bounds, ids []*inventory.Identity) (wait func() map[string]limitrange.Bounds) {
	seen := map[string]struct{}{}
	var namespaces []string
	for _, id := range ids {
		ns := id.Key.Namespace
		if _, ok := seen[ns]; !ok {
			seen[ns] = struct{}{}
			namespaces = append(namespaces, ns)
		}
	}
	read := make([]limitrange.Bounds, len(namespaces))
	done := make(chan struct{})
	go func() {
		defer close(done)
		var g errgroup.Group
		g.SetLimit(boundsReadConcurrency)
		for i, ns := range namespaces {
			g.Go(func() error {
				b, err := bounds.ForNamespace(ctx, ns)
				if err != nil {
					log.FromContext(ctx).Error(err, "reading the namespace's LimitRanges failed; its identities are recommended without their bounds",
						"namespace", ns)
					return nil
				}
				read[i] = b
				return nil
			})
		}
		_ = g.Wait()
	}()
	return func() map[string]limitrange.Bounds {
		<-done
		out := make(map[string]limitrange.Bounds, len(namespaces))
		for i, ns := range namespaces {
			out[ns] = read[i]
		}
		return out
	}
}

// defaulted is cs as the apiserver completes them under bounds, the
// containers the chain sizes: keepLimit, keepLimitRequestRatio and the guard
// then read the limit a pod is admitted with. The copies are what is
// completed: cs are the inventory's, shared with the informer cache. With
// them, for each container, the resources whose limit nothing defines
// (limitrange.Bounds.LimitUndefined), which the chain completed with the
// lowest default.
func defaulted(bounds limitrange.Bounds, cs []corev1.Container) ([]corev1.Container, [][]resourceKind) {
	if len(bounds) == 0 {
		return cs, nil
	}
	out, undefined := make([]corev1.Container, len(cs)), make([][]resourceKind, len(cs))
	for i, c := range cs {
		out[i] = bounds.Defaulted(c)
		for _, res := range resourceKinds {
			if bounds.LimitUndefined(c, corev1.ResourceName(res)) {
				undefined[i] = append(undefined[i], res)
			}
		}
	}
	return out, undefined
}

// boundRequest is the request side's stage of the namespace's LimitRanges:
// the request is raised to the namespace's min and capped at its max, and
// where the container keeps a limit the namespace's ratio applies to, raised
// to the lowest request that ratio admits under it, so the limit holds and
// nothing gets less than it had. It runs after everything that could move a
// request out of these bounds, the Policy's minAllowed and maxAllowed, the
// OOM floor and the node fit's floor included: the apiserver rejects a pod
// outside them (docs/adr/0015). Only keepIntegerCPU follows, which rounds
// within them.
func (s *sizing) boundRequest(res resourceKind) {
	b := s.sc.bound
	bounded, facts := s.request, map[string]string{}
	if b.Min != nil && bounded.Cmp(*b.Min) < 0 {
		bounded, facts[factMin] = res.atLeast(*b.Min), fact(b.Min)
	}
	if kept := s.keptLimit(res); kept != nil && b.MaxLimitRequestRatio != nil {
		if least := res.leastRequestUnder(b, res.within(*kept, b)); bounded.Cmp(least) < 0 {
			bounded, facts[factRatio] = least, fact(b.MaxLimitRequestRatio)
		}
	}
	if b.Max != nil && bounded.Cmp(*b.Max) > 0 {
		bounded, facts[factMax] = res.atMost(*b.Max), fact(b.Max)
	}
	if bounded.Cmp(s.request) == 0 {
		return
	}
	st := quantityStage(stageLimitRange, bounded)
	st.Facts = facts
	s.request, s.winner = bounded, -1
	s.stages = append(s.stages, st)
}

// keptLimit is the limit the container keeps under the Policy's limit
// strategy, nil when the strategy sets or removes it or the container has
// none. A kept limit does not depend on the request, so it is known before
// the request is final.
func (s *sizing) keptLimit(res resourceKind) *resource.Quantity {
	cfg := s.sc.config.Limits
	l, _ := strategyOf(cfg).limit(limitBasis{res: res, request: s.request, current: s.sc.container.Resources, cfg: cfg})
	if l.set {
		return nil
	}
	return l.value
}

// boundLimit is the limit-side stage of the namespace's LimitRanges, on the
// final request: a limit is raised to the min and capped at the max and at
// what the ratio admits over the request. A container left without a limit,
// removed by the Policy or never declared, cannot stay without where the
// namespace asks for one or defaults one: the apiserver would reject the pod
// or hand it the default back. It gets the most permissive the namespace
// admits: the max, else the larger of the default and the request, else what
// the ratio admits. And a limit the container keeps is set when pin says
// nothing defines it: left to the pod, it would be whichever of the
// namespace's differing defaults the apiserver applied, not the lowest one
// the chain sized the container with. False when the namespace asks nothing
// of l.
func boundLimit(res resourceKind, sc stageContext, l limit, request resource.Quantity) (limit, map[string]string, bool) {
	b, pin := sc.bound, sc.limitUndefined && l.value != nil && !l.set
	facts := map[string]string{}
	if pin {
		facts[factLowestDefault] = fact(b.DefaultLimit)
	}
	var v resource.Quantity
	switch {
	case l.value != nil:
		v = *l.value
	case b.Max != nil:
		v, facts[factMax] = res.atMost(*b.Max), fact(b.Max)
	case b.DefaultLimit != nil:
		v, facts[factDefault] = res.atLeast(*b.DefaultLimit), fact(b.DefaultLimit)
		if v.Cmp(request) < 0 {
			v = request.DeepCopy()
		}
	case b.MaxLimitRequestRatio != nil:
		v, facts[factRatio] = res.mostLimitOver(b, request), fact(b.MaxLimitRequestRatio)
	default:
		return l, nil, false
	}
	if b.Min != nil && v.Cmp(*b.Min) < 0 {
		v, facts[factMin] = res.atLeast(*b.Min), fact(b.Min)
	}
	if b.Max != nil && v.Cmp(*b.Max) > 0 {
		v, facts[factMax] = res.atMost(*b.Max), fact(b.Max)
	}
	if !b.AdmitsRatio(v, request) {
		v, facts[factRatio] = res.mostLimitOver(b, request), fact(b.MaxLimitRequestRatio)
	}
	if l.value != nil && v.Cmp(*l.value) == 0 && !pin {
		return l, nil, false
	}
	return limit{value: &v, set: true}, facts, true
}

// fact renders q for a trace, on a copy: String caches its result in the
// Quantity it is called on, and a namespace's bounds are shared by the
// identities computed in parallel.
func fact(q *resource.Quantity) string {
	v := *q
	return v.String()
}

// within is limit as the limit side leaves it under b's min and max.
func (r resourceKind) within(limit resource.Quantity, b limitrange.Bound) resource.Quantity {
	if b.Min != nil && limit.Cmp(*b.Min) < 0 {
		limit = r.atLeast(*b.Min)
	}
	if b.Max != nil && limit.Cmp(*b.Max) > 0 {
		limit = r.atMost(*b.Max)
	}
	return limit
}

// atLeast is q rounded up to what a request or limit is written in, a whole
// millicore or byte, in the resource's own format: scaleByRatio reads the
// format to tell memory from CPU.
func (r resourceKind) atLeast(q resource.Quantity) resource.Quantity {
	return r.fromUnits(r.units(q))
}

// atMost is q rounded down to a whole millicore or byte.
func (r resourceKind) atMost(q resource.Quantity) resource.Quantity {
	n := r.units(q)
	if up := r.fromUnits(n); up.Cmp(q) > 0 {
		n--
	}
	return r.fromUnits(n)
}

// leastRequestUnder is the lowest request b's ratio admits under limit, a
// whole MiB for memory unless that passes the limit.
func (r resourceKind) leastRequestUnder(b limitrange.Bound, limit resource.Quantity) resource.Quantity {
	most := r.units(limit)
	units := scale(most, 1000, b.MaxLimitRequestRatio.MilliValue(), true)
	if r == memoryResource {
		if whole := (units + mebibyte - 1) / mebibyte * mebibyte; whole <= most {
			units = whole
		}
	}
	for units < most && !b.AdmitsRatio(limit, r.fromUnits(units)) {
		units++
	}
	return r.fromUnits(units)
}

// mostLimitOver is the highest limit b's ratio admits over request, never
// below request.
func (r resourceKind) mostLimitOver(b limitrange.Bound, request resource.Quantity) resource.Quantity {
	least := r.units(request)
	units := scale(least, b.MaxLimitRequestRatio.MilliValue(), 1000, false)
	for units > least && !b.AdmitsRatio(r.fromUnits(units), request) {
		units--
	}
	return r.fromUnits(max(units, least))
}

// scale is n × num / den, rounded up or down, and the highest int64 where it
// would overflow.
func scale(n, num, den int64, up bool) int64 {
	v := new(big.Int).Mul(big.NewInt(n), big.NewInt(num))
	if up {
		v.Add(v, big.NewInt(den-1))
	}
	if v.Div(v, big.NewInt(den)); !v.IsInt64() {
		return math.MaxInt64
	}
	return v.Int64()
}
