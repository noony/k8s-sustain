// Package limitrange reads what a namespace's LimitRanges ask of a container.
// It only reads LimitRanges: k8s-sustain never writes one.
package limitrange

import (
	"context"
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Bound is what a namespace's LimitRanges ask of one resource of a container.
// A nil field asks nothing.
type Bound struct {
	// Min is the least a request or a limit may be, Max the most. A container
	// needs a request where there is a Min and a limit where there is a Max.
	Min, Max *resource.Quantity
	// MaxLimitRequestRatio is the most a limit may be of its request. A
	// container needs both where there is one.
	MaxLimitRequestRatio *resource.Quantity
	// DefaultRequest and DefaultLimit are what the apiserver gives a
	// container that declares none.
	DefaultRequest, DefaultLimit *resource.Quantity
	// DefaultLimitDiffers says the namespace's LimitRanges default different
	// limits. Which one a container gets is then not defined, and
	// DefaultLimit is the lowest.
	DefaultLimitDiffers bool
}

// Bounds is what a namespace's LimitRanges ask of each of its containers, for
// the resources a Recommendation sizes: CPU and memory. A resource it lacks
// is not bounded. A Bounds a Reader returned may be shared: never modify it.
type Bounds map[corev1.ResourceName]Bound

var sized = []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory}

// Of is what ranges, the LimitRanges of one namespace, ask together. Only
// their type: Container items count: the apiserver validates a container
// against every one of them, so the bounds are the highest min, the lowest
// max and the lowest ratio. It fills a missing request or limit from the
// first LimitRange it lists that defaults one, an order nothing fixes, so
// where the LimitRanges' defaults differ Of takes the lowest default limit,
// saying so (DefaultLimitDiffers), and the highest default request. Within
// one LimitRange a later item's default replaces an earlier one's.
//
// The defaults are read as stored: the apiserver completes a LimitRange when
// it is written, a missing default limit with the max, a missing default
// request with the default limit or the min.
func Of(ranges []corev1.LimitRange) Bounds {
	out := Bounds{}
	for i := range ranges {
		requests, limits := corev1.ResourceList{}, corev1.ResourceList{}
		for _, item := range ranges[i].Spec.Limits {
			if item.Type != corev1.LimitTypeContainer {
				continue
			}
			maps.Copy(requests, item.DefaultRequest)
			maps.Copy(limits, item.Default)
			for _, name := range sized {
				b := out[name]
				b.Min = tightest(b.Min, item.Min, name, 1)
				b.Max = tightest(b.Max, item.Max, name, -1)
				b.MaxLimitRequestRatio = tightest(b.MaxLimitRequestRatio, atLeastOne(item.MaxLimitRequestRatio), name, -1)
				if b != (Bound{}) {
					out[name] = b
				}
			}
		}
		for _, name := range sized {
			b := out[name]
			if q, ok := limits[name]; ok && b.DefaultLimit != nil && q.Cmp(*b.DefaultLimit) != 0 {
				b.DefaultLimitDiffers = true
			}
			b.DefaultRequest = tightest(b.DefaultRequest, requests, name, 1)
			b.DefaultLimit = tightest(b.DefaultLimit, limits, name, -1)
			if b != (Bound{}) {
				out[name] = b
			}
		}
	}
	return out
}

// tightest is whichever of current and list's value for name compares as sign
// to the other: the higher for 1, the lower for -1. The value is copied, as
// list may be the informer cache's own.
func tightest(current *resource.Quantity, list corev1.ResourceList, name corev1.ResourceName, sign int) *resource.Quantity {
	q, ok := list[name]
	if !ok || (current != nil && q.Cmp(*current) != sign) {
		return current
	}
	q = q.DeepCopy()
	return &q
}

// atLeastOne is ratios without those below 1. The apiserver stores none, and
// a ratio of zero would have every limit divided by it.
func atLeastOne(ratios corev1.ResourceList) corev1.ResourceList {
	out := corev1.ResourceList{}
	for name, q := range ratios {
		if q.Cmp(*resource.NewQuantity(1, resource.DecimalSI)) >= 0 {
			out[name] = q
		}
	}
	return out
}

// Of is the bound of the resource named name, the zero Bound when it has
// none.
func (b Bounds) Of(name corev1.ResourceName) Bound {
	return b[name]
}

// Defaulted is c as the apiserver completes it in the namespace before
// anything validates it: a missing limit set to the default limit, a missing
// request to the default request. c is not modified: what Defaulted completes
// it completes on a copy.
func (b Bounds) Defaulted(c corev1.Container) corev1.Container {
	out := c.Resources
	copied := false
	set := func(list *corev1.ResourceList, name corev1.ResourceName, q resource.Quantity) {
		if !copied {
			out, copied = *c.Resources.DeepCopy(), true
		}
		if *list == nil {
			*list = corev1.ResourceList{}
		}
		(*list)[name] = q.DeepCopy()
	}
	for name, bound := range b {
		_, hasLimit := c.Resources.Limits[name]
		_, hasRequest := c.Resources.Requests[name]
		if !hasLimit && bound.DefaultLimit != nil {
			set(&out.Limits, name, *bound.DefaultLimit)
		}
		// A container declaring a limit and no request never gets the default
		// request: the apiserver sets a pod's missing request to its limit
		// before the namespace's defaults are applied.
		if !hasRequest && !hasLimit && bound.DefaultRequest != nil {
			set(&out.Requests, name, *bound.DefaultRequest)
		}
	}
	c.Resources = out
	return c
}

// LimitUndefined reports whether the limit of name a pod's container c runs
// with is one nothing defines: c declares none, and the namespace's
// LimitRanges default different ones.
func (b Bounds) LimitUndefined(c corev1.Container, name corev1.ResourceName) bool {
	_, declared := c.Resources.Limits[name]
	return !declared && b[name].DefaultLimitDiffers
}

// AdmitsRatio reports whether a container with limit and request passes the
// bound's MaxLimitRequestRatio, true when it has none. It repeats the
// apiserver's own arithmetic, float64 on milli-values, rather than an exact
// one: a limit exactly at the ratio can round to either side of it, and the
// apiserver's rounding is the one that admits or rejects the pod.
func (b Bound) AdmitsRatio(limit, request resource.Quantity) bool {
	if b.MaxLimitRequestRatio == nil {
		return true
	}
	enforced := b.MaxLimitRequestRatio
	req, lim := request.Value(), limit.Value()
	if req <= resource.MaxMilliValue && lim <= resource.MaxMilliValue && enforced.Value() <= resource.MaxMilliValue {
		req, lim = request.MilliValue(), limit.MilliValue()
	}
	if req == 0 || lim == 0 {
		return false
	}
	observed := float64(lim) / float64(req)
	most := float64(enforced.Value())
	if enforced.Value() <= resource.MaxMilliValue {
		observed *= 1000
		most = float64(enforced.MilliValue())
	}
	return observed <= most
}

// Reader reads a namespace's Bounds from its LimitRanges. It keeps nothing:
// every read Lists the namespace, so a LimitRange is honoured by the first
// read after it changed.
type Reader struct {
	c client.Reader
}

func NewReader(c client.Reader) *Reader {
	return &Reader{c: c}
}

// ForNamespace is what the LimitRanges of namespace ask now.
func (r *Reader) ForNamespace(ctx context.Context, namespace string) (Bounds, error) {
	var list corev1.LimitRangeList
	if err := r.c.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("listing LimitRanges: %w", err)
	}
	return Of(list.Items), nil
}
