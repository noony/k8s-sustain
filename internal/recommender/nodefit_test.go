package recommender_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/autoscaler"
	"github.com/noony/k8s-sustain/internal/capacity"
	"github.com/noony/k8s-sustain/internal/inventory"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/recommender/recommendertest"
)

const mi = float64(1 << 20)

var fitInstant = time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)

var fitKey = promclient.WorkloadIdentity{Namespace: "prod", OwnerKind: "Deployment", OwnerName: "api"}

// unscaled is a recommender.Autoscalers under which nothing is autoscaled.
type unscaled struct{}

func (unscaled) ForIdentity(context.Context, string, string, []string) (autoscaler.Group, error) {
	return autoscaler.Group{Info: autoscaler.Info{Kind: autoscaler.KindNone}}, nil
}

// largest is a cluster whose largest node holds cpu and memory.
func largest(cpu, memory string) recommendertest.StaticCapacity {
	return recommendertest.StaticCapacity{Capacity: capacity.Largest{
		corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory),
	}}
}

func named(names ...string) []corev1.Container {
	out := make([]corev1.Container, 0, len(names))
	for _, n := range names {
		out = append(out, corev1.Container{Name: n})
	}
	return out
}

// headroom is a spec adding pct percent of headroom to both resources and
// setting each limit to its request.
func headroom(pct int32) sustainv1alpha1.RightSizingSpec {
	rc := sustainv1alpha1.ResourceConfig{
		Requests: sustainv1alpha1.ResourceRequestsConfig{Headroom: ptr.To(pct)},
		Limits:   sustainv1alpha1.ResourceLimitsConfig{EqualsToRequest: true},
	}
	return sustainv1alpha1.RightSizingSpec{ResourcesConfigs: sustainv1alpha1.ResourcesConfigs{CPU: rc, Memory: rc}}
}

// assembleOn is the Request spec makes of id from values on a cluster holding
// nodes and no LimitRange.
func assembleOn(t *testing.T, nodes recommender.Capacity, spec sustainv1alpha1.RightSizingSpec, id *inventory.Identity, values ...recommender.InputsOption) (recommender.Request, *recommendertest.StaticInputs) {
	t.Helper()
	return assembleIn(t, nodes, recommendertest.StaticBounds{}, spec, id, values...)
}

// assembleIn is the Request spec makes of id from values on a cluster holding
// nodes, whose namespaces are bounded by bounds.
func assembleIn(t *testing.T, nodes recommender.Capacity, bounds recommender.Bounds, spec sustainv1alpha1.RightSizingSpec, id *inventory.Identity, values ...recommender.InputsOption) (recommender.Request, *recommendertest.StaticInputs) {
	t.Helper()
	inputs := recommendertest.NewStaticInputs().Set(id.Key, values...)
	a := recommender.Assemble(context.Background(), inputs, unscaled{}, nodes, bounds, func() time.Time { return fitInstant }, spec, []*inventory.Identity{id})[0]
	if a.Err != nil {
		t.Fatalf("assemble: %v", a.Err)
	}
	return a.Request, inputs
}

func computeOn(t *testing.T, nodes recommender.Capacity, spec sustainv1alpha1.RightSizingSpec, id *inventory.Identity, values ...recommender.InputsOption) recommender.Result {
	t.Helper()
	req, _ := assembleOn(t, nodes, spec, id, values...)
	return recommender.Compute(req)
}

func stageNames(stages []sustainv1alpha1.TraceStage) []string {
	out := make([]string, len(stages))
	for i, st := range stages {
		out[i] = st.Stage
	}
	return out
}

func wantQuantity(t *testing.T, what string, got *resource.Quantity, want string) {
	t.Helper()
	if got == nil || got.Cmp(resource.MustParse(want)) != 0 {
		t.Errorf("%s = %v, want %s", what, got, want)
	}
}

// wantNoFit fails when any container's trace holds a node fit stage.
func wantNoFit(t *testing.T, res recommender.Result) {
	t.Helper()
	for name, tr := range res.Traces {
		for _, rt := range []*sustainv1alpha1.ResourceTrace{tr.CPU, tr.Memory} {
			if rt != nil && slices.Contains(stageNames(rt.Request), "nodeFit") {
				t.Errorf("%s request stages = %v, want no node fit", name, stageNames(rt.Request))
			}
		}
	}
}

// A request above what the largest node holds is lowered to it, the limit
// derives from the fitted request, and the stage closes the request side with
// the capacity and what the pod asked for.
func TestNodeFit_LowersARequestAboveTheLargestNode(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: named("app")}

	res := computeOn(t, largest("4", "8Gi"), headroom(50), id,
		recommender.WithCPUUsage(promclient.ContainerValues{"app": 3}),
		recommender.WithMemoryUsage(promclient.ContainerValues{"app": 6144 * mi}))

	rec, tr := res.Recs["app"], res.Traces["app"]
	wantQuantity(t, "cpu request", rec.CPURequest, "4")
	wantQuantity(t, "cpu limit", rec.CPULimit, "4")
	wantQuantity(t, "memory request", rec.MemoryRequest, "8Gi")
	wantQuantity(t, "memory limit", rec.MemoryLimit, "8Gi")
	if got := stageNames(tr.CPU.Request); !slices.Equal(got, []string{"percentile", "headroom", "clamp", "nodeFit"}) {
		t.Fatalf("cpu request stages = %v, want the node fit last", got)
	}
	fit := tr.CPU.Request[3]
	wantQuantity(t, "node fit stage", fit.Value, "4")
	if want := map[string]string{"capacity": "4", "podRequest": "4500m"}; !maps.Equal(fit.Facts, want) {
		t.Errorf("node fit facts = %v, want %v", fit.Facts, want)
	}
	if want := map[string]string{"capacity": "8Gi", "podRequest": "9Gi"}; !maps.Equal(tr.Memory.Request[3].Facts, want) {
		t.Errorf("memory node fit facts = %v, want %v", tr.Memory.Request[3].Facts, want)
	}
}

// Containers running together are judged on their sum and lowered by one
// factor; a request that already fits leaves no stage.
func TestNodeFit_ScalesContainersTogetherByOneFactor(t *testing.T) {
	sidecar := corev1.Container{Name: "proxy", RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways)}
	id := &inventory.Identity{Key: fitKey, Containers: named("app", "worker"), InitContainers: []corev1.Container{sidecar}}

	res := computeOn(t, largest("6", "64Gi"), headroom(100), id,
		recommender.WithCPUUsage(promclient.ContainerValues{"app": 2, "worker": 1, "proxy": 1}),
		recommender.WithMemoryUsage(promclient.ContainerValues{"app": 64 * mi, "worker": 64 * mi, "proxy": 64 * mi}))

	wantQuantity(t, "app cpu", res.Recs["app"].CPURequest, "3")
	wantQuantity(t, "worker cpu", res.Recs["worker"].CPURequest, "1500m")
	wantQuantity(t, "proxy cpu", res.Recs["proxy"].CPURequest, "1500m")
	for _, name := range []string{"app", "worker", "proxy"} {
		stages := res.Traces[name].CPU.Request
		fit := stages[len(stages)-1]
		if fit.Stage != "nodeFit" || fit.Facts["podRequest"] != "8" || fit.Facts["floor"] != "" {
			t.Errorf("%s last cpu stage = %+v, want the node fit of a pod asking for 8 cores, no floor", name, fit)
		}
		if got := stageNames(res.Traces[name].Memory.Request); slices.Contains(got, "nodeFit") {
			t.Errorf("%s memory stages = %v, want no node fit: the memory fits", name, got)
		}
	}
}

// The fit trims headroom only: a request is never lowered below what its
// signals read, so usage above the largest node present stays the request.
func TestNodeFit_NeverBelowWhatTheSignalsRead(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: named("app")}

	res := computeOn(t, largest("4", "8Gi"), headroom(20), id,
		recommender.WithCPUUsage(promclient.ContainerValues{"app": 6}),
		recommender.WithMemoryUsage(promclient.ContainerValues{"app": 4096 * mi}),
		recommender.WithOOMKills(map[string]recommender.OOM{"app": {Kills: 1, LimitBytes: 10240 * mi}}))

	rec, tr := res.Recs["app"], res.Traces["app"]
	wantQuantity(t, "cpu request", rec.CPURequest, "6")
	fit := tr.CPU.Request[len(tr.CPU.Request)-1]
	if want := map[string]string{"capacity": "4", "podRequest": "7200m", "floor": "6"}; fit.Stage != "nodeFit" || !maps.Equal(fit.Facts, want) {
		t.Errorf("cpu last stage = %+v, want the node fit held at its floor: %v", fit, want)
	}
	wantQuantity(t, "memory request", rec.MemoryRequest, "12Gi")
	if oom, ok := recommender.TracedOOMFloor(tr); !ok || oom.Determined {
		t.Errorf("OOM floor = %+v (%v), want it traced and not determining: the node fit set the request", oom, ok)
	}
}

// A container its floor holds leaves the others to give up more, and floors
// that alone exceed the capacity keep every request at its floor.
func TestNodeFit_FloorsHoldAndTheOthersGiveUpMore(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: named("busy", "idle")}
	spec := headroom(100)
	spec.ResourcesConfigs.CPU.Requests.MinAllowed = ptr.To(resource.MustParse("2"))
	usage := recommender.WithCPUUsage(promclient.ContainerValues{"busy": 4, "idle": 0.5})

	res := computeOn(t, largest("7", "64Gi"), spec, id, usage)

	wantQuantity(t, "busy", res.Recs["busy"].CPURequest, "5")
	wantQuantity(t, "idle", res.Recs["idle"].CPURequest, "2")
	if fit := res.Traces["busy"].CPU.Request[3]; fit.Facts["podRequest"] != "10" || fit.Facts["floor"] != "" {
		t.Errorf("busy node fit = %+v, want a pod asking for 10 cores and no floor: it took what idle left", fit)
	}
	if st := res.Traces["idle"].CPU.Request; len(st) != 3 {
		t.Errorf("idle stages = %v, want no node fit: its floor is its request", stageNames(st))
	}

	res = computeOn(t, largest("3", "64Gi"), spec, id, usage)

	wantQuantity(t, "busy on a small cluster", res.Recs["busy"].CPURequest, "4")
	wantQuantity(t, "idle on a small cluster", res.Recs["idle"].CPURequest, "2")
	if got := res.Traces["busy"].CPU.Request[3].Facts["floor"]; got != "4" {
		t.Errorf("busy floor fact = %q, want 4", got)
	}
}

// minAllowed is a floor too, and a container the Policy sizes nothing of
// counts with the request it declares.
func TestNodeFit_MinAllowedHoldsAndDeclaredRequestsCount(t *testing.T) {
	declared := corev1.Container{Name: "agent", Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
	}}
	id := &inventory.Identity{Key: fitKey, Containers: []corev1.Container{{Name: "app"}, declared}}
	spec := headroom(100)
	usage := recommender.WithCPUUsage(promclient.ContainerValues{"app": 2})

	res := computeOn(t, largest("4", "64Gi"), spec, id, usage)

	wantQuantity(t, "app beside a declared core", res.Recs["app"].CPURequest, "3")
	if got := res.Traces["app"].CPU.Request[3].Facts["podRequest"]; got != "5" {
		t.Errorf("podRequest = %q, want 5: app's 4 and agent's declared 1", got)
	}

	spec.ResourcesConfigs.CPU.Requests.MinAllowed = ptr.To(resource.MustParse("3500m"))
	res = computeOn(t, largest("4", "64Gi"), spec, id, usage)

	wantQuantity(t, "app under minAllowed", res.Recs["app"].CPURequest, "3500m")
}

// A sidecar the Policy excludes still runs beside the others, with the
// request it declares; a classic init container runs alone and is fitted on
// its own.
func TestNodeFit_SidecarsRunAlongsideAndInitContainersAlone(t *testing.T) {
	sidecar := corev1.Container{
		Name: "proxy", RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
		Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}},
	}
	id := &inventory.Identity{Key: fitKey, Containers: named("app"), InitContainers: []corev1.Container{sidecar, {Name: "migrate"}}}
	usage := recommender.WithCPUUsage(promclient.ContainerValues{"app": 2, "migrate": 3, "proxy": 0.1})

	excluded := headroom(100)
	excluded.ExcludeInitContainers = true
	res := computeOn(t, largest("4", "64Gi"), excluded, id, usage)

	wantQuantity(t, "app beside the excluded sidecar", res.Recs["app"].CPURequest, "3")

	res = computeOn(t, largest("4", "64Gi"), headroom(100), id, usage)

	wantQuantity(t, "migrate", res.Recs["migrate"].CPURequest, "4")
	if got := res.Traces["migrate"].CPU.Request[3].Facts["podRequest"]; got != "6" {
		t.Errorf("migrate podRequest = %q, want its own 6", got)
	}
	wantQuantity(t, "app", res.Recs["app"].CPURequest, "3809m")
	wantQuantity(t, "proxy", res.Recs["proxy"].CPURequest, "190m")
}

// The stage does not run for a Policy that disables it, for a DaemonSet,
// whose pods must fit every node it targets, when the capacity cannot be
// read, or when no node offers any.
func TestNodeFit_DoesNotRun(t *testing.T) {
	disabled := headroom(50)
	disabled.NodeFit = sustainv1alpha1.NodeFitDisabled
	daemonSet := fitKey
	daemonSet.OwnerKind = "DaemonSet"
	cases := []struct {
		name  string
		nodes recommender.Capacity
		spec  sustainv1alpha1.RightSizingSpec
		key   promclient.WorkloadIdentity
	}{
		{"nodeFit: Disabled", largest("4", "8Gi"), disabled, fitKey},
		{"a DaemonSet", largest("4", "8Gi"), headroom(50), daemonSet},
		{"a failed capacity read", recommendertest.StaticCapacity{Err: errors.New("nodes is forbidden")}, headroom(50), fitKey},
		{"no schedulable node", recommendertest.StaticCapacity{}, headroom(50), fitKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := computeOn(t, tc.nodes, tc.spec, &inventory.Identity{Key: tc.key, Containers: named("app")},
				recommender.WithCPUUsage(promclient.ContainerValues{"app": 3}),
				recommender.WithMemoryUsage(promclient.ContainerValues{"app": 6144 * mi}))

			wantQuantity(t, "cpu request", res.Recs["app"].CPURequest, "4500m")
			wantQuantity(t, "memory request", res.Recs["app"].MemoryRequest, "9Gi")
			wantNoFit(t, res)
		})
	}
}

// A history is fitted to today's capacity at every instant: capacity has no
// history, and the last instant computes what Compute does.
func TestNodeFit_AHistoryIsFittedToTodaysCapacity(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: named("app")}
	usage := func(cores float64) recommender.InputsOption {
		return recommender.WithCPUUsage(promclient.ContainerValues{"app": cores})
	}
	req, inputs := assembleOn(t, largest("4", "8Gi"), headroom(50), id, usage(3))
	earlier := fitInstant.Add(-time.Hour)
	inputs.SetHistory(fitKey, recommender.NewHistory([]recommender.HistoryPoint{
		{At: earlier, Inputs: recommender.NewInputs(usage(2))},
		{At: fitInstant, Inputs: recommender.NewInputs(usage(3))},
	}))

	got, err := recommender.ComputeRange(context.Background(), inputs, req, recommender.SpanOf(earlier, fitInstant, time.Hour))
	if err != nil {
		t.Fatalf("ComputeRange: %v", err)
	}

	cpu := got.Containers["app"][corev1.ResourceCPU]
	want := []promclient.TimeValue{{Timestamp: earlier, Value: 3}, {Timestamp: fitInstant, Value: 4}}
	if !slices.Equal(cpu.Request, want) || !slices.Equal(cpu.Limit, want) {
		t.Errorf("request = %v, limit = %v; want both %v: 3 cores fit, 4.5 are fitted to the node's 4", cpu.Request, cpu.Limit, want)
	}
}
