package recommender_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/inventory"
	"github.com/noony/k8s-sustain/internal/limitrange"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/recommender/recommendertest"
	"github.com/noony/k8s-sustain/internal/workload"
)

// namespaceRanges is a namespace's LimitRanges as the apiserver's LimitRanger
// plugin applies them to a container, in the order it lists them. It repeats
// that plugin's rules on its own, apart from the code under test.
type namespaceRanges []corev1.LimitRange

// complete gives c the defaults it lacks: the first LimitRange listed that
// defaults a value fills it.
func (n namespaceRanges) complete(c *corev1.Container) {
	for _, lr := range n {
		requests, limits := corev1.ResourceList{}, corev1.ResourceList{}
		for _, item := range lr.Spec.Limits {
			if item.Type == corev1.LimitTypeContainer {
				maps.Copy(requests, item.DefaultRequest)
				maps.Copy(limits, item.Default)
			}
		}
		fill := func(into *corev1.ResourceList, from corev1.ResourceList) {
			if *into == nil {
				*into = corev1.ResourceList{}
			}
			for name, q := range from {
				if _, found := (*into)[name]; !found {
					(*into)[name] = q.DeepCopy()
				}
			}
		}
		fill(&c.Resources.Limits, limits)
		fill(&c.Resources.Requests, requests)
	}
}

// comparable is request, limit and enforced as the plugin compares them: in
// milli-units unless one would overflow.
func comparable(request, limit, enforced resource.Quantity) (int64, int64, int64) {
	r, l, e := request.Value(), limit.Value(), enforced.Value()
	if r <= resource.MaxMilliValue && l <= resource.MaxMilliValue && e <= resource.MaxMilliValue {
		r, l, e = request.MilliValue(), limit.MilliValue(), enforced.MilliValue()
	}
	return r, l, e
}

// rejections is why the apiserver refuses c: every min, max and ratio of
// every type: Container item it breaks, and a request above its limit.
func (n namespaceRanges) rejections(c corev1.Container) []string {
	var out []string
	for _, lr := range n {
		for _, item := range lr.Spec.Limits {
			if item.Type != corev1.LimitTypeContainer {
				continue
			}
			for name, enforced := range item.Min {
				req, hasReq := c.Resources.Requests[name]
				lim, hasLim := c.Resources.Limits[name]
				r, l, e := comparable(req, lim, enforced)
				switch {
				case !hasReq:
					out = append(out, fmt.Sprintf("min %s of %s: no request", enforced.String(), name))
				case r < e:
					out = append(out, fmt.Sprintf("min %s of %s: request %s", enforced.String(), name, req.String()))
				case hasLim && l < e:
					out = append(out, fmt.Sprintf("min %s of %s: limit %s", enforced.String(), name, lim.String()))
				}
			}
			for name, enforced := range item.Max {
				req, hasReq := c.Resources.Requests[name]
				lim, hasLim := c.Resources.Limits[name]
				r, l, e := comparable(req, lim, enforced)
				switch {
				case !hasLim:
					out = append(out, fmt.Sprintf("max %s of %s: no limit", enforced.String(), name))
				case l > e:
					out = append(out, fmt.Sprintf("max %s of %s: limit %s", enforced.String(), name, lim.String()))
				case hasReq && r > e:
					out = append(out, fmt.Sprintf("max %s of %s: request %s", enforced.String(), name, req.String()))
				}
			}
			for name, enforced := range item.MaxLimitRequestRatio {
				req, hasReq := c.Resources.Requests[name]
				lim, hasLim := c.Resources.Limits[name]
				r, l, _ := comparable(req, lim, enforced)
				if !hasReq || r == 0 || !hasLim || l == 0 {
					out = append(out, fmt.Sprintf("ratio %s of %s: request %s, limit %s, one is missing", enforced.String(), name, req.String(), lim.String()))
					continue
				}
				observed, most := float64(l)/float64(r), float64(enforced.Value())
				if enforced.Value() <= resource.MaxMilliValue {
					observed, most = observed*1000, float64(enforced.MilliValue())
				}
				if observed > most {
					out = append(out, fmt.Sprintf("ratio %s of %s: limit %s over request %s", enforced.String(), name, lim.String(), req.String()))
				}
			}
		}
	}
	for name, lim := range c.Resources.Limits {
		if req, ok := c.Resources.Requests[name]; ok && req.Cmp(lim) > 0 {
			out = append(out, fmt.Sprintf("%s: request %s above limit %s", name, req.String(), lim.String()))
		}
	}
	return out
}

// admit is what becomes of a pod's container declared in the namespace when
// rec is injected into it: the apiserver sets a missing request to the limit,
// LimitRanger completes the container, the webhook injects, LimitRanger
// completes it again, and then validates it. It returns the container the pod
// would run and why the apiserver refuses it, nothing when it is admitted.
func (n namespaceRanges) admit(declared corev1.Container, rec workload.ContainerRecommendation) (corev1.Container, []string) {
	c := *declared.DeepCopy()
	for name, lim := range c.Resources.Limits {
		if _, ok := c.Resources.Requests[name]; !ok {
			if c.Resources.Requests == nil {
				c.Resources.Requests = corev1.ResourceList{}
			}
			c.Resources.Requests[name] = lim.DeepCopy()
		}
	}
	n.complete(&c)
	inj := workload.Inject([]corev1.Container{c}, nil, false, map[string]workload.ContainerRecommendation{c.Name: rec})
	for _, w := range inj.Writes {
		c.Resources = w.Resources
	}
	n.complete(&c)
	return c, n.rejections(c)
}

// orders is every order the apiserver may list ranges in. Which LimitRange
// it lists first decides the defaults a container gets where they differ.
func orders(ranges []corev1.LimitRange) [][]corev1.LimitRange {
	if len(ranges) <= 1 {
		return [][]corev1.LimitRange{ranges}
	}
	var out [][]corev1.LimitRange
	for i := range ranges {
		rest := slices.Concat(ranges[:i:i], ranges[i+1:])
		for _, tail := range orders(rest) {
			out = append(out, append([]corev1.LimitRange{ranges[i]}, tail...))
		}
	}
	return out
}

// refusal is the first order of ranges in which a pod running declared with
// rec injected is refused: the container it would run and why. No reason
// when every order admits it.
func refusal(ranges []corev1.LimitRange, declared corev1.Container, rec workload.ContainerRecommendation) (corev1.Container, []string) {
	for _, order := range orders(ranges) {
		if c, why := namespaceRanges(order).admit(declared, rec); len(why) > 0 {
			return c, why
		}
	}
	return corev1.Container{}, nil
}

// wantAdmitted fails when a pod running declared with rec injected is refused
// in a namespace holding ranges, whichever of them the apiserver lists first.
func wantAdmitted(t *testing.T, ranges []corev1.LimitRange, declared corev1.Container, rec workload.ContainerRecommendation) {
	t.Helper()
	if c, why := refusal(ranges, declared, rec); len(why) > 0 {
		t.Errorf("the pod is refused with %s: %v", renderResources(c.Resources), why)
	}
}

func renderResources(r corev1.ResourceRequirements) string {
	render := func(rl corev1.ResourceList) string {
		var out []string
		for _, name := range slices.Sorted(maps.Keys(rl)) {
			q := rl[name]
			out = append(out, string(name)+"="+q.String())
		}
		return fmt.Sprint(out)
	}
	return "requests " + render(r.Requests) + " limits " + render(r.Limits)
}

// stored is a LimitRange of one type: Container item as the apiserver stores
// it: a default limit it lacks is its max, a default request it lacks its
// default limit, else its min.
func stored(item corev1.LimitRangeItem) corev1.LimitRange {
	item.Type = corev1.LimitTypeContainer
	item.Default, item.DefaultRequest = maps.Clone(item.Default), maps.Clone(item.DefaultRequest)
	if item.Default == nil {
		item.Default = corev1.ResourceList{}
	}
	if item.DefaultRequest == nil {
		item.DefaultRequest = corev1.ResourceList{}
	}
	for _, from := range []struct{ values, into corev1.ResourceList }{
		{item.Max, item.Default}, {item.Default, item.DefaultRequest}, {item.Min, item.DefaultRequest},
	} {
		for name, q := range from.values {
			if _, ok := from.into[name]; !ok {
				from.into[name] = q.DeepCopy()
			}
		}
	}
	return corev1.LimitRange{Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{item}}}
}

func quantities(name corev1.ResourceName, q string) corev1.ResourceList {
	if q == "" {
		return nil
	}
	return corev1.ResourceList{name: resource.MustParse(q)}
}

// ranged is the item of a LimitRange asking minQ, maxQ and ratio of name, and
// defaulting its request and limit; an empty value asks or defaults nothing.
func ranged(name corev1.ResourceName, minQ, maxQ, ratio, defaultRequest, defaultLimit string) corev1.LimitRangeItem {
	return corev1.LimitRangeItem{
		Min: quantities(name, minQ), Max: quantities(name, maxQ), MaxLimitRequestRatio: quantities(name, ratio),
		DefaultRequest: quantities(name, defaultRequest), Default: quantities(name, defaultLimit),
	}
}

func declaring(name corev1.ResourceName, request, limit string) corev1.ResourceRequirements {
	return corev1.ResourceRequirements{Requests: quantities(name, request), Limits: quantities(name, limit)}
}

// boundedBy is the bounds of the namespace of fitKey when it holds ranges.
func boundedBy(ranges ...corev1.LimitRange) recommendertest.StaticBounds {
	return recommendertest.StaticBounds{ByNamespace: map[string]limitrange.Bounds{fitKey.Namespace: limitrange.Of(ranges)}}
}

// sizing is a spec that sizes name with requests and limits, no headroom
// unless requests sets one, and keeps the other resource's limit.
func sizingOf(name corev1.ResourceName, requests sustainv1alpha1.ResourceRequestsConfig, limits sustainv1alpha1.ResourceLimitsConfig) sustainv1alpha1.RightSizingSpec {
	var spec sustainv1alpha1.RightSizingSpec
	rc := &spec.ResourcesConfigs.CPU
	if name == corev1.ResourceMemory {
		rc = &spec.ResourcesConfigs.Memory
	}
	rc.Requests, rc.Limits = requests, limits
	return spec
}

// cappedOf is the highest limit of name the container app was capped at, and
// no input when v is zero.
func cappedOf(name corev1.ResourceName, v float64) recommender.InputsOption {
	if v == 0 {
		return func(*recommender.WorkloadInputs) {}
	}
	if name == corev1.ResourceMemory {
		return recommender.WithMemoryCapped(promclient.ContainerValues{"app": v})
	}
	return recommender.WithCPUCapped(promclient.ContainerValues{"app": v})
}

func usageOf(name corev1.ResourceName, v float64) recommender.InputsOption {
	if name == corev1.ResourceMemory {
		return recommender.WithMemoryUsage(promclient.ContainerValues{"app": v})
	}
	return recommender.WithCPUUsage(promclient.ContainerValues{"app": v})
}

// recommended is what rec and tr hold for name: the request, the limit it
// sets, whether it removes the limit, and the resource's trace.
func recommendedOf(rec workload.ContainerRecommendation, tr sustainv1alpha1.ContainerTrace, name corev1.ResourceName) (request, limit *resource.Quantity, removed bool, _ *sustainv1alpha1.ResourceTrace) {
	if name == corev1.ResourceMemory {
		return rec.MemoryRequest, rec.MemoryLimit, rec.RemoveMemoryLimit, tr.Memory
	}
	return rec.CPURequest, rec.CPULimit, rec.RemoveCPULimit, tr.CPU
}

// wantBoundStage fails unless stages hold a limitRange stage exactly when
// facts is set, with those facts.
func wantBoundStage(t *testing.T, side string, stages []sustainv1alpha1.TraceStage, facts map[string]string) {
	t.Helper()
	i := slices.IndexFunc(stages, func(st sustainv1alpha1.TraceStage) bool { return st.Stage == "limitRange" })
	switch {
	case facts == nil && i >= 0:
		t.Errorf("%s stages = %v with facts %v, want no limitRange stage", side, stageNames(stages), stages[i].Facts)
	case facts != nil && i < 0:
		t.Errorf("%s stages = %v, want a limitRange stage bound by %v", side, stageNames(stages), facts)
	case facts != nil && !maps.Equal(stages[i].Facts, facts):
		t.Errorf("%s limitRange facts = %v, want %v", side, stages[i].Facts, facts)
	}
}

const removed = "removed"

// For every limit strategy and every constraint a LimitRange puts on a
// container, the Recommendation is what the namespace admits, its trace says
// which bound moved it, and a pod it is injected into passes admission.
func TestLimitRange_BoundsTheRecommendation(t *testing.T) {
	const cpu, memory = corev1.ResourceCPU, corev1.ResourceMemory
	keepLimit := sustainv1alpha1.ResourceLimitsConfig{KeepLimit: true}
	noLimit := sustainv1alpha1.ResourceLimitsConfig{NoLimit: true}
	equalsToRequest := sustainv1alpha1.ResourceLimitsConfig{EqualsToRequest: true}
	threeTimes := sustainv1alpha1.ResourceLimitsConfig{RequestsLimitsRatio: ptr.To(3.0)}
	keepRatio := sustainv1alpha1.ResourceLimitsConfig{KeepLimitRequestRatio: true}

	cases := []struct {
		name     string
		resource corev1.ResourceName
		ranges   []corev1.LimitRange
		declared corev1.ResourceRequirements
		requests sustainv1alpha1.ResourceRequestsConfig
		limits   sustainv1alpha1.ResourceLimitsConfig
		usage    float64
		oom      *recommender.OOM
		// capped is the highest limit the container was capped at, zero for
		// none.
		capped float64
		nodes  recommender.Capacity

		wantRequest string
		// wantLimit is the limit the Recommendation sets, removed when it
		// removes it, empty when it leaves the container's own.
		wantLimit string
		// The facts of each side's limitRange stage, nil for no stage.
		wantRequestFacts, wantLimitFacts map[string]string
	}{
		{
			name: "a request below the min is raised to it", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "100m", "", "", "", ""))},
			limits: equalsToRequest, usage: 0.05,
			wantRequest: "100m", wantLimit: "100m", wantRequestFacts: map[string]string{"min": "100m"},
		},
		{
			name: "a request above the max is capped at it", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "", "2", "", "", ""))},
			limits: equalsToRequest, usage: 3,
			wantRequest: "2", wantLimit: "2", wantRequestFacts: map[string]string{"max": "2"},
		},
		{
			name: "keepLimit: a lowered request that breaks the ratio rises to meet the limit", resource: cpu,
			ranges:   []corev1.LimitRange{stored(ranged(cpu, "", "", "4", "", ""))},
			declared: declaring(cpu, "1", "2"), limits: keepLimit, usage: 0.2,
			wantRequest: "500m", wantRequestFacts: map[string]string{"ratio": "4"},
		},
		{
			name: "keepLimit: memory rises to a whole MiB under the limit", resource: memory,
			ranges:   []corev1.LimitRange{stored(ranged(memory, "", "", "3", "", ""))},
			declared: declaring(memory, "50Mi", "100Mi"), limits: keepLimit, usage: 10 * mi,
			wantRequest: "34Mi", wantRequestFacts: map[string]string{"ratio": "3"},
		},
		{
			name: "keepLimit: a limit above the max is set to it", resource: cpu,
			ranges:   []corev1.LimitRange{stored(ranged(cpu, "", "2", "", "", ""))},
			declared: declaring(cpu, "1", "4"), limits: keepLimit, usage: 0.5,
			wantRequest: "500m", wantLimit: "2", wantLimitFacts: map[string]string{"max": "2"},
		},
		{
			name: "keepLimit: the request meets a limit the max lowered", resource: cpu,
			ranges:   []corev1.LimitRange{stored(ranged(cpu, "", "2", "2", "", ""))},
			declared: declaring(cpu, "1", "4"), limits: keepLimit, usage: 0.2,
			wantRequest: "1", wantLimit: "2",
			wantRequestFacts: map[string]string{"ratio": "2"}, wantLimitFacts: map[string]string{"max": "2"},
		},
		{
			name: "keepLimit: a limit below the min is raised with its request", resource: cpu,
			ranges:   []corev1.LimitRange{stored(ranged(cpu, "500m", "", "", "", ""))},
			declared: declaring(cpu, "100m", "200m"), limits: keepLimit, usage: 0.1,
			wantRequest: "500m", wantLimit: "500m",
			wantRequestFacts: map[string]string{"min": "500m"}, wantLimitFacts: map[string]string{"min": "500m"},
		},
		{
			name: "keepLimit: a container without a limit is sized with the namespace's default", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "", "", "", "100m", "1"))},
			limits: keepLimit, usage: 1.5,
			wantRequest: "1500m", wantLimit: "1500m",
		},
		{
			name: "keepLimitRequestRatio: a container without resources keeps the ratio of the namespace's defaults", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "", "", "", "500m", "2"))},
			limits: keepRatio, usage: 0.25,
			wantRequest: "250m", wantLimit: "1",
		},
		{
			name: "requestsLimitsRatio above the ratio: the limit is lowered", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "", "", "2", "", ""))},
			limits: threeTimes, usage: 0.5,
			wantRequest: "500m", wantLimit: "1", wantLimitFacts: map[string]string{"ratio": "2"},
		},
		{
			name: "requestsLimitsRatio above the max: the limit is capped", resource: memory,
			ranges: []corev1.LimitRange{stored(ranged(memory, "", "256Mi", "", "", ""))},
			limits: threeTimes, usage: 100 * mi,
			wantRequest: "100Mi", wantLimit: "256Mi", wantLimitFacts: map[string]string{"max": "256Mi"},
		},
		{
			name: "noLimit under a max: the limit is the max", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "", "2", "", "", ""))},
			limits: noLimit, usage: 0.5,
			wantRequest: "500m", wantLimit: "2", wantLimitFacts: map[string]string{"max": "2"},
		},
		{
			name: "noLimit under a max and a ratio: the limit is what the ratio admits", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "", "2", "2", "", ""))},
			limits: noLimit, usage: 0.5,
			wantRequest: "500m", wantLimit: "1", wantLimitFacts: map[string]string{"max": "2", "ratio": "2"},
		},
		{
			name: "noLimit where the namespace defaults a limit above the request: the default", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "", "", "", "", "1"))},
			limits: noLimit, usage: 0.5,
			wantRequest: "500m", wantLimit: "1", wantLimitFacts: map[string]string{"default": "1"},
		},
		{
			name: "noLimit where the namespace defaults a limit below the request: the request", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "", "", "", "", "1"))},
			limits: noLimit, usage: 1.5,
			wantRequest: "1500m", wantLimit: "1500m", wantLimitFacts: map[string]string{"default": "1"},
		},
		{
			name: "noLimit where the namespace defaults no limit: removed", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "100m", "", "", "", ""))},
			limits: noLimit, usage: 0.5,
			wantRequest: "500m", wantLimit: removed,
		},
		{
			name: "noLimit under a ratio alone: the limit is what the ratio admits", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "", "", "2", "", ""))},
			limits: noLimit, usage: 0.5,
			wantRequest: "500m", wantLimit: "1", wantLimitFacts: map[string]string{"ratio": "2"},
		},
		{
			name: "two LimitRanges: the highest min", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "100m", "4", "", "", "")), stored(ranged(cpu, "200m", "2", "", "", ""))},
			limits: equalsToRequest, usage: 0.05,
			wantRequest: "200m", wantLimit: "200m", wantRequestFacts: map[string]string{"min": "200m"},
		},
		{
			name: "two LimitRanges: the lowest max", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "100m", "4", "", "", "")), stored(ranged(cpu, "200m", "2", "", "", ""))},
			limits: equalsToRequest, usage: 3,
			wantRequest: "2", wantLimit: "2", wantRequestFacts: map[string]string{"max": "2"},
		},
		{
			name: "two LimitRanges: the lowest ratio", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "", "", "4", "", "")), stored(ranged(cpu, "", "", "2", "", ""))},
			limits: threeTimes, usage: 0.5,
			wantRequest: "500m", wantLimit: "1", wantLimitFacts: map[string]string{"ratio": "2"},
		},
		{
			name: "two LimitRanges defaulting different limits: keepLimit sets the lowest, the request meets it", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "", "", "1500m", "", "1")), stored(ranged(cpu, "", "", "", "250m", "3"))},
			limits: keepLimit, usage: 0.333,
			wantRequest: "667m", wantLimit: "1",
			wantRequestFacts: map[string]string{"ratio": "1500m"}, wantLimitFacts: map[string]string{"lowestDefault": "1"},
		},
		{
			name: "two LimitRanges defaulting different limits: a default above the other's max is never left to the pod", resource: memory,
			ranges: []corev1.LimitRange{stored(ranged(memory, "", "1Gi", "", "", "512Mi")), stored(ranged(memory, "", "", "", "", "2Gi"))},
			limits: keepLimit, usage: 100 * mi,
			wantRequest: "100Mi", wantLimit: "512Mi", wantLimitFacts: map[string]string{"lowestDefault": "512Mi"},
		},
		{
			name: "two LimitRanges defaulting different limits: a declared limit is left alone", resource: cpu,
			ranges:   []corev1.LimitRange{stored(ranged(cpu, "", "", "", "", "1")), stored(ranged(cpu, "", "", "", "", "3"))},
			declared: declaring(cpu, "500m", "2"), limits: keepLimit, usage: 0.5,
			wantRequest: "500m",
		},
		{
			name: "two LimitRanges defaulting the same limit: the limit is left to the default", resource: cpu,
			ranges: []corev1.LimitRange{stored(ranged(cpu, "", "", "4", "", "1")), stored(ranged(cpu, "", "", "", "500m", "1"))},
			limits: keepLimit, usage: 0.5,
			wantRequest: "500m",
		},
		{
			name: "maxAllowed above the max: the max wins", resource: cpu,
			ranges:   []corev1.LimitRange{stored(ranged(cpu, "", "2", "", "", ""))},
			requests: sustainv1alpha1.ResourceRequestsConfig{MaxAllowed: ptr.To(resource.MustParse("3"))},
			limits:   equalsToRequest, usage: 5,
			wantRequest: "2", wantLimit: "2", wantRequestFacts: map[string]string{"max": "2"},
		},
		{
			name: "minAllowed above the max: the max wins", resource: cpu,
			ranges:   []corev1.LimitRange{stored(ranged(cpu, "", "2", "", "", ""))},
			requests: sustainv1alpha1.ResourceRequestsConfig{MinAllowed: ptr.To(resource.MustParse("3"))},
			limits:   equalsToRequest, usage: 0.5,
			wantRequest: "2", wantLimit: "2", wantRequestFacts: map[string]string{"max": "2"},
		},
		{
			name: "maxAllowed below the min: the min wins", resource: cpu,
			ranges:   []corev1.LimitRange{stored(ranged(cpu, "500m", "", "", "", ""))},
			requests: sustainv1alpha1.ResourceRequestsConfig{MaxAllowed: ptr.To(resource.MustParse("200m"))},
			limits:   equalsToRequest, usage: 1,
			wantRequest: "500m", wantLimit: "500m", wantRequestFacts: map[string]string{"min": "500m"},
		},
		{
			name: "the OOM floor above the max: the max wins", resource: memory,
			ranges: []corev1.LimitRange{stored(ranged(memory, "", "256Mi", "", "", ""))},
			limits: equalsToRequest, usage: 64 * mi, oom: &recommender.OOM{Kills: 1, LimitBytes: 512 * mi},
			wantRequest: "256Mi", wantLimit: "256Mi", wantRequestFacts: map[string]string{"max": "256Mi"},
		},
		{
			name: "keepLimit: a limit raised for a cap is capped at the max", resource: cpu,
			ranges:   []corev1.LimitRange{stored(ranged(cpu, "", "1100m", "", "", ""))},
			declared: declaring(cpu, "500m", "1"), limits: keepLimit, usage: 0.3, capped: 1,
			wantRequest: "300m", wantLimit: "1100m", wantLimitFacts: map[string]string{"max": "1100m"},
		},
		{
			name: "keepLimit: a limit raised for a cap stays within the ratio", resource: cpu,
			ranges:   []corev1.LimitRange{stored(ranged(cpu, "", "", "3", "", ""))},
			declared: declaring(cpu, "500m", "1"), limits: keepLimit, usage: 0.35, capped: 1,
			wantRequest: "350m", wantLimit: "1050m", wantLimitFacts: map[string]string{"ratio": "3"},
		},
		{
			name: "keepLimit: a defaulted limit is raised for a cap", resource: memory,
			ranges: []corev1.LimitRange{stored(ranged(memory, "", "", "", "", "256Mi"))},
			limits: keepLimit, usage: 100 * mi, capped: 256 * mi,
			wantRequest: "100Mi", wantLimit: "308Mi",
		},
		{
			name: "equalsToRequest: a request raised for a cap is capped at the max", resource: cpu,
			ranges:   []corev1.LimitRange{stored(ranged(cpu, "", "1", "", "", ""))},
			declared: declaring(cpu, "1", "1"), limits: equalsToRequest, usage: 0.7, capped: 1,
			wantRequest: "1", wantLimit: "1", wantRequestFacts: map[string]string{"max": "1"},
		},
		{
			name: "the node fit's floor above the max: the max wins", resource: cpu,
			ranges:   []corev1.LimitRange{stored(ranged(cpu, "", "2", "", "", ""))},
			requests: sustainv1alpha1.ResourceRequestsConfig{Headroom: ptr.To[int32](20)},
			limits:   equalsToRequest, usage: 6, nodes: largest("4", "8Gi"),
			wantRequest: "2", wantLimit: "2", wantRequestFacts: map[string]string{"max": "2"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			declared := corev1.Container{Name: "app", Resources: tc.declared}
			id := &inventory.Identity{Key: fitKey, Containers: []corev1.Container{declared}}
			values := []recommender.InputsOption{usageOf(tc.resource, tc.usage), cappedOf(tc.resource, tc.capped)}
			if tc.oom != nil {
				values = append(values, recommender.WithOOMKills(map[string]recommender.OOM{"app": *tc.oom}))
			}
			nodes := tc.nodes
			if nodes == nil {
				nodes = recommendertest.StaticCapacity{}
			}

			req, _ := assembleIn(t, nodes, boundedBy(tc.ranges...), sizingOf(tc.resource, tc.requests, tc.limits), id, values...)
			res := recommender.Compute(req)

			request, limit, limitRemoved, tr := recommendedOf(res.Recs["app"], res.Traces["app"], tc.resource)
			if tr == nil {
				t.Fatalf("no trace of %s: %+v", tc.resource, res)
			}
			wantQuantity(t, "request", request, tc.wantRequest)
			switch tc.wantLimit {
			case removed:
				if !limitRemoved || limit != nil {
					t.Errorf("limit = %v, removed %v; want it removed", limit, limitRemoved)
				}
			case "":
				if limitRemoved || limit != nil {
					t.Errorf("limit = %v, removed %v; want the container's own left", limit, limitRemoved)
				}
			default:
				wantQuantity(t, "limit", limit, tc.wantLimit)
				if limitRemoved {
					t.Error("the limit is removed, want it set")
				}
			}
			wantBoundStage(t, "request", tr.Request, tc.wantRequestFacts)
			wantBoundStage(t, "limit", tr.Limit, tc.wantLimitFacts)
			if n := len(tr.Request); tc.wantRequestFacts != nil && tr.Request[n-1].Stage != "limitRange" {
				t.Errorf("request stages = %v, want the limitRange stage last", stageNames(tr.Request))
			}
			wantAdmitted(t, tc.ranges, declared, res.Recs["app"])
		})
	}
}

// Whatever a namespace's LimitRanges ask, whatever the container declares,
// whatever its usage and whatever limit it was capped at, a pod the
// Recommendation of every limit strategy is injected into passes admission. A namespace is swept with one LimitRange,
// then with a second one defaulting other values, in every order the
// apiserver may list them: the order decides which defaults a container gets.
func TestLimitRange_EveryStrategyPassesAdmission(t *testing.T) {
	strategies := map[string]sustainv1alpha1.ResourceLimitsConfig{
		"keepLimit":             {KeepLimit: true},
		"noLimit":               {NoLimit: true},
		"equalsToRequest":       {EqualsToRequest: true},
		"requestsLimitsRatio":   {RequestsLimitsRatio: ptr.To(3.0)},
		"keepLimitRequestRatio": {KeepLimitRequestRatio: true},
	}
	resources := []struct {
		name                            corev1.ResourceName
		min, max, defaultRequest, limit string
		// The defaults of the namespace's second LimitRange.
		otherDefaultRequest, otherLimit string
		declared                        []corev1.ResourceRequirements
		usages                          []float64
		// The limits the container was capped at, zero for none.
		capped []float64
	}{
		{
			name: corev1.ResourceCPU, min: "200m", max: "2", defaultRequest: "300m", limit: "1",
			otherDefaultRequest: "250m", otherLimit: "1500m",
			declared: []corev1.ResourceRequirements{
				{},
				declaring(corev1.ResourceCPU, "100m", "500m"), declaring(corev1.ResourceCPU, "1", "3"),
				declaring(corev1.ResourceCPU, "500m", ""), declaring(corev1.ResourceCPU, "", "1"),
			},
			usages: []float64{0.05, 0.333, 1.2, 5},
			capped: []float64{0, 0.5, 3},
		},
		{
			name: corev1.ResourceMemory, min: "200Mi", max: "2Gi", defaultRequest: "300Mi", limit: "1Gi",
			otherDefaultRequest: "250Mi", otherLimit: "1500Mi",
			declared: []corev1.ResourceRequirements{
				{},
				declaring(corev1.ResourceMemory, "100Mi", "500Mi"), declaring(corev1.ResourceMemory, "1Gi", "3Gi"),
				declaring(corev1.ResourceMemory, "500Mi", ""), declaring(corev1.ResourceMemory, "", "1000M"),
			},
			usages: []float64{50 * mi, 333.3 * mi, 1200 * mi, 5000 * mi},
			capped: []float64{0, 500 * mi, 3072 * mi},
		},
	}
	optional := func(q string) []string { return []string{"", q} }

	combinations, refused := 0, 0
	for _, r := range resources {
		for _, minQ := range optional(r.min) {
			for _, maxQ := range optional(r.max) {
				for _, ratio := range []string{"", "1", "1500m", "4"} {
					for _, defaultRequest := range optional(r.defaultRequest) {
						for _, defaultLimit := range optional(r.limit) {
							for _, second := range []bool{false, true} {
								ranges := []corev1.LimitRange{stored(ranged(r.name, minQ, maxQ, ratio, defaultRequest, defaultLimit))}
								if second {
									ranges = append(ranges, stored(ranged(r.name, "", "", "", r.otherDefaultRequest, r.otherLimit)))
								}
								bounds := boundedBy(ranges...)
								for strategy, limits := range strategies {
									for _, resources := range r.declared {
										for _, usage := range r.usages {
											for _, capped := range r.capped {
												declared := corev1.Container{Name: "app", Resources: resources}
												id := &inventory.Identity{Key: fitKey, Containers: []corev1.Container{declared}}
												req, _ := assembleIn(t, recommendertest.StaticCapacity{}, bounds,
													sizingOf(r.name, sustainv1alpha1.ResourceRequestsConfig{}, limits), id,
													usageOf(r.name, usage), cappedOf(r.name, capped))

												rec := recommender.Compute(req).Recs["app"]

												combinations++
												if c, why := refusal(ranges, declared, rec); len(why) > 0 {
													refused++
													t.Errorf("%s of %s: min %q max %q ratio %q default request %q default limit %q, a second LimitRange %v, declaring %s, using %v, capped at %v: refused with %s: %v",
														strategy, r.name, minQ, maxQ, ratio, defaultRequest, defaultLimit, second,
														renderResources(resources), usage, capped, renderResources(c.Resources), why)
												}
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	t.Logf("%d combinations, %d refused", combinations, refused)
}

// A request a LimitRange set was set by no signal: the OOM floor it replaced
// is traced as not determining.
func TestLimitRange_TheRequestItSetsIsDeterminedByNoSignal(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: named("app")}
	spec := sizingOf(corev1.ResourceMemory, sustainv1alpha1.ResourceRequestsConfig{}, sustainv1alpha1.ResourceLimitsConfig{EqualsToRequest: true})
	values := []recommender.InputsOption{
		recommender.WithMemoryUsage(promclient.ContainerValues{"app": 64 * mi}),
		recommender.WithOOMKills(map[string]recommender.OOM{"app": {Kills: 1, LimitBytes: 512 * mi}}),
	}

	unbounded, _ := assembleIn(t, recommendertest.StaticCapacity{}, recommendertest.StaticBounds{}, spec, id, values...)
	if oom, ok := recommender.TracedOOMFloor(recommender.Compute(unbounded).Traces["app"]); !ok || !oom.Determined {
		t.Fatalf("OOM floor without a LimitRange = %+v (%v), want it to determine the request", oom, ok)
	}

	bounded, _ := assembleIn(t, recommendertest.StaticCapacity{},
		boundedBy(stored(ranged(corev1.ResourceMemory, "", "256Mi", "", "", ""))), spec, id, values...)
	res := recommender.Compute(bounded)

	wantQuantity(t, "memory request", res.Recs["app"].MemoryRequest, "256Mi")
	if oom, ok := recommender.TracedOOMFloor(res.Traces["app"]); !ok || oom.Determined {
		t.Errorf("OOM floor under a max = %+v (%v), want it traced and not determining", oom, ok)
	}
}

// The stage closes the request side, after the node fit, and runs on the
// limit side between the limit strategy and the guard.
func TestLimitRange_RunsAfterTheNodeFitAndBeforeTheGuard(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: []corev1.Container{{Name: "app", Resources: declaring(corev1.ResourceCPU, "1", "4")}}}
	spec := sizingOf(corev1.ResourceCPU,
		sustainv1alpha1.ResourceRequestsConfig{Headroom: ptr.To[int32](50)}, sustainv1alpha1.ResourceLimitsConfig{KeepLimit: true})
	bounds := boundedBy(stored(ranged(corev1.ResourceCPU, "3500m", "3800m", "", "", "")))

	req, _ := assembleIn(t, largest("3", "8Gi"), bounds, spec, id, recommender.WithCPUUsage(promclient.ContainerValues{"app": 2.5}))
	res := recommender.Compute(req)

	tr := res.Traces["app"].CPU
	if got, want := stageNames(tr.Request), []string{"percentile", "headroom", "clamp", "nodeFit", "limitRange"}; !slices.Equal(got, want) {
		t.Errorf("request stages = %v, want %v", got, want)
	}
	if got, want := stageNames(tr.Limit), []string{"keepLimit", "limitRange"}; !slices.Equal(got, want) {
		t.Errorf("limit stages = %v, want %v", got, want)
	}
	wantQuantity(t, "cpu request", res.Recs["app"].CPURequest, "3500m")
	wantQuantity(t, "cpu limit", res.Recs["app"].CPULimit, "3800m")
}

// A namespace whose LimitRanges cannot be read bounds nothing: its identities
// are recommended as without one.
func TestLimitRange_AFailedReadBoundsNothing(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: named("app")}
	spec := sizingOf(corev1.ResourceCPU, sustainv1alpha1.ResourceRequestsConfig{}, sustainv1alpha1.ResourceLimitsConfig{NoLimit: true})

	req, _ := assembleIn(t, recommendertest.StaticCapacity{}, recommendertest.StaticBounds{Err: errors.New("limitranges is forbidden")},
		spec, id, recommender.WithCPUUsage(promclient.ContainerValues{"app": 3}))
	res := recommender.Compute(req)

	rec, tr := res.Recs["app"], res.Traces["app"].CPU
	wantQuantity(t, "cpu request", rec.CPURequest, "3")
	if rec.CPULimit != nil || !rec.RemoveCPULimit {
		t.Errorf("cpu limit = %v, removed %v; want it removed", rec.CPULimit, rec.RemoveCPULimit)
	}
	wantBoundStage(t, "request", tr.Request, nil)
	wantBoundStage(t, "limit", tr.Limit, nil)
}

// namespaceBounds serves each namespace its bounds, fails the namespaces in
// failed and counts the reads each took.
type namespaceBounds struct {
	bounds map[string]limitrange.Bounds
	failed map[string]error

	mu    sync.Mutex
	reads map[string]int
}

func (n *namespaceBounds) ForNamespace(_ context.Context, namespace string) (limitrange.Bounds, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.reads == nil {
		n.reads = map[string]int{}
	}
	n.reads[namespace]++
	return n.bounds[namespace], n.failed[namespace]
}

// One Assemble reads each namespace once, however many identities live in it,
// bounds each identity by its own namespace's LimitRanges, and leaves only
// the identities of a namespace it could not read unbounded.
func TestLimitRange_EachNamespaceIsReadOnceAndBoundsItsOwnIdentities(t *testing.T) {
	capped := func(maxQ string) limitrange.Bounds {
		return limitrange.Of([]corev1.LimitRange{stored(ranged(corev1.ResourceCPU, "", maxQ, "", "", ""))})
	}
	bounds := &namespaceBounds{
		bounds: map[string]limitrange.Bounds{"small": capped("1"), "large": capped("2"), "broken": capped("1")},
		failed: map[string]error{"broken": errors.New("limitranges is forbidden")},
	}
	var ids []*inventory.Identity
	inputs := recommendertest.NewStaticInputs()
	for _, ns := range []string{"small", "large", "small", "broken", "broken", "free"} {
		key := promclient.WorkloadIdentity{Namespace: ns, OwnerKind: "Deployment", OwnerName: fmt.Sprintf("api-%d", len(ids))}
		ids = append(ids, &inventory.Identity{Key: key, Containers: named("app")})
		inputs.Set(key, recommender.WithCPUUsage(promclient.ContainerValues{"app": 3}))
	}

	assembled := recommender.Assemble(context.Background(), inputs, unscaled{}, recommendertest.StaticCapacity{}, bounds,
		func() time.Time { return fitInstant }, sustainv1alpha1.RightSizingSpec{}, ids)

	for i, want := range []string{"1", "2", "1", "3", "3", "3"} {
		if assembled[i].Err != nil {
			t.Fatalf("%+v: %v", ids[i].Key, assembled[i].Err)
		}
		wantQuantity(t, ids[i].Key.Namespace+"/"+ids[i].Key.OwnerName+" cpu request", recommender.Compute(assembled[i].Request).Recs["app"].CPURequest, want)
	}
	if want := map[string]int{"small": 1, "large": 1, "broken": 1, "free": 1}; !maps.Equal(bounds.reads, want) {
		t.Errorf("reads = %v, want one per namespace: %v", bounds.reads, want)
	}
}

// The containers the chain sizes are completed copies: the inventory's, which
// the informer cache shares, keep what they declare.
func TestLimitRange_NeverModifiesTheInventorysContainers(t *testing.T) {
	sidecar := corev1.Container{Name: "proxy", RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways)}
	id := &inventory.Identity{
		Key:            fitKey,
		Containers:     []corev1.Container{{Name: "app", Resources: declaring(corev1.ResourceCPU, "100m", "")}, {Name: "worker"}},
		InitContainers: []corev1.Container{sidecar},
	}
	before := []corev1.Container{*id.Containers[0].DeepCopy(), *id.Containers[1].DeepCopy(), *id.InitContainers[0].DeepCopy()}
	bounds := boundedBy(stored(corev1.LimitRangeItem{
		DefaultRequest: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
		Default:        corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("128Mi")},
	}))
	usage := recommender.WithCPUUsage(promclient.ContainerValues{"app": 2, "worker": 2, "proxy": 2})

	for _, excludeInit := range []bool{false, true} {
		spec := sustainv1alpha1.RightSizingSpec{ExcludeInitContainers: excludeInit}
		req, _ := assembleIn(t, largest("4", "8Gi"), bounds, spec, id, usage)
		res := recommender.Compute(req)

		wantQuantity(t, "app cpu limit, raised from the default it was sized with", res.Recs["app"].CPULimit, "2")
	}
	after := []corev1.Container{id.Containers[0], id.Containers[1], id.InitContainers[0]}
	if !equality.Semantic.DeepEqual(after, before) {
		t.Errorf("the inventory's containers = %+v, want them as declared: %+v", after, before)
	}
}

// A sidecar the Policy excludes counts in the node fit with the request the
// namespace defaults for it.
func TestLimitRange_AnExcludedSidecarCountsWithItsDefaultRequest(t *testing.T) {
	sidecar := corev1.Container{Name: "proxy", RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways)}
	id := &inventory.Identity{Key: fitKey, Containers: named("app"), InitContainers: []corev1.Container{sidecar}}
	spec := headroom(100)
	spec.ExcludeInitContainers = true
	bounds := boundedBy(stored(ranged(corev1.ResourceCPU, "", "", "", "1", "8")))

	req, _ := assembleIn(t, largest("4", "64Gi"), bounds, spec, id, recommender.WithCPUUsage(promclient.ContainerValues{"app": 2}))
	res := recommender.Compute(req)

	wantQuantity(t, "app beside the sidecar's default core", res.Recs["app"].CPURequest, "3")
}

// A history is bound by today's LimitRanges at every instant: they have no
// history, and the last instant computes what Compute does.
func TestLimitRange_AHistoryIsBoundByTodaysLimitRanges(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: named("app")}
	usage := func(cores float64) recommender.InputsOption {
		return recommender.WithCPUUsage(promclient.ContainerValues{"app": cores})
	}
	spec := sizingOf(corev1.ResourceCPU, sustainv1alpha1.ResourceRequestsConfig{}, sustainv1alpha1.ResourceLimitsConfig{RequestsLimitsRatio: ptr.To(3.0)})
	req, inputs := assembleIn(t, recommendertest.StaticCapacity{}, boundedBy(stored(ranged(corev1.ResourceCPU, "500m", "2", "2", "", ""))), spec, id, usage(3))
	earlier := fitInstant.Add(-time.Hour)
	inputs.SetHistory(fitKey, recommender.NewHistory([]recommender.HistoryPoint{
		{At: earlier, Inputs: recommender.NewInputs(usage(0.1))},
		{At: fitInstant, Inputs: recommender.NewInputs(usage(3))},
	}))

	got, err := recommender.ComputeRange(context.Background(), inputs, req, recommender.SpanOf(earlier, fitInstant, time.Hour))
	if err != nil {
		t.Fatalf("ComputeRange: %v", err)
	}

	cpu := got.Containers["app"][corev1.ResourceCPU]
	wantRequest := []promclient.TimeValue{{Timestamp: earlier, Value: 0.5}, {Timestamp: fitInstant, Value: 2}}
	wantLimit := []promclient.TimeValue{{Timestamp: earlier, Value: 1}, {Timestamp: fitInstant, Value: 2}}
	if !slices.Equal(cpu.Request, wantRequest) || !slices.Equal(cpu.Limit, wantLimit) {
		t.Errorf("request = %v, limit = %v; want %v and %v: the min then the max, the limit within the ratio and the max",
			cpu.Request, cpu.Limit, wantRequest, wantLimit)
	}
	rec := recommender.Compute(req).Recs["app"]
	wantQuantity(t, "cpu request now", rec.CPURequest, "2")
	wantQuantity(t, "cpu limit now", rec.CPULimit, "2")
}
