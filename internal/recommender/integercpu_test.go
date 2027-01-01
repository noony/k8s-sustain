package recommender_test

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/inventory"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/recommender/recommendertest"
)

// integerCPUStrategies are the CPU limit strategies a Policy may keep integer
// CPU with.
var integerCPUStrategies = map[string]sustainv1alpha1.ResourceLimitsConfig{
	"equalsToRequest":       {EqualsToRequest: true},
	"keepLimitRequestRatio": {KeepLimitRequestRatio: true},
}

// keepingIntegerCPU is a spec that keeps integer CPU, sizing CPU with
// requests and limits and memory with the same limit strategy.
func keepingIntegerCPU(requests sustainv1alpha1.ResourceRequestsConfig, limits sustainv1alpha1.ResourceLimitsConfig) sustainv1alpha1.RightSizingSpec {
	spec := sizingOf(corev1.ResourceCPU, requests, limits)
	spec.ResourcesConfigs.Memory.Limits = limits
	spec.KeepIntegerCPU = true
	return spec
}

// cores is a container named name declaring request and limit CPUs, either
// left out when empty.
func cores(name, request, limit string) corev1.Container {
	return corev1.Container{Name: name, Resources: declaring(corev1.ResourceCPU, request, limit)}
}

func integerCPUStage(tr sustainv1alpha1.ContainerTrace) (sustainv1alpha1.TraceStage, bool) {
	i := slices.IndexFunc(tr.CPU.Request, func(st sustainv1alpha1.TraceStage) bool { return st.Stage == "integerCPU" })
	if i < 0 {
		return sustainv1alpha1.TraceStage{}, false
	}
	return tr.CPU.Request[i], true
}

// A Policy keeping integer CPU rounds the CPU request of a container
// declaring integer CPU up to the next one, down where a bound stops it and
// the integer below still covers what the container uses, and leaves it as
// bounded where no integer CPU fits. The limit is the rounded
// request under both strategies the Policy may use, the stage closes the
// request side only when it had something to round, and a container of any
// other shape, or any container of a Policy that does not ask, is untouched.
func TestIntegerCPU_RoundsTheRequestOfAContainerDeclaringIntegerCPU(t *testing.T) {
	maxAllowed := func(q string) sustainv1alpha1.ResourceRequestsConfig {
		return sustainv1alpha1.ResourceRequestsConfig{MaxAllowed: ptr.To(resource.MustParse(q))}
	}
	// roomy adds 20% of headroom, which the stage may round away: the floor
	// stays at the usage.
	roomy := func(requests sustainv1alpha1.ResourceRequestsConfig) sustainv1alpha1.ResourceRequestsConfig {
		requests.Headroom = ptr.To[int32](20)
		return requests
	}
	cases := []struct {
		name     string
		declared corev1.Container
		requests sustainv1alpha1.ResourceRequestsConfig
		unset    bool
		nodes    recommender.Capacity
		ranges   []corev1.LimitRange
		usage    float64

		wantRequest string
		// wantLimit is the limit the Recommendation sets when it is not the
		// request.
		wantLimit string
		// wantFacts are the facts of the integerCPU stage, nil for no stage.
		wantFacts map[string]string
	}{
		{
			name: "rounded up to the CPUs it declares", declared: cores("app", "2", "2"), usage: 1.87,
			wantRequest: "2", wantFacts: map[string]string{"from": "1870m"},
		},
		{
			name: "rounded up past the CPUs it declares", declared: cores("app", "2", "2"), usage: 2.1,
			wantRequest: "3", wantFacts: map[string]string{"from": "2100m"},
		},
		{
			name: "never below one CPU", declared: cores("app", "2", "2"), usage: 0.3,
			wantRequest: "1", wantFacts: map[string]string{"from": "300m"},
		},
		{
			name: "an integer request is left alone", declared: cores("app", "4", "4"), usage: 2,
			wantRequest: "2",
		},
		{
			name: "rounded down under maxAllowed, into its headroom", declared: cores("app", "2", "2"), requests: roomy(maxAllowed("2500m")), usage: 1.9,
			wantRequest: "2", wantFacts: map[string]string{"from": "2280m", "bounded": "maxAllowed"},
		},
		{
			name: "never rounded down below its usage under maxAllowed", declared: cores("app", "2", "2"), requests: maxAllowed("2500m"), usage: 2.1,
			wantRequest: "2100m", wantFacts: map[string]string{"from": "2100m", "bounded": "maxAllowed"},
		},
		{
			name: "maxAllowed below one CPU: the request stands", declared: cores("app", "1", "1"), requests: maxAllowed("500m"), usage: 0.3,
			wantRequest: "300m", wantFacts: map[string]string{"from": "300m", "bounded": "maxAllowed"},
		},
		{
			name:     "no integer CPU between minAllowed and maxAllowed: the request stands",
			declared: cores("app", "2", "2"), usage: 1.7,
			requests: sustainv1alpha1.ResourceRequestsConfig{
				MinAllowed: ptr.To(resource.MustParse("1500m")), MaxAllowed: ptr.To(resource.MustParse("1900m")),
			},
			wantRequest: "1700m", wantFacts: map[string]string{"from": "1700m", "bounded": "maxAllowed"},
		},
		{
			name: "rounded down to fit the node, into its headroom", declared: cores("app", "2", "2"), requests: roomy(sustainv1alpha1.ResourceRequestsConfig{}),
			nodes: largest("2500m", "8Gi"), usage: 1.9,
			wantRequest: "2", wantFacts: map[string]string{"from": "2280m", "bounded": "capacity"},
		},
		{
			name: "never rounded down below its usage to fit the node", declared: cores("app", "2", "2"), nodes: largest("2500m", "8Gi"), usage: 2.1,
			wantRequest: "2100m", wantFacts: map[string]string{"from": "2100m", "bounded": "capacity"},
		},
		{
			name: "no node holds its usage: not fitted, rounded up", declared: cores("app", "4", "4"), nodes: largest("2200m", "8Gi"), usage: 3.3,
			wantRequest: "4", wantFacts: map[string]string{"from": "3300m"},
		},
		{
			name: "rounded up on a node that holds it", declared: cores("app", "2", "2"), nodes: largest("3", "8Gi"), usage: 2.1,
			wantRequest: "3", wantFacts: map[string]string{"from": "2100m"},
		},
		{
			name:     "rounded down under a LimitRange max, into its headroom",
			declared: cores("app", "2", "2"), requests: roomy(sustainv1alpha1.ResourceRequestsConfig{}),
			ranges: []corev1.LimitRange{stored(ranged(corev1.ResourceCPU, "", "2500m", "", "", ""))}, usage: 1.9,
			wantRequest: "2", wantFacts: map[string]string{"from": "2280m", "bounded": "limitRange"},
		},
		{
			name:     "never rounded down below its usage under a LimitRange max",
			declared: cores("app", "2", "2"), ranges: []corev1.LimitRange{stored(ranged(corev1.ResourceCPU, "", "2500m", "", "", ""))}, usage: 2.1,
			wantRequest: "2100m", wantFacts: map[string]string{"from": "2100m", "bounded": "limitRange"},
		},
		{
			name:     "a LimitRange max below its usage: the capped request stands",
			declared: cores("app", "4", "4"), ranges: []corev1.LimitRange{stored(ranged(corev1.ResourceCPU, "", "3500m", "", "", ""))}, usage: 3.7,
			wantRequest: "3500m", wantFacts: map[string]string{"from": "3500m", "bounded": "limitRange"},
		},
		{
			name:     "the lowest bound is the one named",
			declared: cores("app", "2", "2"), requests: roomy(maxAllowed("3500m")), nodes: largest("2800m", "8Gi"),
			ranges: []corev1.LimitRange{stored(ranged(corev1.ResourceCPU, "", "2900m", "", "", ""))}, usage: 1.9,
			wantRequest: "2", wantFacts: map[string]string{"from": "2280m", "bounded": "capacity"},
		},
		{
			name:     "no integer CPU between a LimitRange's min and max: the request stands",
			declared: cores("app", "2", "2"), ranges: []corev1.LimitRange{stored(ranged(corev1.ResourceCPU, "1500m", "1900m", "", "", ""))}, usage: 1.7,
			wantRequest: "1700m", wantFacts: map[string]string{"from": "1700m", "bounded": "limitRange"},
		},
		{
			name:     "a container the namespace defaults integer CPU for qualifies",
			declared: cores("app", "", ""), ranges: []corev1.LimitRange{stored(ranged(corev1.ResourceCPU, "", "", "", "2", "2"))}, usage: 0.3,
			wantRequest: "1", wantFacts: map[string]string{"from": "300m"},
		},
		{
			name: "a request below its limit is not rounded", declared: cores("app", "1", "2"), usage: 0.9,
			wantRequest: "900m", wantLimit: "1800m",
		},
		{
			name: "a fractional request is not rounded", declared: cores("app", "1500m", "1500m"), usage: 1.87,
			wantRequest: "1870m",
		},
		{
			name: "a container without a limit is not rounded", declared: cores("app", "2", ""), usage: 1.87,
			wantRequest: "1870m",
		},
		{
			name: "a Policy that does not ask rounds nothing", declared: cores("app", "2", "2"), unset: true, usage: 1.87,
			wantRequest: "1870m",
		},
	}
	for _, tc := range cases {
		for strategy, limits := range integerCPUStrategies {
			t.Run(tc.name+"/"+strategy, func(t *testing.T) {
				spec := keepingIntegerCPU(tc.requests, limits)
				spec.KeepIntegerCPU = !tc.unset
				nodes := tc.nodes
				if nodes == nil {
					nodes = recommendertest.StaticCapacity{}
				}
				id := &inventory.Identity{Key: fitKey, Containers: []corev1.Container{tc.declared}}

				req, _ := assembleIn(t, nodes, boundedBy(tc.ranges...), spec, id, recommender.WithCPUUsage(promclient.ContainerValues{"app": tc.usage}))
				res := recommender.Compute(req)

				rec, tr := res.Recs["app"], res.Traces["app"]
				wantQuantity(t, "cpu request", rec.CPURequest, tc.wantRequest)
				switch {
				case tc.wantLimit != "" && strategy == "keepLimitRequestRatio":
					wantQuantity(t, "cpu limit", rec.CPULimit, tc.wantLimit)
				case tc.declared.Resources.Limits == nil && tc.ranges == nil && strategy == "keepLimitRequestRatio":
					if rec.CPULimit != nil {
						t.Errorf("cpu limit = %v, want none: the container has no ratio to keep", rec.CPULimit)
					}
				default:
					wantQuantity(t, "cpu limit", rec.CPULimit, tc.wantRequest)
				}
				st, ok := integerCPUStage(tr)
				switch {
				case tc.wantFacts == nil && ok:
					t.Errorf("cpu request stages = %v with facts %v, want no integerCPU stage", stageNames(tr.CPU.Request), st.Facts)
				case tc.wantFacts != nil && !ok:
					t.Errorf("cpu request stages = %v, want an integerCPU stage with %v", stageNames(tr.CPU.Request), tc.wantFacts)
				case tc.wantFacts != nil:
					if !maps.Equal(st.Facts, tc.wantFacts) {
						t.Errorf("integerCPU facts = %v, want %v", st.Facts, tc.wantFacts)
					}
					wantQuantity(t, "integerCPU stage", st.Value, tc.wantRequest)
					if last := tr.CPU.Request[len(tr.CPU.Request)-1]; last.Stage != "integerCPU" {
						t.Errorf("cpu request stages = %v, want the integerCPU stage last", stageNames(tr.CPU.Request))
					}
				}
				wantAdmitted(t, tc.ranges, tc.declared, rec)
			})
		}
	}
}

// Memory is not rounded: the same container's memory request is what its
// usage reads.
func TestIntegerCPU_LeavesMemoryAlone(t *testing.T) {
	declared := cores("app", "2", "2")
	declared.Resources.Requests[corev1.ResourceMemory] = resource.MustParse("1Gi")
	declared.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("1Gi")
	id := &inventory.Identity{Key: fitKey, Containers: []corev1.Container{declared}}
	spec := keepingIntegerCPU(sustainv1alpha1.ResourceRequestsConfig{}, sustainv1alpha1.ResourceLimitsConfig{KeepLimitRequestRatio: true})

	res := computeOn(t, recommendertest.StaticCapacity{}, spec, id,
		recommender.WithCPUUsage(promclient.ContainerValues{"app": 1.87}),
		recommender.WithMemoryUsage(promclient.ContainerValues{"app": 300.5 * mi}))

	rec := res.Recs["app"]
	wantQuantity(t, "cpu request", rec.CPURequest, "2")
	wantQuantity(t, "cpu limit", rec.CPULimit, "2")
	wantQuantity(t, "memory request", rec.MemoryRequest, "301Mi")
	wantQuantity(t, "memory limit", rec.MemoryLimit, "301Mi")
	if got := stageNames(res.Traces["app"].Memory.Request); slices.Contains(got, "integerCPU") {
		t.Errorf("memory request stages = %v, want no integerCPU stage", got)
	}
}

// The node bounds the pod, not the container: containers running together are
// rounded in order, each within what the others leave of the node, and a
// classic init container, which runs alone, within the node itself. A
// container the node has no room to round up, and whose usage the integer
// below does not cover, keeps its request. The stage follows the node fit and
// the LimitRange.
func TestIntegerCPU_RoundsWithinWhatThePodsOtherContainersLeave(t *testing.T) {
	id := &inventory.Identity{
		Key:            fitKey,
		Containers:     []corev1.Container{cores("app", "2", "2"), cores("worker", "2", "2"), cores("agent", "500m", "")},
		InitContainers: []corev1.Container{cores("migrate", "1", "1")},
	}
	spec := keepingIntegerCPU(sustainv1alpha1.ResourceRequestsConfig{}, sustainv1alpha1.ResourceLimitsConfig{EqualsToRequest: true})
	usage := recommender.WithCPUUsage(promclient.ContainerValues{"app": 2.1, "worker": 1.2, "agent": 0.5, "migrate": 3.5})

	res := computeOn(t, largest("5500m", "64Gi"), spec, id, usage)

	wantQuantity(t, "app", res.Recs["app"].CPURequest, "3")
	wantQuantity(t, "worker, in the 2 cores app and agent leave", res.Recs["worker"].CPURequest, "2")
	wantQuantity(t, "agent, which declares no integer CPU", res.Recs["agent"].CPURequest, "500m")
	wantQuantity(t, "migrate, alone on the node", res.Recs["migrate"].CPURequest, "4")

	res = computeOn(t, largest("5", "64Gi"), spec, id, usage)

	wantQuantity(t, "app, in the 3300m worker and agent leave", res.Recs["app"].CPURequest, "3")
	wantQuantity(t, "worker, in the 1500m app and agent now leave", res.Recs["worker"].CPURequest, "1200m")
	if st, ok := integerCPUStage(res.Traces["worker"]); !ok || !maps.Equal(st.Facts, map[string]string{"from": "1200m", "bounded": "capacity"}) {
		t.Errorf("worker integerCPU stage = %+v (%v), want it bounded by the capacity", st, ok)
	}
	wantQuantity(t, "migrate, alone on the smaller node", res.Recs["migrate"].CPURequest, "4")

	alone := &inventory.Identity{Key: fitKey, InitContainers: id.InitContainers}
	spec.ResourcesConfigs.CPU.Requests.Headroom = ptr.To[int32](10)
	bounds := boundedBy(stored(ranged(corev1.ResourceCPU, "", "3500m", "", "", "")))
	req, _ := assembleIn(t, largest("3200m", "64Gi"), bounds, spec, alone, recommender.WithCPUUsage(promclient.ContainerValues{"migrate": 3}))
	res = recommender.Compute(req)

	wantQuantity(t, "migrate, fitted then rounded", res.Recs["migrate"].CPURequest, "3")
	if got, want := stageNames(res.Traces["migrate"].CPU.Request), []string{"percentile", "headroom", "clamp", "nodeFit", "integerCPU"}; !slices.Equal(got, want) {
		t.Errorf("request stages = %v, want %v", got, want)
	}

	spec.ResourcesConfigs.CPU.Requests.Headroom = ptr.To[int32](20)
	req, _ = assembleIn(t, largest("8", "64Gi"), bounds, spec, alone, recommender.WithCPUUsage(promclient.ContainerValues{"migrate": 3}))
	res = recommender.Compute(req)

	wantQuantity(t, "migrate, capped then rounded", res.Recs["migrate"].CPURequest, "3")
	if got, want := stageNames(res.Traces["migrate"].CPU.Request), []string{"percentile", "headroom", "clamp", "limitRange", "integerCPU"}; !slices.Equal(got, want) {
		t.Errorf("request stages = %v, want %v", got, want)
	}
}

// Two containers a node cannot hold both rounded up: the first keeps the
// request its usage reads rather than an integer below it, and the second
// rounds up in the room that leaves.
func TestIntegerCPU_NeverRoundsBelowWhatTheContainerUses(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: []corev1.Container{cores("app", "2", "2"), cores("worker", "2", "2")}}
	spec := keepingIntegerCPU(sustainv1alpha1.ResourceRequestsConfig{}, sustainv1alpha1.ResourceLimitsConfig{EqualsToRequest: true})

	res := computeOn(t, largest("3500m", "64Gi"), spec, id, recommender.WithCPUUsage(promclient.ContainerValues{"app": 1.1, "worker": 1.6}))

	wantQuantity(t, "app", res.Recs["app"].CPURequest, "1100m")
	wantQuantity(t, "app limit", res.Recs["app"].CPULimit, "1100m")
	if st, ok := integerCPUStage(res.Traces["app"]); !ok || !maps.Equal(st.Facts, map[string]string{"from": "1100m", "bounded": "capacity"}) {
		t.Errorf("app integerCPU stage = %+v (%v), want it left as it was, bounded by the capacity", st, ok)
	}
	wantQuantity(t, "worker", res.Recs["worker"].CPURequest, "2")
}

// A request raised for a cap is rounded like any other: a container declaring
// 2 CPUs and capped at them goes to 3, under both strategies the Policy may
// use, and the limit follows.
func TestIntegerCPU_ARequestRaisedForACapIsRounded(t *testing.T) {
	for name, limits := range integerCPUStrategies {
		t.Run(name, func(t *testing.T) {
			id := &inventory.Identity{Key: fitKey, Containers: []corev1.Container{cores("app", "2", "2")}}

			res := computeOn(t, largest("16", "64Gi"), keepingIntegerCPU(sustainv1alpha1.ResourceRequestsConfig{}, limits), id,
				recommender.WithCPUUsage(promclient.ContainerValues{"app": 1.9}),
				recommender.WithCPUCapped(promclient.ContainerValues{"app": 2}))

			wantQuantity(t, "request", res.Recs["app"].CPURequest, "3")
			wantQuantity(t, "limit", res.Recs["app"].CPULimit, "3")
			if st, ok := integerCPUStage(res.Traces["app"]); !ok || !maps.Equal(st.Facts, map[string]string{"from": "2400m"}) {
				t.Errorf("integerCPU stage = %+v (%v), want it to round the 2400m the cap asked for", st, ok)
			}
		})
	}
}

// A request raised for a cap yields to the node: where no node holds the
// raise, the pod is fitted to the largest one, down to what its container was
// seen to use and no further, instead of being left above every node.
func TestNodeFit_ARequestRaisedForACapYieldsToTheNode(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: []corev1.Container{cores("app", "4", "4")}}
	spec := sizingOf(corev1.ResourceCPU, sustainv1alpha1.ResourceRequestsConfig{}, sustainv1alpha1.ResourceLimitsConfig{EqualsToRequest: true})
	values := []recommender.InputsOption{
		recommender.WithCPUUsage(promclient.ContainerValues{"app": 3}),
		recommender.WithCPUCapped(promclient.ContainerValues{"app": 4}),
	}

	roomy := computeOn(t, largest("16", "64Gi"), spec, id, values...)
	wantQuantity(t, "request on a node that holds the raise", roomy.Recs["app"].CPURequest, "4800m")

	tight := computeOn(t, largest("4500m", "64Gi"), spec, id, values...)
	wantQuantity(t, "request on a node short of the raise", tight.Recs["app"].CPURequest, "4500m")
	wantQuantity(t, "limit", tight.Recs["app"].CPULimit, "4500m")

	short := computeOn(t, largest("2", "64Gi"), spec, id, values...)
	wantQuantity(t, "request on a node short of the usage", short.Recs["app"].CPURequest, "4800m")
}

// Of the nodes that hold the pod, the one with room for the rounding is the
// one it is fitted to: a node short of CPU and rich in memory does not keep a
// container from its integer CPU while another node holds it rounded.
func TestIntegerCPU_TheNodeIsPickedForTheRoundedRequest(t *testing.T) {
	declared := cores("app", "2", "2")
	declared.Resources.Requests[corev1.ResourceMemory] = resource.MustParse("1Gi")
	declared.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("1Gi")
	id := &inventory.Identity{Key: fitKey, Containers: []corev1.Container{declared}}
	spec := keepingIntegerCPU(sustainv1alpha1.ResourceRequestsConfig{}, sustainv1alpha1.ResourceLimitsConfig{EqualsToRequest: true})
	usage := []recommender.InputsOption{
		recommender.WithCPUUsage(promclient.ContainerValues{"app": 1.2}),
		recommender.WithMemoryUsage(promclient.ContainerValues{"app": 1024 * mi}),
	}

	res := computeOn(t, offering(offer("4", "2Gi"), offer("1500m", "64Gi")), spec, id, usage...)

	wantQuantity(t, "cpu request", res.Recs["app"].CPURequest, "2")
	wantQuantity(t, "memory request", res.Recs["app"].MemoryRequest, "1Gi")
	if st, ok := integerCPUStage(res.Traces["app"]); !ok || !maps.Equal(st.Facts, map[string]string{"from": "1200m"}) {
		t.Errorf("integerCPU stage = %+v (%v), want it rounded up, unbounded", st, ok)
	}
	wantNoFit(t, res)

	res = computeOn(t, offering(offer("1800m", "2Gi"), offer("1500m", "64Gi")), spec, id, usage...)

	wantQuantity(t, "cpu request no node holds rounded", res.Recs["app"].CPURequest, "1200m")
	if st, ok := integerCPUStage(res.Traces["app"]); !ok || !maps.Equal(st.Facts, map[string]string{"from": "1200m", "bounded": "capacity"}) {
		t.Errorf("integerCPU stage = %+v (%v), want it left as it was, bounded by the capacity", st, ok)
	}
}

// Whatever a namespace's LimitRanges ask and whatever the usage, a pod whose
// container declares integer CPU passes admission with the rounded
// Recommendation injected, its limit equal to its request, and its request is
// an integer wherever the namespace admits an integer CPU.
func TestIntegerCPU_ARoundedRecommendationPassesAdmission(t *testing.T) {
	const cpu = corev1.ResourceCPU
	optional := func(q string) []string { return []string{"", q} }
	combinations := 0
	for _, minQ := range []string{"", "200m", "1500m"} {
		for _, maxQ := range []string{"", "1900m", "2", "2500m"} {
			for _, ratio := range []string{"", "1", "1500m"} {
				for _, defaults := range optional("1") {
					for _, second := range []bool{false, true} {
						ranges := []corev1.LimitRange{stored(ranged(cpu, minQ, maxQ, ratio, defaults, defaults))}
						if second {
							ranges = append(ranges, stored(ranged(cpu, "", "", "", "250m", "1500m")))
						}
						bounds := boundedBy(ranges...)
						for strategy, limits := range integerCPUStrategies {
							for _, declared := range []corev1.Container{cores("app", "", ""), cores("app", "1", "1"), cores("app", "2", "2"), cores("app", "4", "4")} {
								for _, usage := range []float64{0.05, 0.333, 1.2, 1.7, 2.1, 5} {
									id := &inventory.Identity{Key: fitKey, Containers: []corev1.Container{declared}}
									req, _ := assembleIn(t, recommendertest.StaticCapacity{}, bounds,
										keepingIntegerCPU(sustainv1alpha1.ResourceRequestsConfig{}, limits), id, recommender.WithCPUUsage(promclient.ContainerValues{"app": usage}))

									res := recommender.Compute(req)

									combinations++
									rec := res.Recs["app"]
									describe := func() string {
										return strategy + ": min " + minQ + " max " + maxQ + " ratio " + ratio + " defaults " + defaults +
											", declaring " + renderResources(declared.Resources)
									}
									if c, why := refusal(ranges, declared, rec); len(why) > 0 {
										t.Errorf("%s, a second LimitRange %v, using %v: refused with %s: %v", describe(), second, usage, renderResources(c.Resources), why)
									}
									if declared.Resources.Requests == nil {
										continue
									}
									if rec.CPULimit == nil || rec.CPULimit.Cmp(*rec.CPURequest) != 0 {
										t.Errorf("%s, using %v: limit %v, want the request %v", describe(), usage, rec.CPULimit, rec.CPURequest)
									}
									st, _ := integerCPUStage(res.Traces["app"])
									if integer := rec.CPURequest.MilliValue()%1000 == 0; !integer && st.Facts["bounded"] == "" {
										t.Errorf("%s, using %v: request %v is not an integer and no bound is recorded: %v", describe(), usage, rec.CPURequest, st.Facts)
									}
								}
							}
						}
					}
				}
			}
		}
	}
	t.Logf("%d combinations", combinations)
}

// A history is rounded at every instant, as the Recommendation is.
func TestIntegerCPU_AHistoryIsRounded(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: []corev1.Container{cores("app", "2", "2")}}
	usage := func(v float64) recommender.InputsOption {
		return recommender.WithCPUUsage(promclient.ContainerValues{"app": v})
	}
	spec := keepingIntegerCPU(sustainv1alpha1.ResourceRequestsConfig{}, sustainv1alpha1.ResourceLimitsConfig{EqualsToRequest: true})
	req, inputs := assembleOn(t, recommendertest.StaticCapacity{}, spec, id, usage(2.1))
	earlier := fitInstant.Add(-time.Hour)
	inputs.SetHistory(fitKey, recommender.NewHistory([]recommender.HistoryPoint{
		{At: earlier, Inputs: recommender.NewInputs(usage(0.4))},
		{At: fitInstant, Inputs: recommender.NewInputs(usage(2.1))},
	}))

	got, err := recommender.ComputeRange(context.Background(), inputs, req, recommender.SpanOf(earlier, fitInstant, time.Hour))
	if err != nil {
		t.Fatalf("ComputeRange: %v", err)
	}

	cpu := got.Containers["app"][corev1.ResourceCPU]
	want := []promclient.TimeValue{{Timestamp: earlier, Value: 1}, {Timestamp: fitInstant, Value: 3}}
	if !slices.Equal(cpu.Request, want) || !slices.Equal(cpu.Limit, want) {
		t.Errorf("request = %v, limit = %v; want both %v", cpu.Request, cpu.Limit, want)
	}
}
