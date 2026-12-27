package recommender

import (
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/autoscaler"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

// surgeHolds configures both resources alike: a window and a surge hold.
func surgeHolds(window, hold string) sustainv1alpha1.ResourcesConfigs {
	rc := sustainv1alpha1.ResourceConfig{Window: window, Requests: sustainv1alpha1.ResourceRequestsConfig{SurgeHold: hold}}
	return sustainv1alpha1.ResourcesConfigs{CPU: rc, Memory: rc}
}

// Each surge signal reads the max of its own rule over the hold: the Policy's
// surgeHold, 24h when unset, never longer than its resource's window. It reads
// nothing when the hold is "0" or the request is kept, and its per-size rule
// over the same hold for a shard sized per node size.
func TestSurge_QueryReadsItsRuleOverTheHold(t *testing.T) {
	const sel = `{namespace="prod",owner_kind="Deployment",owner_name=~"payments\\.worker|api"}`
	const held, heldBySize = "k8s_sustain:workload_held_pod_cpu:cores", "k8s_sustain:workload_held_pod_cpu_by_node_size:cores"
	const working = "k8s_sustain:workload_max_pod_memory:bytes"
	kept := surgeHolds("", "")
	kept.CPU.Requests.KeepRequest = true
	cases := []struct {
		name        string
		signal      surge
		cfg         sustainv1alpha1.ResourcesConfigs
		perNodeSize bool
		want        string
	}{
		{"cpu defaults", cpuSurge, sustainv1alpha1.ResourcesConfigs{}, false, `max_over_time(` + held + sel + `[24h])`},
		{"memory defaults", memorySurge, sustainv1alpha1.ResourcesConfigs{}, false, `max_over_time(` + working + sel + `[24h])`},
		{"the hold set", cpuSurge, surgeHolds("", "90m"), false, `max_over_time(` + held + sel + `[90m])`},
		{"a hold longer than the window", cpuSurge, surgeHolds("2h", "3h"), false, `max_over_time(` + held + sel + `[2h])`},
		{"the default hold longer than the window", memorySurge, surgeHolds("10m", ""), false, `max_over_time(` + working + sel + `[10m])`},
		{"a window in days longer than the hold", cpuSurge, surgeHolds("7d", "36h"), false, `max_over_time(` + held + sel + `[36h])`},
		{"a hold of 0", cpuSurge, surgeHolds("", "0"), false, ""},
		{"a kept request", cpuSurge, kept, false, ""},
		{"the other resource's request kept", memorySurge, kept, false, `max_over_time(` + working + sel + `[24h])`},
		{
			"per node size", cpuSurge, surgeHolds("", "6h"), true,
			`max_over_time(` + held + sel + `[6h]) or max_over_time(` + heldBySize + sel + `[6h])`,
		},
		{"a hold of 0 per node size", cpuSurge, surgeHolds("", "0"), true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.signal.query(tc.cfg, dottedShard, tc.perNodeSize); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

// A container costs one sample per minute of the hold read, and nothing when
// the signal is off.
func TestSurge_ShardCostIsItsHoldInMinutes(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  sustainv1alpha1.ResourcesConfigs
		want int
	}{
		"the default hold":              {sustainv1alpha1.ResourcesConfigs{}, 24 * 60},
		"the hold set":                  {surgeHolds("", "30m"), 30},
		"a hold longer than the window": {surgeHolds("10m", ""), 10},
		"a hold of 0":                   {surgeHolds("", "0"), 0},
	} {
		if got := cpuSurge.samplesPerContainer(tc.cfg); got != tc.want {
			t.Errorf("%s costs %d, want %d", name, got, tc.want)
		}
	}
}

// A surge that cannot be read fails the identity: computed without it, every
// request it raised would fall for one pass.
func TestSurge_IsRequired(t *testing.T) {
	for _, s := range []surge{cpuSurge, memorySurge} {
		if !s.required() {
			t.Errorf("%s is best-effort, want required", s.name())
		}
	}
}

// Each surge signal keeps one value per container and empty values from no
// samples; its values name no container to recommend for and excuse no
// identity's age.
func TestSurge_CollectsOneValuePerContainer(t *testing.T) {
	samples := []promclient.ShardSample{
		{Container: "app", Value: 0.5},
		{Container: "sidecar", Value: 0.05},
	}

	got := cpuSurge.collect(samples)

	if want := (surgeValues{"app": 0.5, "sidecar": 0.05}); !reflect.DeepEqual(got, want) {
		t.Errorf("cpu = %v, want %v", got, want)
	}
	if len(got.observed()) != 0 || got.excusesAge() {
		t.Errorf("observed = %v, excuses age = %v, want neither", got.observed(), got.excusesAge())
	}
	if got := memorySurge.collect(nil); !reflect.DeepEqual(got, surgeValues{}) {
		t.Errorf("memory = %v, want empty after no samples", got)
	}
}

// A surge signal contributes the level of a container it has a sample for,
// which justifies no request on its own, and records it as the trace's surge
// stage at its resource's precision, with the hold it was read over and
// whether it set the request.
func TestSurge_StageAndTrace(t *testing.T) {
	in := NewInputs(
		WithCPUSurge(promclient.ContainerValues{"app": 0.1234}),
		WithMemorySurge(promclient.ContainerValues{"app": 100.7 * mib}),
	)

	for _, tc := range []struct {
		signal surge
		want   string
	}{
		{cpuSurge, "123400u"},
		{memorySurge, "105591603"},
	} {
		t.Run(tc.signal.name(), func(t *testing.T) {
			c, ok := tc.signal.contribute(stageFor(in, "app"))
			if !ok || c.anchors {
				t.Fatalf("contribution = %+v, %v, want a value that does not anchor", c, ok)
			}
			if _, ok := tc.signal.contribute(stageFor(in, "absent")); ok {
				t.Error("a container without samples contributed")
			}
			st := tc.signal.stage(stageFor(in, "app"), c.value, true)
			if st.Stage != "surge" || st.Removed {
				t.Errorf("stage = %+v, want a surge", st)
			}
			assertQty(t, "surge", st.Value, tc.want)
			assertFacts(t, st, map[string]string{"hold": "24h", "determined": "true"})

			capped := stageFor(in, "app")
			capped.config = sustainv1alpha1.ResourceConfig{Window: "10m"}
			assertFacts(t, tc.signal.stage(capped, c.value, false), map[string]string{"hold": "10m", "determined": "false"})
		})
	}
}

// The signal contributes nothing for a resource the identity's autoscaler
// targets on averageUtilization, nor when the Policy's settings turn it off,
// whatever its values hold.
func TestSurge_ContributesNothingUnderAnAutoscalerTargetOrWhenOff(t *testing.T) {
	in := NewInputs(WithCPUSurge(promclient.ContainerValues{"app": 0.5}))
	with := func(edit func(*stageContext)) stageContext {
		sc := stageFor(in, "app")
		edit(&sc)
		return sc
	}
	for name, tc := range map[string]struct {
		sc   stageContext
		want bool
	}{
		"no autoscaler target": {with(func(*stageContext) {}), true},
		"an autoscaler target": {with(func(sc *stageContext) { sc.autoscalerTarget = 70 }), false},
		"a hold of 0":          {with(func(sc *stageContext) { sc.config.Requests.SurgeHold = "0" }), false},
		"a kept request":       {with(func(sc *stageContext) { sc.config.Requests.KeepRequest = true }), false},
	} {
		if _, ok := cpuSurge.contribute(tc.sc); ok != tc.want {
			t.Errorf("%s: contributed = %v, want %v", name, ok, tc.want)
		}
	}
}

// surged is one container's usage percentile and surge, in cores.
func surged(percentile, surge float64) *WorkloadInputs {
	return NewInputs(
		WithCPUUsage(promclient.ContainerValues{"app": percentile}),
		WithCPUSurge(promclient.ContainerValues{"app": surge}),
	)
}

// The surge is a base signal next to the percentile: the higher of the two
// sets the request, a tie going to the percentile, and its stage shows
// whenever it contributed, saying whether it set the final request, which a
// min/max clamp replacing it does not.
func TestCompute_TheHigherOfThePercentileAndTheSurgeSetsTheRequest(t *testing.T) {
	headroom := sustainv1alpha1.ResourceRequestsConfig{Headroom: ptr.To[int32](10)}
	capped := sustainv1alpha1.ResourceRequestsConfig{Headroom: ptr.To[int32](10), MaxAllowed: qtyp("400m")}
	cases := []struct {
		name           string
		inputs         *WorkloadInputs
		requests       sustainv1alpha1.ResourceRequestsConfig
		wantRequest    string
		wantDetermined string
	}{
		{"a surge above the percentile", surged(0.2, 0.5), headroom, "550m", "true"},
		{"a surge below the percentile", surged(0.5, 0.2), headroom, "550m", "false"},
		{"a tie", surged(0.3, 0.3), headroom, "330m", "false"},
		{"a surge the max clamp replaces", surged(0.2, 0.5), capped, "400m", "false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, tr := computeApp(tc.inputs, sustainv1alpha1.ResourcesConfigs{CPU: sustainv1alpha1.ResourceConfig{Requests: tc.requests}})

			assertQty(t, "request", rec.CPURequest, tc.wantRequest)
			assertStages(t, "request", tr.CPU.Request, "percentile", "surge", "headroom", "clamp")
			assertFacts(t, tr.CPU.Request[1], map[string]string{"hold": "24h", "determined": tc.wantDetermined})
		})
	}
}

// A surge alone justifies no request: a container with no usage percentile
// stays without data, and a request the Policy keeps has no surge stage.
func TestCompute_ASurgeAloneJustifiesNoRequest(t *testing.T) {
	alone := NewInputs(
		WithCPUSurge(promclient.ContainerValues{"app": 0.5}),
		WithMemorySurge(promclient.ContainerValues{"app": 64 * mib}),
	)

	res := Compute(Request{containers: containers("app"), inputs: alone, since: old, now: now})

	if res.Outcome != NoData || len(res.Recs) != 0 {
		t.Errorf("outcome = %v, recs = %v, want NoData and none", res.Outcome, res.Recs)
	}
	if want := []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory}; !reflect.DeepEqual(res.WithoutData["app"], want) {
		t.Errorf("without data = %v, want %v", res.WithoutData["app"], want)
	}

	kept := sustainv1alpha1.ResourcesConfigs{CPU: sustainv1alpha1.ResourceConfig{Requests: sustainv1alpha1.ResourceRequestsConfig{KeepRequest: true}}}
	rec, tr := computeApp(NewInputs(
		WithCPUUsage(promclient.ContainerValues{"app": 0.2}),
		WithCPUSurge(promclient.ContainerValues{"app": 0.5}),
		WithMemoryUsage(promclient.ContainerValues{"app": 64 * mib}),
	), kept)
	if rec.CPURequest != nil || tr.CPU != nil {
		t.Errorf("cpu = %v, trace %+v, want neither: the Policy keeps the request", rec.CPURequest, tr.CPU)
	}
}

// A resource the identity's autoscaler scales on gets no surge, with or
// without coordination, and its other resource still does.
func TestCompute_AnAutoscaledResourceGetsNoSurge(t *testing.T) {
	inputs := NewInputs(
		WithCPUUsage(promclient.ContainerValues{"app": 0.2}),
		WithCPUSurge(promclient.ContainerValues{"app": 0.5}),
		WithMemoryUsage(promclient.ContainerValues{"app": 100 * mib}),
		WithMemorySurge(promclient.ContainerValues{"app": 200 * mib}),
	)
	for name, coordinated := range map[string]bool{"uncoordinated": false, "coordinated": true} {
		t.Run(name, func(t *testing.T) {
			res := Compute(Request{
				containers:   containers("app"),
				inputs:       inputs,
				coordination: sustainv1alpha1.AutoscalerCoordination{Enabled: coordinated},
				autoInfo:     autoscaler.Info{Kind: autoscaler.KindHPA, ConfiguredTargets: map[string]int32{autoscaler.ResourceCPU: 55}},
				now:          now,
			})

			rec, tr := res.Recs["app"], res.Traces["app"]
			if _, ok := stageNamed(tr.CPU.Request, "surge"); ok {
				t.Errorf("cpu stages = %+v, want no surge under the autoscaler's CPU target", tr.CPU.Request)
			}
			wantCPU := "200m"
			if coordinated {
				wantCPU = "400m"
			}
			assertQty(t, "cpu request", rec.CPURequest, wantCPU)
			assertQty(t, "memory request", rec.MemoryRequest, "200Mi")
			if st, ok := stageNamed(tr.Memory.Request, "surge"); !ok || st.Facts["determined"] != "true" {
				t.Errorf("memory stages = %+v, want a determining surge: the autoscaler has no memory target", tr.Memory.Request)
			}
		})
	}
}

// A history carries the surge as of each instant: the request rises at the
// instant the level is read and falls back in one step once the hold has
// passed.
func TestComputeRange_TheSurgeAsOfEachInstant(t *testing.T) {
	t0, t1, t2 := now.Add(-2*time.Hour), now.Add(-time.Hour), now
	h := NewHistory([]HistoryPoint{
		{At: t0, Inputs: surged(0.2, 0.2)},
		{At: t1, Inputs: surged(0.2, 0.5)},
		{At: t2, Inputs: surged(0.2, 0.1)},
	})

	got := computeRange(Request{containers: containers("app"), now: now}, h)

	want := []promclient.TimeValue{{Timestamp: t0, Value: 0.2}, {Timestamp: t1, Value: 0.5}, {Timestamp: t2, Value: 0.2}}
	if request := got.Containers["app"][corev1.ResourceCPU].Request; !reflect.DeepEqual(request, want) {
		t.Errorf("request = %+v, want %+v", request, want)
	}
}
