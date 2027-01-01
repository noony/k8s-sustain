package recommender

import (
	"reflect"
	"strconv"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/autoscaler"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

var (
	keptLimit       = sustainv1alpha1.ResourceLimitsConfig{KeepLimit: true}
	limitAtRequest  = sustainv1alpha1.ResourceLimitsConfig{EqualsToRequest: true}
	limitAtTwice    = sustainv1alpha1.ResourceLimitsConfig{RequestsLimitsRatio: ptr.To(2.0)}
	limitAtOwnRatio = sustainv1alpha1.ResourceLimitsConfig{KeepLimitRequestRatio: true}
)

// whenCapped configures both resources alike: a limit strategy and what a
// capped container gets.
func whenCapped(limits sustainv1alpha1.ResourceLimitsConfig, when sustainv1alpha1.WhenCapped) sustainv1alpha1.ResourcesConfigs {
	limits.WhenCapped = when
	rc := sustainv1alpha1.ResourceConfig{Limits: limits}
	return sustainv1alpha1.ResourcesConfigs{CPU: rc, Memory: rc}
}

// cpuCappedAt is the container app using usage cores at its percentile and
// capped at a CPU limit of at cores.
func cpuCappedAt(usage, at float64) *WorkloadInputs {
	return NewInputs(
		WithCPUUsage(promclient.ContainerValues{"app": usage}),
		WithCPUCapped(promclient.ContainerValues{"app": at}),
	)
}

// computeCapped computes the container app declaring requests and limits.
func computeCapped(c corev1.Container, in *WorkloadInputs, rs sustainv1alpha1.ResourcesConfigs) Result {
	return Compute(Request{containers: []corev1.Container{c}, inputs: in, resources: rs, now: now})
}

// Each capped signal reads its own 24h rule as an instant vector, with its
// per-size rule for a shard sized per node size, and nothing when the Policy
// ignores caps or keeps the request, which leaves the resource unsized.
func TestCapped_QueryReadsItsRuleAsAnInstantVector(t *testing.T) {
	const sel = `,namespace="prod",owner_kind="Deployment",owner_name=~"payments\\.worker|api"}`
	const cpu, cpuBySize = "k8s_sustain:container_cpu_capped_limit_24h:cores", "k8s_sustain:container_cpu_capped_limit_by_node_size_24h:cores"
	const memory, memoryBySize = "k8s_sustain:container_memory_capped_limit_24h:bytes", "k8s_sustain:container_memory_capped_limit_by_node_size_24h:bytes"
	kept := sustainv1alpha1.ResourcesConfigs{}
	kept.CPU.Requests.KeepRequest = true
	ignored := sustainv1alpha1.ResourcesConfigs{}
	ignored.Memory.Limits.WhenCapped = sustainv1alpha1.WhenCappedIgnore
	cases := []struct {
		name        string
		signal      capped
		cfg         sustainv1alpha1.ResourcesConfigs
		perNodeSize bool
		want        string
	}{
		{"cpu", cpuCapped, sustainv1alpha1.ResourcesConfigs{}, false, `{__name__=~"` + cpu + `"` + sel},
		{"memory", memoryCapped, sustainv1alpha1.ResourcesConfigs{}, false, `{__name__=~"` + memory + `"` + sel},
		{"raise set", cpuCapped, whenCapped(keptLimit, sustainv1alpha1.WhenCappedRaise), false, `{__name__=~"` + cpu + `"` + sel},
		{"cpu per node size", cpuCapped, sustainv1alpha1.ResourcesConfigs{}, true, `{__name__=~"` + cpu + `|` + cpuBySize + `"` + sel},
		{"memory per node size", memoryCapped, sustainv1alpha1.ResourcesConfigs{}, true, `{__name__=~"` + memory + `|` + memoryBySize + `"` + sel},
		{"caps ignored", memoryCapped, ignored, false, ""},
		{"caps ignored per node size", memoryCapped, ignored, true, ""},
		{"the other resource's caps ignored", cpuCapped, ignored, false, `{__name__=~"` + cpu + `"` + sel},
		{"a kept request", cpuCapped, kept, false, ""},
		{"the other resource's request kept", memoryCapped, kept, false, `{__name__=~"` + memory + `"` + sel},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.signal.query(tc.cfg, dottedShard, tc.perNodeSize); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

// A container costs one sample, and nothing when the signal is off.
func TestCapped_ShardCostIsOneSample(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  sustainv1alpha1.ResourcesConfigs
		want int
	}{
		"defaults":     {sustainv1alpha1.ResourcesConfigs{}, 1},
		"caps ignored": {whenCapped(keptLimit, sustainv1alpha1.WhenCappedIgnore), 0},
	} {
		if got := cpuCapped.samplesPerContainer(tc.cfg); got != tc.want {
			t.Errorf("%s costs %d, want %d", name, got, tc.want)
		}
	}
}

// The signal is best effort: an identity whose capped limits cannot be read
// is computed without them, and they name no container to recommend for and
// excuse no identity's age.
func TestCapped_IsBestEffort(t *testing.T) {
	for _, s := range []capped{cpuCapped, memoryCapped} {
		if s.required() {
			t.Errorf("%s is required, want best effort", s.name())
		}
	}
	v := cappedValues{"app": 1}
	if len(v.observed()) != 0 || v.excusesAge() {
		t.Errorf("observed = %v, excuses age = %v, want neither", v.observed(), v.excusesAge())
	}
}

// Each capped signal keeps the highest limit of each container among its own
// rules' samples, the per-size rule's reading as the rule's, and empty values
// from no samples. Another signal's samples and a limit of zero are left out.
func TestCapped_CollectsTheHighestLimitOfItsOwnRules(t *testing.T) {
	samples := []promclient.ShardSample{
		{Metric: promclient.MetricContainerCPUCappedLimit24hCores, Container: "app", Value: 1},
		{Metric: promclient.MetricContainerCPUCappedLimitByNodeSize24hCores, Container: "app", Value: 2},
		{Metric: promclient.MetricContainerCPUCappedLimit24hCores, Container: "sidecar", Value: 0.25},
		{Metric: promclient.MetricContainerCPUCappedLimit24hCores, Container: "idle", Value: 0},
		{Metric: promclient.MetricContainerMemoryCappedLimit24hBytes, Container: "app", Value: 256 * mib},
		{Metric: promclient.MetricContainerOOMLimit24hBytes, Container: "app", Value: 512 * mib},
	}

	if got, want := cpuCapped.collect(samples), (cappedValues{"app": 2, "sidecar": 0.25}); !reflect.DeepEqual(got, want) {
		t.Errorf("cpu = %v, want %v", got, want)
	}
	if got, want := memoryCapped.collect(samples), (cappedValues{"app": 256 * mib}); !reflect.DeepEqual(got, want) {
		t.Errorf("memory = %v, want %v", got, want)
	}
	if got := memoryCapped.collect(nil); !reflect.DeepEqual(got, cappedValues{}) {
		t.Errorf("memory = %v, want empty after no samples", got)
	}
}

// How a capped container's limit reaches 1.2 times the limit it was capped
// at depends on the Policy's limit strategy. A limit the container keeps is
// raised alone, the request left to usage. A limit derived from the request
// is raised through the request, floored at the target over the strategy's
// ratio. A container without a limit, declared or left by the Policy, gets
// nothing.
func TestCompute_ACappedContainersLimitIsRaisedAsItsStrategyLetsIt(t *testing.T) {
	declared := limited(
		corev1.ResourceList{corev1.ResourceCPU: qty("500m")},
		corev1.ResourceList{corev1.ResourceCPU: qty("1")},
	)
	onlyLimit := limited(nil, corev1.ResourceList{corev1.ResourceCPU: qty("1")})
	cases := []struct {
		name      string
		container corev1.Container
		limits    sustainv1alpha1.ResourceLimitsConfig
		usage     float64

		wantRequest string
		// wantLimit is the limit the Recommendation sets, empty when it
		// removes it.
		wantLimit string
		// wantSide is the side the capped stage ran on, empty for neither.
		wantSide string
		// wantStage is the capped stage's value.
		wantStage string
	}{
		{"keepLimit", declared, keptLimit, 0.7, "700m", "1200m", "limit", "1200m"},
		{"no strategy", declared, sustainv1alpha1.ResourceLimitsConfig{}, 0.7, "700m", "1200m", "limit", "1200m"},
		{"keepLimitRequestRatio with no ratio to keep", onlyLimit, limitAtOwnRatio, 0.7, "700m", "1200m", "limit", "1200m"},
		{"equalsToRequest", declared, limitAtRequest, 0.7, "1200m", "1200m", "request", "1200m"},
		{"requestsLimitsRatio", declared, limitAtTwice, 0.4, "600m", "1200m", "request", "600m"},
		{"keepLimitRequestRatio", declared, limitAtOwnRatio, 0.4, "600m", "1200m", "request", "600m"},
		{"a ratio whose request usage already holds", declared, limitAtTwice, 0.7, "700m", "1400m", "request", "600m"},
		{"noLimit", declared, sustainv1alpha1.ResourceLimitsConfig{NoLimit: true}, 0.7, "700m", "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := computeCapped(tc.container, cpuCappedAt(tc.usage, 1), whenCapped(tc.limits, ""))

			rec, tr := res.Recs["app"], res.Traces["app"].CPU
			assertQty(t, "request", rec.CPURequest, tc.wantRequest)
			if tc.wantLimit == "" {
				if rec.CPULimit != nil || !rec.RemoveCPULimit {
					t.Errorf("limit = %v, removed %v; want it removed", rec.CPULimit, rec.RemoveCPULimit)
				}
			} else {
				assertQty(t, "limit", rec.CPULimit, tc.wantLimit)
			}
			onRequest, ranOnRequest := stageNamed(tr.Request, "capped")
			onLimit, ranOnLimit := stageNamed(tr.Limit, "capped")
			switch tc.wantSide {
			case "request":
				if !ranOnRequest || ranOnLimit {
					t.Fatalf("stages = %+v, want capped on the request side alone", tr)
				}
				assertQty(t, "capped", onRequest.Value, tc.wantStage)
				assertFacts(t, onRequest, map[string]string{
					"cappedAtLimit": "1",
					"determined":    strconv.FormatBool(tc.wantStage == tc.wantRequest),
				})
			case "limit":
				if ranOnRequest || !ranOnLimit {
					t.Fatalf("stages = %+v, want capped on the limit side alone", tr)
				}
				assertQty(t, "capped", onLimit.Value, tc.wantStage)
				assertFacts(t, onLimit, map[string]string{"cappedAtLimit": "1"})
			default:
				if ranOnRequest || ranOnLimit {
					t.Errorf("stages = %+v, want no capped stage", tr)
				}
			}
		})
	}
}

// A limit the container keeps is raised with the request untouched, and its
// stage follows the strategy's on the limit side.
func TestCompute_AKeptLimitIsRaisedAndTheRequestLeftToUsage(t *testing.T) {
	c := limited(
		corev1.ResourceList{corev1.ResourceCPU: qty("500m"), corev1.ResourceMemory: qty("128Mi")},
		corev1.ResourceList{corev1.ResourceCPU: qty("1"), corev1.ResourceMemory: qty("256Mi")},
	)
	in := NewInputs(
		WithCPUUsage(promclient.ContainerValues{"app": 0.3}),
		WithCPUCapped(promclient.ContainerValues{"app": 1}),
		WithMemoryUsage(promclient.ContainerValues{"app": 100 * mib}),
		WithMemoryCapped(promclient.ContainerValues{"app": 256 * mib}),
	)

	res := computeCapped(c, in, whenCapped(keptLimit, ""))

	rec, tr := res.Recs["app"], res.Traces["app"]
	assertQty(t, "cpu request", rec.CPURequest, "300m")
	assertQty(t, "cpu limit", rec.CPULimit, "1200m")
	assertQty(t, "memory request", rec.MemoryRequest, "100Mi")
	// 256Mi x 1.2, rounded up to a whole MiB.
	assertQty(t, "memory limit", rec.MemoryLimit, "308Mi")
	assertStages(t, "cpu request", tr.CPU.Request, "percentile", "headroom", "clamp")
	assertStages(t, "cpu limit", tr.CPU.Limit, "keepLimit", "capped")
	assertStages(t, "memory limit", tr.Memory.Limit, "keepLimit", "capped")
	// The stage holds what it asked for, before the chain rounds it up.
	assertQty(t, "memory capped", tr.Memory.Limit[1].Value, "322122547")
	assertFacts(t, tr.Memory.Limit[1], map[string]string{"cappedAtLimit": "256Mi"})
}

// A limit the container already has above the target is left as it is: the
// stage shows what it asked for, and the Recommendation sets no limit.
func TestCompute_ALimitAlreadyAboveTheTargetIsLeft(t *testing.T) {
	c := limited(nil, corev1.ResourceList{corev1.ResourceCPU: qty("2")})

	res := computeCapped(c, cpuCappedAt(0.3, 1), whenCapped(keptLimit, ""))

	rec, tr := res.Recs["app"], res.Traces["app"]
	if rec.CPULimit != nil || rec.RemoveCPULimit {
		t.Errorf("limit = %v, removed %v; want the container's own left", rec.CPULimit, rec.RemoveCPULimit)
	}
	assertStages(t, "limit", tr.CPU.Limit, "keepLimit", "capped")
	assertQty(t, "capped", tr.CPU.Limit[1].Value, "1200m")
}

// The stage never contributes more than twice what it starts from, and says
// when that held it. A kept limit rises by 1.2 from each limit the container
// is capped at and stops at twice the limit it declares; a request stops at
// twice what the base signals set.
func TestCompute_ACappedRaiseStopsAtTheDouble(t *testing.T) {
	c := limited(
		corev1.ResourceList{corev1.ResourceCPU: qty("500m")},
		corev1.ResourceList{corev1.ResourceCPU: qty("1")},
	)
	for _, tc := range []struct {
		at        float64
		wantLimit string
		wantHeld  bool
	}{
		{1, "1200m", false},
		{1.2, "1440m", false},
		{1.44, "1728m", false},
		{1.728, "2", true},
		{2, "2", true},
		{8, "2", true},
	} {
		res := computeCapped(c, cpuCappedAt(0.3, tc.at), whenCapped(keptLimit, ""))

		assertQty(t, "request", res.Recs["app"].CPURequest, "300m")
		assertQty(t, "limit", res.Recs["app"].CPULimit, tc.wantLimit)
		st, _ := stageNamed(res.Traces["app"].CPU.Limit, "capped")
		if _, held := st.Facts["bounded"]; held != tc.wantHeld || (held && st.Facts["bounded"] != "ceiling") {
			t.Errorf("capped at %v: facts = %v, want held by the ceiling: %v", tc.at, st.Facts, tc.wantHeld)
		}
	}

	res := computeCapped(c, cpuCappedAt(0.4, 1), whenCapped(limitAtRequest, ""))

	assertQty(t, "request", res.Recs["app"].CPURequest, "800m")
	assertQty(t, "limit", res.Recs["app"].CPULimit, "800m")
	st, _ := stageNamed(res.Traces["app"].CPU.Request, "capped")
	assertFacts(t, st, map[string]string{"cappedAtLimit": "1", "bounded": "ceiling", "determined": "true"})
}

// A limit is a whole number of millicores, and so are 1.2 times it and twice
// it: float arithmetic must not carry either to the next millicore.
func TestCompute_ACappedRaiseIsExactToTheMillicore(t *testing.T) {
	for _, tc := range []struct{ declared, wantLimit string }{
		{"170m", "204m"},
		{"85m", "102m"},
		{"685m", "822m"},
		{"1370m", "1644m"},
	} {
		c := limited(nil, corev1.ResourceList{corev1.ResourceCPU: qty(tc.declared)})
		at := cpuResource.value(qty(tc.declared))

		res := computeCapped(c, cpuCappedAt(0.01, at), whenCapped(keptLimit, ""))

		assertQty(t, "limit of "+tc.declared, res.Recs["app"].CPULimit, tc.wantLimit)
	}
	for milli := int64(1); milli <= 4000; milli++ {
		c := limited(nil, corev1.ResourceList{corev1.ResourceCPU: *resource.NewMilliQuantity(milli, resource.DecimalSI)})

		res := computeCapped(c, cpuCappedAt(0.001, 64), whenCapped(keptLimit, ""))

		if got := res.Recs["app"].CPULimit; got == nil || got.MilliValue() != 2*milli {
			t.Fatalf("a limit of %dm capped far above it is raised to %v, want twice it", milli, got)
		}
	}
}

// A Policy that ignores caps gets no capped stage on either side, whatever
// the signal's values hold.
func TestCompute_APolicyIgnoringCapsRaisesNothing(t *testing.T) {
	c := limited(
		corev1.ResourceList{corev1.ResourceCPU: qty("500m")},
		corev1.ResourceList{corev1.ResourceCPU: qty("1")},
	)
	for name, limits := range map[string]sustainv1alpha1.ResourceLimitsConfig{"keepLimit": keptLimit, "equalsToRequest": limitAtRequest} {
		res := computeCapped(c, cpuCappedAt(0.7, 1), whenCapped(limits, sustainv1alpha1.WhenCappedIgnore))

		tr := res.Traces["app"].CPU
		_, onRequest := stageNamed(tr.Request, "capped")
		_, onLimit := stageNamed(tr.Limit, "capped")
		if onRequest || onLimit {
			t.Errorf("%s: stages = %+v, want no capped stage", name, tr)
		}
		assertQty(t, name+" request", res.Recs["app"].CPURequest, "700m")
	}
}

// On a resource the identity's autoscaler scales on, a cap raises no request:
// a higher request lowers the utilization the autoscaler reads. A limit the
// container keeps is still raised.
func TestCompute_AnAutoscaledResourcesCapRaisesTheLimitAlone(t *testing.T) {
	c := limited(
		corev1.ResourceList{corev1.ResourceCPU: qty("500m")},
		corev1.ResourceList{corev1.ResourceCPU: qty("1")},
	)
	scaled := autoscaler.Info{Kind: autoscaler.KindHPA, ConfiguredTargets: map[string]int32{autoscaler.ResourceCPU: 55}}
	compute := func(limits sustainv1alpha1.ResourceLimitsConfig) Result {
		return Compute(Request{
			containers: []corev1.Container{c}, inputs: cpuCappedAt(0.7, 1),
			resources: whenCapped(limits, ""), autoInfo: scaled, now: now,
		})
	}

	derived := compute(limitAtRequest)
	if _, ok := stageNamed(derived.Traces["app"].CPU.Request, "capped"); ok {
		t.Errorf("request stages = %+v, want no capped stage under the autoscaler's CPU target", derived.Traces["app"].CPU.Request)
	}
	assertQty(t, "request", derived.Recs["app"].CPURequest, "700m")

	kept := compute(keptLimit)
	assertQty(t, "request", kept.Recs["app"].CPURequest, "700m")
	assertQty(t, "limit", kept.Recs["app"].CPULimit, "1200m")
}

// A capped container that was also OOM-killed gets the higher of the two
// raises: both adjust the request under a derived limit, and under a kept
// limit the guard lifts the raised limit to a request the floor set above it.
func TestCompute_MemoryCappedAndOOMKilledTakesTheHigher(t *testing.T) {
	c := limited(
		corev1.ResourceList{corev1.ResourceMemory: qty("128Mi")},
		corev1.ResourceList{corev1.ResourceMemory: qty("256Mi")},
	)
	inputs := func(killedAt float64) *WorkloadInputs {
		return NewInputs(
			WithMemoryUsage(promclient.ContainerValues{"app": 200 * mib}),
			WithMemoryCapped(promclient.ContainerValues{"app": 256 * mib}),
			WithOOMKills(map[string]OOM{"app": {Kills: 1, LimitBytes: killedAt}}),
		)
	}
	cases := []struct {
		name     string
		limits   sustainv1alpha1.ResourceLimitsConfig
		killedAt float64

		wantRequest, wantLimit string
		// Whether each request stage determined the request; wantCapped is
		// empty where the cap raises the limit.
		wantCapped, wantOOM string
		wantRequestStages   []string
		wantLimitStages     []string
	}{
		{
			name: "a derived limit: the cap above the kill", limits: limitAtRequest, killedAt: 128 * mib,
			wantRequest: "308Mi", wantLimit: "308Mi", wantCapped: "true", wantOOM: "false",
			wantRequestStages: []string{"percentile", "oomFloor", "capped", "headroom", "clamp"},
			wantLimitStages:   []string{"equalsToRequest"},
		},
		{
			name: "a derived limit: the kill above the cap", limits: limitAtRequest, killedAt: 300 * mib,
			wantRequest: "360Mi", wantLimit: "360Mi", wantCapped: "false", wantOOM: "true",
			wantRequestStages: []string{"percentile", "oomFloor", "capped", "headroom", "clamp"},
			wantLimitStages:   []string{"equalsToRequest"},
		},
		{
			name: "a kept limit: the cap above the kill", limits: keptLimit, killedAt: 128 * mib,
			wantRequest: "200Mi", wantLimit: "308Mi", wantOOM: "false",
			wantRequestStages: []string{"percentile", "oomFloor", "headroom", "clamp"},
			wantLimitStages:   []string{"keepLimit", "capped"},
		},
		{
			name: "a kept limit: the kill above the cap", limits: keptLimit, killedAt: 512 * mib,
			wantRequest: "615Mi", wantLimit: "615Mi", wantOOM: "true",
			wantRequestStages: []string{"percentile", "oomFloor", "headroom", "clamp"},
			wantLimitStages:   []string{"keepLimit", "capped", "guard"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := computeCapped(c, inputs(tc.killedAt), whenCapped(tc.limits, ""))

			rec, tr := res.Recs["app"], res.Traces["app"].Memory
			assertQty(t, "request", rec.MemoryRequest, tc.wantRequest)
			assertQty(t, "limit", rec.MemoryLimit, tc.wantLimit)
			assertStages(t, "request", tr.Request, tc.wantRequestStages...)
			assertStages(t, "limit", tr.Limit, tc.wantLimitStages...)
			if oom, _ := stageNamed(tr.Request, "oomFloor"); oom.Facts["determined"] != tc.wantOOM {
				t.Errorf("oomFloor facts = %v, want determined %s", oom.Facts, tc.wantOOM)
			}
			if st, ok := stageNamed(tr.Request, "capped"); ok && st.Facts["determined"] != tc.wantCapped {
				t.Errorf("capped facts = %v, want determined %s", st.Facts, tc.wantCapped)
			}
		})
	}
}

// A cap alone justifies no request and excuses no identity's age: a container
// with no usage behind it stays without data, and a Too young identity stays
// too young.
func TestCompute_ACapAloneJustifiesNothing(t *testing.T) {
	c := limited(nil, corev1.ResourceList{corev1.ResourceCPU: qty("1"), corev1.ResourceMemory: qty("256Mi")})
	alone := NewInputs(
		WithCPUCapped(promclient.ContainerValues{"app": 1}),
		WithMemoryCapped(promclient.ContainerValues{"app": 256 * mib}),
	)

	res := Compute(Request{containers: []corev1.Container{c}, inputs: alone, resources: whenCapped(limitAtRequest, ""), since: old, now: now})

	if res.Outcome != NoData || len(res.Recs) != 0 {
		t.Errorf("outcome = %v, recs = %v, want NoData and none", res.Outcome, res.Recs)
	}

	young := Compute(Request{
		containers: []corev1.Container{c}, inputs: cpuCappedAt(0.7, 1),
		resources: whenCapped(keptLimit, ""), since: now.Add(-time.Minute), minAge: MinWorkloadAge, now: now,
	})
	if young.Outcome != TooYoung {
		t.Errorf("outcome = %v, want TooYoung: a cap excuses no identity's age", young.Outcome)
	}
}

// The stage's value yields to the node: a request raised for a cap is fitted
// under what the largest node holds, down to what the container was seen to
// use and no further.
func TestCapped_ContributionYieldsToTheNode(t *testing.T) {
	sc := stageFor(cpuCappedAt(0.7, 1), "app")
	sc.container = limited(nil, corev1.ResourceList{corev1.ResourceCPU: qty("1")})
	sc.config.Limits = limitAtRequest
	sc.start = ptr.To(0.7)

	ct, ok := cpuCapped.contribute(sc)

	if !ok || ct.anchors || !ct.yields || ct.value != 1.2 {
		t.Errorf("contribution = %+v (%v), want 1.2 cores that yield to the node and anchor nothing", ct, ok)
	}
	if got := heldOf([]contributed{{contribution: contribution{value: 0.7}}, {contribution: ct}}); got != 0.7 {
		t.Errorf("held = %v, want 0.7: the node fit's floor leaves the cap's raise out", got)
	}
	sc.start = nil
	if _, ok := cpuCapped.contribute(sc); ok {
		t.Error("a stage with nothing to start from contributed")
	}
}
