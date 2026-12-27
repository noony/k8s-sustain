package recommender_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

// largest is a cluster whose one node offers a pod cpu and memory.
func largest(cpu, memory string) recommendertest.StaticCapacity {
	return offering(offer(cpu, memory))
}

// offering is a cluster in which every pod can land on one node per offer.
func offering(offers ...capacity.Offer) recommendertest.StaticCapacity {
	return recommendertest.StaticCapacity{Offers: offers}
}

func offer(cpu, memory string) capacity.Offer {
	return capacity.Offer{CPU: resource.MustParse(cpu), Memory: resource.MustParse(memory)}
}

// pool is a node of the node pool named name, Ready for a day at fitInstant,
// with cpu and memory allocatable.
func pool(name, cpu, memory string) corev1.Node {
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"pool": name}},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)},
			Conditions: []corev1.NodeCondition{{
				Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(fitInstant.Add(-24 * time.Hour)),
			}},
		},
	}
}

// pinned is a member named name without pods, whose pod template selects the
// node pools named pools.
func pinned(name string, pools ...string) inventory.Member {
	return inventory.Member{
		Object:     &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name}},
		Placements: []capacity.Placement{selecting(pools...)},
	}
}

// running is a member named name whose pods ask, between them, for each of
// asks: one set of node pools per distinct ask.
func running(name string, asks ...[]string) inventory.Member {
	m := inventory.Member{Object: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name}}, PlacedByPods: true}
	for _, pools := range asks {
		m.Placements = append(m.Placements, selecting(pools...))
	}
	return m
}

func selecting(pools ...string) capacity.Placement {
	return capacity.Placement{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
		MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "pool", Operator: corev1.NodeSelectorOpIn, Values: pools}},
	}}}}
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

// A request above what the pod's node holds is lowered to it, the limit
// derives from the fitted request, and the stage closes the request side with
// the capacity, what the pod asked for and how many nodes it can land on.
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
	if want := map[string]string{"capacity": "4", "podRequest": "4500m", "candidates": "1"}; !maps.Equal(fit.Facts, want) {
		t.Errorf("node fit facts = %v, want %v", fit.Facts, want)
	}
	if want := map[string]string{"capacity": "8Gi", "podRequest": "9Gi", "candidates": "1"}; !maps.Equal(tr.Memory.Request[3].Facts, want) {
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
// signals read, here the OOM floor, and a request the fit set was set by no
// signal.
func TestNodeFit_NeverBelowWhatTheSignalsRead(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: named("app")}

	res := computeOn(t, largest("4", "7Gi"), headroom(20), id,
		recommender.WithCPUUsage(promclient.ContainerValues{"app": 3}),
		recommender.WithMemoryUsage(promclient.ContainerValues{"app": 4096 * mi}),
		recommender.WithOOMKills(map[string]recommender.OOM{"app": {Kills: 1, LimitBytes: 5120 * mi}}))

	rec, tr := res.Recs["app"], res.Traces["app"]
	wantQuantity(t, "cpu request", rec.CPURequest, "3600m")
	wantQuantity(t, "memory request", rec.MemoryRequest, "7Gi")
	fit := tr.Memory.Request[len(tr.Memory.Request)-1]
	if want := map[string]string{"capacity": "7Gi", "podRequest": "7373Mi", "candidates": "1"}; fit.Stage != "nodeFit" || !maps.Equal(fit.Facts, want) {
		t.Errorf("memory last stage = %+v, want the node fit with %v", fit, want)
	}
	if oom, ok := recommender.TracedOOMFloor(tr); !ok || oom.Determined {
		t.Errorf("OOM floor = %+v (%v), want it traced and not determining: the node fit set the request", oom, ok)
	}
}

// A surge is part of what the signals read: a request it set is trimmed no
// lower than it, and a node that does not hold it is no node to fit to.
func TestNodeFit_TheFloorIncludesTheSurge(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: named("app")}
	values := []recommender.InputsOption{
		recommender.WithCPUUsage(promclient.ContainerValues{"app": 1}),
		recommender.WithCPUSurge(promclient.ContainerValues{"app": 3.5}),
		recommender.WithMemoryUsage(promclient.ContainerValues{"app": 1024 * mi}),
	}

	held := computeOn(t, largest("4", "8Gi"), headroom(20), id, values...)

	wantQuantity(t, "cpu request", held.Recs["app"].CPURequest, "4")
	if stages := stageNames(held.Traces["app"].CPU.Request); !slices.Contains(stages, "nodeFit") {
		t.Errorf("cpu request stages = %v, want the node fit: 4200m does not fit 4 CPUs, the surge's 3500m does", stages)
	}

	tooSmall := computeOn(t, largest("3", "8Gi"), headroom(20), id, values...)

	wantQuantity(t, "cpu request", tooSmall.Recs["app"].CPURequest, "4200m")
	wantNoFit(t, tooSmall)
}

// A pod is fitted only to a node that holds its floors, of both resources:
// trimmed to any other it still would not fit, so it keeps what it wants when
// there is none, and a node that holds less of what it wants wins over one
// its floors do not fit.
func TestNodeFit_OnlyANodeThatHoldsTheFloorsCounts(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: named("app")}
	spec := headroom(10)
	spec.ResourcesConfigs.Memory.Requests.Headroom = ptr.To[int32](100)
	usage := []recommender.InputsOption{
		recommender.WithCPUUsage(promclient.ContainerValues{"app": 9}),
		recommender.WithMemoryUsage(promclient.ContainerValues{"app": 5120 * mi}),
	}

	res := computeOn(t, offering(offer("9500m", "7Gi"), offer("8", "10Gi")), spec, id, usage...)

	wantQuantity(t, "cpu request", res.Recs["app"].CPURequest, "9500m")
	wantQuantity(t, "memory request", res.Recs["app"].MemoryRequest, "7Gi")
	stages := res.Traces["app"].CPU.Request
	if want := map[string]string{"capacity": "9500m", "podRequest": "9900m", "candidates": "2"}; !maps.Equal(stages[len(stages)-1].Facts, want) {
		t.Errorf("cpu node fit facts = %v, want %v", stages[len(stages)-1].Facts, want)
	}

	res = computeOn(t, offering(offer("8", "10Gi"), offer("16", "4Gi")), spec, id, usage...)

	wantQuantity(t, "cpu request no node holds", res.Recs["app"].CPURequest, "9900m")
	wantQuantity(t, "memory request no node holds", res.Recs["app"].MemoryRequest, "10Gi")
	wantNoFit(t, res)
}

// A container its floor holds leaves the others to give up more.
func TestNodeFit_FloorsHoldAndTheOthersGiveUpMore(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: named("busy", "idle")}
	spec := headroom(100)
	spec.ResourcesConfigs.CPU.Requests.MinAllowed = ptr.To(resource.MustParse("2"))

	res := computeOn(t, largest("7", "64Gi"), spec, id, recommender.WithCPUUsage(promclient.ContainerValues{"busy": 4, "idle": 0.5}))

	wantQuantity(t, "busy", res.Recs["busy"].CPURequest, "5")
	wantQuantity(t, "idle", res.Recs["idle"].CPURequest, "2")
	if fit := res.Traces["busy"].CPU.Request[3]; fit.Facts["podRequest"] != "10" || fit.Facts["floor"] != "" {
		t.Errorf("busy node fit = %+v, want a pod asking for 10 cores and no floor: it took what idle left", fit)
	}
	if st := res.Traces["idle"].CPU.Request; len(st) != 3 {
		t.Errorf("idle stages = %v, want no node fit: its floor is its request", stageNames(st))
	}

	res = computeOn(t, largest("7", "64Gi"), spec, id, recommender.WithCPUUsage(promclient.ContainerValues{"busy": 4, "idle": 1.5}))

	wantQuantity(t, "busy beside a held container", res.Recs["busy"].CPURequest, "5")
	wantQuantity(t, "idle, held at minAllowed", res.Recs["idle"].CPURequest, "2")
	if fit := res.Traces["idle"].CPU.Request[3]; fit.Facts["podRequest"] != "11" || fit.Facts["floor"] != "2" {
		t.Errorf("idle node fit = %+v, want a pod asking for 11 cores held at its floor of 2", fit)
	}
}

// minAllowed is a floor too, and a container the Policy sizes nothing of
// counts with the request it runs with: the one it declares, or its limit
// when it declares no request, as the apiserver completes it.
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

	limited := corev1.Container{Name: "agent", Resources: corev1.ResourceRequirements{
		Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
	}}
	res = computeOn(t, largest("5", "64Gi"), spec, &inventory.Identity{Key: fitKey, Containers: []corev1.Container{{Name: "app"}, limited}}, usage)

	wantQuantity(t, "app beside a container declaring a limit of 2 and no request", res.Recs["app"].CPURequest, "3")
	if stages := res.Traces["app"].CPU.Request; len(stages) != 4 || stages[3].Facts["podRequest"] != "6" {
		t.Errorf("cpu request stages = %+v, want a node fit of a pod asking for 6: app's 4 and the 2 agent's limit gives it", stages)
	}

	spec.ResourcesConfigs.CPU.Requests.MinAllowed = ptr.To(resource.MustParse("3500m"))
	res = computeOn(t, largest("4500m", "64Gi"), spec, id, usage)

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

// An excluded sidecar declaring a limit and no request runs with its limit as
// its request, and counts for it.
func TestNodeFit_AnExcludedSidecarDeclaringOnlyALimitCountsForIt(t *testing.T) {
	sidecar := corev1.Container{
		Name: "proxy", RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}},
	}
	id := &inventory.Identity{Key: fitKey, Containers: named("app"), InitContainers: []corev1.Container{sidecar}}
	spec := headroom(100)
	spec.ExcludeInitContainers = true

	res := computeOn(t, largest("5", "64Gi"), spec, id, recommender.WithCPUUsage(promclient.ContainerValues{"app": 2}))

	wantQuantity(t, "app beside the sidecar's 2 cores", res.Recs["app"].CPURequest, "3")
}

// The stage does not run for a Policy that disables it, for a DaemonSet,
// whose pods must fit every node it targets, when the capacity cannot be
// read, or when the pod has no node to land on: a pool scaled to zero is no
// capacity of zero.
func TestNodeFit_DoesNotRun(t *testing.T) {
	disabled := headroom(50)
	disabled.NodeFit = sustainv1alpha1.NodeFitDisabled
	daemonSet := fitKey
	daemonSet.OwnerKind = "DaemonSet"
	cases := []struct {
		name    string
		nodes   recommender.Capacity
		spec    sustainv1alpha1.RightSizingSpec
		key     promclient.WorkloadIdentity
		members []inventory.Member
	}{
		{"nodeFit: Disabled", largest("4", "8Gi"), disabled, fitKey, nil},
		{"a DaemonSet", largest("4", "8Gi"), headroom(50), daemonSet, nil},
		{"a failed capacity read", recommendertest.StaticCapacity{Err: errors.New("nodes is forbidden")}, headroom(50), fitKey, nil},
		{"no schedulable node", recommendertest.StaticCapacity{}, headroom(50), fitKey, nil},
		{
			"no node the pod can land on",
			recommendertest.StaticCapacity{Nodes: []corev1.Node{pool("small", "2", "4Gi")}},
			headroom(50), fitKey,
			[]inventory.Member{pinned("api", "large")},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := computeOn(t, tc.nodes, tc.spec, &inventory.Identity{Key: tc.key, Members: tc.members, Containers: named("app")},
				recommender.WithCPUUsage(promclient.ContainerValues{"app": 3}),
				recommender.WithMemoryUsage(promclient.ContainerValues{"app": 6144 * mi}))

			wantQuantity(t, "cpu request", res.Recs["app"].CPURequest, "4500m")
			wantQuantity(t, "memory request", res.Recs["app"].MemoryRequest, "9Gi")
			wantNoFit(t, res)
		})
	}
}

// Among the nodes a pod can land on it is fitted to the one on which it keeps
// the most, one node for both resources: a pod no node holds whole gives up
// CPU on the memory-rich node rather than more of its memory on the CPU-rich
// one, and is never fitted to the CPU of one and the memory of the other.
func TestNodeFit_PicksTheNodeOnWhichThePodKeepsTheMost(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: named("app")}
	nodes := offering(offer("16", "8Gi"), offer("6", "64Gi"))

	res := computeOn(t, nodes, headroom(0), id,
		recommender.WithCPUUsage(promclient.ContainerValues{"app": 8}),
		recommender.WithMemoryUsage(promclient.ContainerValues{"app": 32768 * mi}))

	wantQuantity(t, "cpu request", res.Recs["app"].CPURequest, "8")
	wantQuantity(t, "memory request", res.Recs["app"].MemoryRequest, "32Gi")
	wantNoFit(t, res)

	spec := headroom(100)
	res = computeOn(t, nodes, spec, id,
		recommender.WithCPUUsage(promclient.ContainerValues{"app": 4}),
		recommender.WithMemoryUsage(promclient.ContainerValues{"app": 16384 * mi}))

	rec, tr := res.Recs["app"], res.Traces["app"]
	wantQuantity(t, "cpu request", rec.CPURequest, "6")
	wantQuantity(t, "memory request", rec.MemoryRequest, "32Gi")
	fit := tr.CPU.Request[len(tr.CPU.Request)-1]
	if want := map[string]string{"capacity": "6", "podRequest": "8", "candidates": "2"}; fit.Stage != "nodeFit" || !maps.Equal(fit.Facts, want) {
		t.Errorf("cpu last stage = %+v, want the node fit with %v: the memory-rich node keeps 3/4 of the pod, the CPU-rich one 1/4", fit, want)
	}
	if got := stageNames(tr.Memory.Request); slices.Contains(got, "nodeFit") {
		t.Errorf("memory stages = %v, want no node fit: the node picked holds the memory", got)
	}
}

// A node that holds the pod as it is wins over every larger offer of one
// resource, so nothing is trimmed.
func TestNodeFit_ANodeThatHoldsThePodWins(t *testing.T) {
	id := &inventory.Identity{Key: fitKey, Containers: named("app")}
	usage := []recommender.InputsOption{
		recommender.WithCPUUsage(promclient.ContainerValues{"app": 4}),
		recommender.WithMemoryUsage(promclient.ContainerValues{"app": 8192 * mi}),
	}

	res := computeOn(t, offering(offer("64", "4Gi"), offer("5", "9Gi"), offer("2", "512Gi")), headroom(0), id, usage...)

	wantQuantity(t, "cpu request", res.Recs["app"].CPURequest, "4")
	wantQuantity(t, "memory request", res.Recs["app"].MemoryRequest, "8Gi")
	wantNoFit(t, res)
}

// An identity's pod must fit wherever its members' pods ask to land: for each
// distinct placement, a member's pods' or its pod template's when it has
// none, the pod is fitted to the node it keeps the most on among those the
// placement is admitted on, and the capacity is the tightest of those. A
// placement with no node to land on, or none that holds the pod's floors,
// bounds nothing, and an identity without a member asks nothing of a node.
// The stage says where the placement it was fitted to was read.
func TestNodeFit_SeveralPlacementsFitTheTightestOfTheirNodes(t *testing.T) {
	nodes := recommendertest.StaticCapacity{Nodes: []corev1.Node{
		pool("small", "2", "64Gi"), pool("medium", "4", "64Gi"), pool("large", "16", "64Gi"),
	}}
	usage := recommender.WithCPUUsage(promclient.ContainerValues{"app": 3})
	cases := []struct {
		name    string
		members []inventory.Member
		want    map[string]string
	}{
		{"one member on the large pool", []inventory.Member{pinned("api", "large")}, nil},
		{
			"one member on the small and medium pools",
			[]inventory.Member{pinned("api", "small", "medium")},
			map[string]string{"capacity": "3960m", "candidates": "2", "placement": "template"},
		},
		{
			"members on different pools",
			[]inventory.Member{pinned("api", "large"), pinned("api-canary", "medium")},
			map[string]string{"capacity": "3960m", "candidates": "1", "placement": "template"},
		},
		{
			"a member whose pods ask for the medium pool",
			[]inventory.Member{running("api", []string{"medium"})},
			map[string]string{"capacity": "3960m", "candidates": "1", "placement": "pods"},
		},
		{
			"a member whose pods ask for different pools",
			[]inventory.Member{running("api", []string{"large"}, []string{"small", "medium"})},
			map[string]string{"capacity": "3960m", "candidates": "2", "placement": "pods"},
		},
		{
			"a member one of whose pods asks for a pool that does not hold what the pod uses",
			[]inventory.Member{running("api", []string{"large"}, []string{"small"})},
			nil,
		},
		{
			"a member one of whose pods has no node to land on",
			[]inventory.Member{running("api", []string{"arm"}, []string{"medium"})},
			map[string]string{"capacity": "3960m", "candidates": "1", "placement": "pods"},
		},
		{
			"a member with pods beside one without",
			[]inventory.Member{running("api", []string{"large"}), pinned("api-canary", "medium")},
			map[string]string{"capacity": "3960m", "candidates": "1", "placement": "template"},
		},
		{
			"a member whose pool does not hold what the pod uses beside one on the large pool",
			[]inventory.Member{pinned("api", "large"), pinned("api-canary", "small")},
			nil,
		},
		{
			"members on overlapping pools",
			[]inventory.Member{pinned("api", "medium", "large"), pinned("api-canary", "small", "medium")},
			map[string]string{"capacity": "3960m", "candidates": "2", "placement": "template"},
		},
		{
			"a member with no node to land on beside one on the medium pool",
			[]inventory.Member{pinned("api", "arm"), pinned("api-canary", "medium")},
			map[string]string{"capacity": "3960m", "candidates": "1", "placement": "template"},
		},
		{"members none of which has a node to land on", []inventory.Member{pinned("api", "arm"), pinned("api-canary", "gpu")}, nil},
		{"no member", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := &inventory.Identity{Key: fitKey, Members: tc.members, Containers: named("app")}

			res := computeOn(t, nodes, headroom(50), id, usage)

			if tc.want == nil {
				wantQuantity(t, "cpu request", res.Recs["app"].CPURequest, "4500m")
				wantNoFit(t, res)
				return
			}
			wantQuantity(t, "cpu request", res.Recs["app"].CPURequest, "3960m")
			stages := res.Traces["app"].CPU.Request
			last := stages[len(stages)-1]
			tc.want["podRequest"] = "4500m"
			if last.Stage != "nodeFit" || !maps.Equal(last.Facts, tc.want) {
				t.Errorf("cpu last stage = %+v, want the node fit with %v", last, tc.want)
			}
		})
	}
}

// A pod is fitted only to nodes its volumes can be used from. Each replica of
// a StatefulSet mounts volumes of its own, so one whose replicas are in zones
// of different node sizes is fitted to the zone with the smaller nodes. A
// member without a pod is held to the claims its template names, and a
// StatefulSet without a pod, whose claims are not known, to none.
func TestNodeFit_CountsOnlyTheNodesThePodsVolumesCanBeUsedFrom(t *testing.T) {
	volumeIn := func(name, pool string) corev1.PersistentVolume {
		pv := corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}}
		pv.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{Required: selecting(pool).Required}
		return pv
	}
	bound := func(name, volume string) corev1.PersistentVolumeClaim {
		c := corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: fitKey.Namespace, Name: name}}
		c.Spec.VolumeName = volume
		return c
	}
	nodes := recommendertest.StaticCapacity{
		Nodes: []corev1.Node{pool("medium", "4", "64Gi"), pool("large", "16", "64Gi")},
		Storage: capacity.Storage{
			Claims:  []corev1.PersistentVolumeClaim{bound("data-db-0", "pv-large"), bound("data-db-1", "pv-medium"), bound("shared", "pv-medium")},
			Volumes: []corev1.PersistentVolume{volumeIn("pv-large", "large"), volumeIn("pv-medium", "medium")},
		},
	}
	mounting := func(claim string) capacity.Placement {
		return capacity.Placement{Namespace: fitKey.Namespace, Claims: []string{claim}}
	}
	member := func(fromPods bool, placements ...capacity.Placement) []inventory.Member {
		return []inventory.Member{{
			Object:     &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db"}},
			Placements: placements, PlacedByPods: fromPods,
		}}
	}
	cases := []struct {
		name    string
		members []inventory.Member
		want    map[string]string
	}{
		{
			"replicas whose volumes are in zones of different node sizes",
			member(true, mounting("data-db-0"), mounting("data-db-1")),
			map[string]string{"capacity": "3960m", "candidates": "1", "placement": "pods"},
		},
		{"one replica, its volume in the zone of the large nodes", member(true, mounting("data-db-0")), nil},
		{
			"no pod, and a template naming a claim",
			member(false, mounting("shared")),
			map[string]string{"capacity": "3960m", "candidates": "1", "placement": "template"},
		},
		{"no pod, and a template naming no claim", member(false, capacity.Placement{}), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := &inventory.Identity{Key: fitKey, Members: tc.members, Containers: named("app")}

			res := computeOn(t, nodes, headroom(50), id, recommender.WithCPUUsage(promclient.ContainerValues{"app": 3}))

			if tc.want == nil {
				wantQuantity(t, "cpu request", res.Recs["app"].CPURequest, "4500m")
				wantNoFit(t, res)
				return
			}
			wantQuantity(t, "cpu request", res.Recs["app"].CPURequest, "3960m")
			stages := res.Traces["app"].CPU.Request
			last := stages[len(stages)-1]
			tc.want["podRequest"] = "4500m"
			if last.Stage != "nodeFit" || !maps.Equal(last.Facts, tc.want) {
				t.Errorf("cpu last stage = %+v, want the node fit with %v", last, tc.want)
			}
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
