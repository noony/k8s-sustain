package controller

import (
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/ledger"
	"github.com/noony/k8s-sustain/internal/oomwatch"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/recommender/recommendertest"
)

const (
	smallNodes = "8c-32Gi"
	largeNodes = "64c-256Gi"
)

// daemonSetPolicy manages DaemonSets as OnCreate, so a pass computes and
// stores and touches no pod.
func daemonSetPolicy(name string) *sustainv1alpha1.Policy {
	onCreate := sustainv1alpha1.UpdateModeOnCreate
	return policyManaging(name, sustainv1alpha1.UpdateTypes{DaemonSet: &onCreate})
}

// establishedDaemonSet is an opted-in DaemonSet old enough to clear the age
// gate, running container "app".
func establishedDaemonSet(ns, name, policy string) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns, Name: name, UID: types.UID(name + "-uid"),
			CreationTimestamp: metav1.NewTime(time.Now().Add(-48 * time.Hour)),
		},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      map[string]string{"app": name},
					Annotations: map[string]string{sustainv1alpha1.PolicyAnnotation: policy},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
			},
		},
	}
}

func readyNode(name, cpu, memory string) corev1.Node {
	rl := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Capacity: rl, Allocatable: rl,
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

func podUsage(cores float64, bytes float64) []recommender.InputsOption {
	return []recommender.InputsOption{
		recommender.WithCPUUsage(promclient.ContainerValues{"app": cores}),
		recommender.WithMemoryUsage(promclient.ContainerValues{"app": bytes}),
	}
}

func variantSizes(w *sustainv1alpha1.WorkloadRecommendation) []string {
	return slices.Sorted(maps.Keys(w.Status.Variants))
}

// A pass stores a DaemonSet's variants with its Recommendation over all
// nodes: first each size with the time it was first seen and no values, which
// the age that trusts a workload does not give it, then, once a size has been
// seen for recommender.VariantTrustAge, the Recommendation its own pods' usage
// computes. The Recommendation over all nodes is computed and stored as for
// any workload throughout.
func TestReconcile_StoresADaemonSetsVariantsOnceTheirSizeIsTrusted(t *testing.T) {
	const ns = "sized"
	id := identityOf(ns, "DaemonSet", "agent")
	inputs := recommendertest.NewStaticInputs().
		Set(id, podUsage(2, 800<<20)...).
		SetForSize(id, smallNodes, podUsage(0.2, 100<<20)...).
		SetForSize(id, largeNodes, podUsage(2, 800<<20)...)
	r := reconcilerWithInputs(t, inputs, true, daemonSetPolicy("p"), establishedDaemonSet(ns, "agent", "p"))
	clk := clocktesting.NewFakeClock(time.Now())
	r.Clock = clk
	r.Capacity = recommendertest.StaticCapacity{Nodes: []corev1.Node{readyNode("small", "8", "32Gi"), readyNode("large", "64", "256Gi")}}

	reconcileOnce(t, r, "p")

	first := getWLRFor(t, r, ns, "DaemonSet", "agent")
	if first.Status.Outcome != sustainv1alpha1.OutcomeComputed || first.Status.Containers["app"].CPURequest.String() != "2" {
		t.Fatalf("status = %+v, want the Recommendation over all nodes Computed at 2 cores", first.Status)
	}
	if sizes := variantSizes(first); !slices.Equal(sizes, []string{largeNodes, smallNodes}) {
		t.Fatalf("variants = %v, want one per node size", sizes)
	}
	for size, v := range first.Status.Variants {
		if len(v.Containers) != 0 || v.Since.IsZero() || v.LastSeen.IsZero() {
			t.Errorf("variant %s = %+v, want it first seen and seen now, without values until it is trusted", size, v)
		}
	}

	clk.Step(recommender.MinWorkloadAge + time.Minute)
	reconcileOnce(t, r, "p")

	for size, v := range getWLRFor(t, r, ns, "DaemonSet", "agent").Status.Variants {
		if len(v.Containers) != 0 {
			t.Errorf("variant %s = %+v, want no values yet: a size waits longer than a workload", size, v)
		}
	}

	clk.Step(recommender.VariantTrustAge - recommender.MinWorkloadAge)
	reconcileOnce(t, r, "p")

	trusted := getWLRFor(t, r, ns, "DaemonSet", "agent")
	small, large := trusted.Status.Variants[smallNodes], trusted.Status.Variants[largeNodes]
	if got := small.Containers["app"]; got.CPURequest == nil || got.CPURequest.String() != "200m" || got.MemoryRequest.String() != "100Mi" {
		t.Errorf("small variant = %+v, want 200m and 100Mi, its own pods' usage", got)
	}
	if got := large.Containers["app"]; got.CPURequest == nil || got.CPURequest.String() != "2" {
		t.Errorf("large variant = %+v, want 2 cores", got)
	}
	if small.Trace["app"].CPU == nil {
		t.Errorf("small trace = %+v, want how its values were derived", small.Trace)
	}
	if firstSeen := first.Status.Variants[smallNodes].Since; !small.Since.Equal(&firstSeen) {
		t.Errorf("small since = %v, want the %v it was first seen at", small.Since, firstSeen)
	}
	if got := trusted.Status.Containers["app"].CPURequest.String(); got != "2" {
		t.Errorf("all-nodes cpu = %s, want 2", got)
	}
}

// On a cluster of one node size a DaemonSet's one variant equals its
// Recommendation over all nodes: the same samples through the same chain,
// usage and OOM floor alike. The kill excuses the age of the size, first seen
// by this very pass.
func TestReconcile_ASingleNodeSizesVariantEqualsTheAllNodesRecommendation(t *testing.T) {
	const ns = "onesize"
	id := identityOf(ns, "DaemonSet", "agent")
	usage := append(podUsage(0.37, 210<<20), recommender.WithOOMKills(map[string]recommender.OOM{"app": {Kills: 1, LimitBytes: 256 << 20}}))
	inputs := recommendertest.NewStaticInputs().Set(id, usage...).SetForSize(id, smallNodes, usage...)
	policy := daemonSetPolicy("p")
	policy.Spec.RightSizing.ResourcesConfigs.Memory.Limits.EqualsToRequest = true
	r := reconcilerWithInputs(t, inputs, true, policy, establishedDaemonSet(ns, "agent", "p"))
	r.Capacity = recommendertest.StaticCapacity{Nodes: []corev1.Node{readyNode("a", "8", "32Gi"), readyNode("b", "8", "32Gi")}}

	reconcileOnce(t, r, "p")

	got := getWLRFor(t, r, ns, "DaemonSet", "agent")
	if sizes := variantSizes(got); !slices.Equal(sizes, []string{smallNodes}) {
		t.Fatalf("variants = %v, want the one size's", sizes)
	}
	all, variant := got.Status.Containers["app"], got.Status.Variants[smallNodes].Containers["app"]
	if all.CPURequest == nil || all.MemoryRequest == nil || all.MemoryLimit == nil {
		t.Fatalf("all-nodes Recommendation = %+v, want CPU, memory and a memory limit", all)
	}
	for what, q := range map[string][2]*resource.Quantity{
		"cpu request":    {all.CPURequest, variant.CPURequest},
		"memory request": {all.MemoryRequest, variant.MemoryRequest},
		"memory limit":   {all.MemoryLimit, variant.MemoryLimit},
	} {
		if q[1] == nil || q[0].Cmp(*q[1]) != 0 {
			t.Errorf("%s = %v over all nodes and %v for the one size, want them equal", what, q[0], q[1])
		}
	}
}

// A Policy sizing DaemonSets over all nodes stores the one Recommendation,
// never asks for inputs per node size, and removes the variants a pass under
// PerNodeSize stored.
func TestReconcile_AllNodesStoresNoVariantAndRemovesStoredOnes(t *testing.T) {
	const ns = "allnodes"
	id := identityOf(ns, "DaemonSet", "agent")
	inputs := recommendertest.NewStaticInputs().Set(id, podUsage(2, 800<<20)...).SetForSize(id, smallNodes, podUsage(0.2, 100<<20)...)
	policy := daemonSetPolicy("p")
	r := reconcilerWithInputs(t, inputs, true, policy, establishedDaemonSet(ns, "agent", "p"))
	r.Capacity = recommendertest.StaticCapacity{Nodes: []corev1.Node{readyNode("small", "8", "32Gi")}}
	reconcileOnce(t, r, "p")
	if sizes := variantSizes(getWLRFor(t, r, ns, "DaemonSet", "agent")); !slices.Equal(sizes, []string{smallNodes}) {
		t.Fatalf("variants = %v, want the small size's under PerNodeSize", sizes)
	}

	var stored sustainv1alpha1.Policy
	if err := r.Get(t.Context(), types.NamespacedName{Name: "p"}, &stored); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	stored.Spec.RightSizing.DaemonSetSizing = sustainv1alpha1.DaemonSetSizingAllNodes
	if err := r.Update(t.Context(), &stored); err != nil {
		t.Fatalf("update policy: %v", err)
	}
	reconcileOnce(t, r, "p")

	got := getWLRFor(t, r, ns, "DaemonSet", "agent")
	if len(got.Status.Variants) != 0 {
		t.Errorf("variants = %+v, want none under AllNodes", got.Status.Variants)
	}
	if cpu := got.Status.Containers["app"].CPURequest.String(); cpu != "2" {
		t.Errorf("all-nodes cpu = %s, want 2", cpu)
	}
	calls := inputs.Calls()
	if last := calls[len(calls)-1].Requests; len(last) != 1 || last[0].NodeSizes != 0 {
		t.Errorf("fetched %+v under AllNodes, want no inputs per node size asked for", last)
	}
}

// ongoingDaemonSets manages DaemonSets as Ongoing: a pass drives running pods
// toward what it stored.
func ongoingDaemonSets(name string) *sustainv1alpha1.Policy {
	ongoing := sustainv1alpha1.UpdateModeOngoing
	return policyManaging(name, sustainv1alpha1.UpdateTypes{DaemonSet: &ongoing})
}

// agentPodOn is a Ready pod of the DaemonSet establishedDaemonSet returns as
// name, bound to node and requesting cpu.
func agentPodOn(ns, name, node, cpu string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns, Name: name + "-" + node, UID: types.UID(name + "-" + node + "-uid"),
			Labels:          map[string]string{"app": name},
			Annotations:     map[string]string{sustainv1alpha1.PolicyAnnotation: "p"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: name, UID: types.UID(name + "-uid"), Controller: ptr.To(true)}},
		},
		Spec: corev1.PodSpec{
			NodeName: node,
			Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)},
			}}},
		},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
}

// A pass applies to each pod of a DaemonSet what it stored for the pod's node
// size, which is what the webhook serves a replacement: the Recommendation
// over all nodes while a size is not trusted, which the age that trusts a
// workload does not make it, then that size's variant.
//
// A size the DaemonSet stops having data for, while the cluster still has its
// nodes, loses its variant's values: its pods go back to the Recommendation
// over all nodes, and the size stays listed. When its data returns the size
// is first seen again, and waits as long as a new one before its pods move to
// the variant.
func TestReconcile_AppliesToEachDaemonSetPodWhatItStoredForItsNodeSize(t *testing.T) {
	const ns = "served"
	id := identityOf(ns, "DaemonSet", "agent")
	inputs := recommendertest.NewStaticInputs().
		Set(id, podUsage(2, 800<<20)...).
		SetForSize(id, smallNodes, podUsage(0.2, 100<<20)...).
		SetForSize(id, largeNodes, podUsage(2, 800<<20)...)
	small, large := readyNode("small", "8", "32Gi"), readyNode("large", "64", "256Gi")
	r := reconcilerWithInputs(t, inputs, true, ongoingDaemonSets("p"), establishedDaemonSet(ns, "agent", "p"),
		&small, &large, agentPodOn(ns, "agent", "small", "100m"), agentPodOn(ns, "agent", "large", "100m"))
	clk := clocktesting.NewFakeClock(time.Now())
	r.Clock = clk
	r.Capacity = recommendertest.StaticCapacity{Nodes: []corev1.Node{small, large}}

	reconcileOnce(t, r, "p")

	if onSmall, onLarge := podCPU(t, r, ns, "agent-small"), podCPU(t, r, ns, "agent-large"); onSmall != "2" || onLarge != "2" {
		t.Fatalf("pods request %s on the small node and %s on the large one, want the 2 cores over all nodes while no size is trusted", onSmall, onLarge)
	}

	clk.Step(recommender.MinWorkloadAge + time.Minute)
	reconcileOnce(t, r, "p")

	if onSmall, onLarge := podCPU(t, r, ns, "agent-small"), podCPU(t, r, ns, "agent-large"); onSmall != "2" || onLarge != "2" {
		t.Fatalf("pods request %s on the small node and %s on the large one, want them left on the 2 cores over all nodes: a size waits longer than a workload", onSmall, onLarge)
	}

	clk.Step(recommender.VariantTrustAge - recommender.MinWorkloadAge)
	reconcileOnce(t, r, "p")

	if onSmall, onLarge := podCPU(t, r, ns, "agent-small"), podCPU(t, r, ns, "agent-large"); onSmall != "200m" || onLarge != "2" {
		t.Fatalf("pods request %s on the small node and %s on the large one, want each its node size's variant: 200m and 2", onSmall, onLarge)
	}
	if stale := gaugeOf(t, "k8s_sustain_workload_stale_pods", ns, "DaemonSet", "agent"); stale != 0 {
		t.Errorf("stale pods = %v, want none: each pod runs its own variant", stale)
	}

	inputs.Fail(id, errors.New("reset")).
		Set(id, podUsage(2, 800<<20)...).
		SetForSize(id, largeNodes, podUsage(2, 800<<20)...)
	clk.Step(time.Minute)
	reconcileOnce(t, r, "p")

	lost, listed := getWLRFor(t, r, ns, "DaemonSet", "agent").Status.Variants[smallNodes]
	if !listed || len(lost.Containers) != 0 || !lost.Since.IsZero() {
		t.Fatalf("small variant = %+v (listed %v), want it listed without values or first-seen time once the size has no data", lost, listed)
	}
	if onSmall, onLarge := podCPU(t, r, ns, "agent-small"), podCPU(t, r, ns, "agent-large"); onSmall != "2" || onLarge != "2" {
		t.Fatalf("pods request %s on the small node and %s on the large one, want the small node's back on the 2 cores over all nodes", onSmall, onLarge)
	}
	if got := recommendedCPUBySize(t, ns, "DaemonSet", "agent"); !maps.Equal(got, map[string]float64{"": 2, largeNodes: 2}) {
		t.Errorf("recommended CPU by size = %v, want none published for the size without values", got)
	}

	inputs.SetForSize(id, smallNodes, podUsage(0.3, 100<<20)...)
	clk.Step(48 * time.Hour)
	returned := clk.Now()
	reconcileOnce(t, r, "p")

	back := getWLRFor(t, r, ns, "DaemonSet", "agent").Status.Variants[smallNodes]
	if len(back.Containers) != 0 || !back.Since.Time.Equal(returned.Truncate(time.Second)) {
		t.Fatalf("small variant = %+v, want it first seen again at %v, without values: its data just returned", back, returned)
	}
	if onSmall := podCPU(t, r, ns, "agent-small"); onSmall != "2" {
		t.Fatalf("pod on the small node requests %s, want it left on the 2 cores over all nodes until the size is trusted again", onSmall)
	}

	clk.Step(recommender.VariantTrustAge)
	reconcileOnce(t, r, "p")

	if onSmall := podCPU(t, r, ns, "agent-small"); onSmall != "300m" {
		t.Errorf("pod on the small node requests %s, want the 300m its size computes once trusted again", onSmall)
	}
	if stale := gaugeOf(t, "k8s_sustain_workload_stale_pods", ns, "DaemonSet", "agent"); stale != 0 {
		t.Errorf("stale pods = %v, want none", stale)
	}
}

// A size whose inputs justify no request, for either resource, is a size
// without data: its variant loses its values as one with no inputs does.
func TestReconcile_AVariantWhoseInputsRecommendNothingLosesItsValues(t *testing.T) {
	const ns = "empty-size"
	id := identityOf(ns, "DaemonSet", "agent")
	inputs := recommendertest.NewStaticInputs().
		Set(id, podUsage(2, 800<<20)...).
		SetForSize(id, smallNodes, podUsage(0.2, 100<<20)...)
	r := reconcilerWithInputs(t, inputs, true, daemonSetPolicy("p"), establishedDaemonSet(ns, "agent", "p"))
	clk := clocktesting.NewFakeClock(time.Now())
	r.Clock = clk
	r.Capacity = recommendertest.StaticCapacity{Nodes: []corev1.Node{readyNode("small", "8", "32Gi")}}
	reconcileOnce(t, r, "p")
	clk.Step(recommender.VariantTrustAge)
	reconcileOnce(t, r, "p")
	if held := getWLRFor(t, r, ns, "DaemonSet", "agent").Status.Variants[smallNodes]; len(held.Containers) == 0 {
		t.Fatalf("small variant = %+v, want it trusted", held)
	}

	inputs.SetForSize(id, smallNodes)
	clk.Step(time.Minute)
	reconcileOnce(t, r, "p")

	got, listed := getWLRFor(t, r, ns, "DaemonSet", "agent").Status.Variants[smallNodes]
	if !listed || len(got.Containers) != 0 || !got.Since.IsZero() {
		t.Errorf("small variant = %+v (listed %v), want it listed without values or first-seen time", got, listed)
	}
}

// A live OOM kill on a size the DaemonSet has no usage for yet gives that
// size a variant holding memory alone. Its pods get the variant's memory and
// keep the CPU of the Recommendation over all nodes.
func TestReconcile_AVariantOfMemoryAloneLeavesItsPodsTheCPUOverAllNodes(t *testing.T) {
	const ns = "oom-size"
	id := identityOf(ns, "DaemonSet", "agent")
	now := time.Now()
	kill := &oomwatch.OOMRecord{Container: "app", ObservedAt: now.Add(-time.Minute), TerminatedAt: now.Add(-time.Minute), OOMLimitBytes: 2 << 30}
	static := recommendertest.NewStaticInputs().Set(id, podUsage(2, 800<<20)...)
	small := readyNode("small", "8", "32Gi")
	live := recommender.WithLiveOOMs(static, &fakeOOMSource{
		records: map[string]*oomwatch.OOMRecord{"app": kill},
		bySize:  map[string]map[string]*oomwatch.OOMRecord{smallNodes: {"app": kill}},
	})
	r := reconcilerWithInputs(t, live, true, ongoingDaemonSets("p"), establishedDaemonSet(ns, "agent", "p"),
		&small, agentPodOn(ns, "agent", "small", "100m"))
	r.Clock = clocktesting.NewFakeClock(now)
	r.Capacity = recommendertest.StaticCapacity{Nodes: []corev1.Node{small}}

	reconcileOnce(t, r, "p")

	variant := getWLRFor(t, r, ns, "DaemonSet", "agent").Status.Variants[smallNodes].Containers["app"]
	if variant.MemoryRequest == nil || variant.CPURequest != nil {
		t.Fatalf("small variant = %+v, want memory alone, from the kill", variant)
	}
	var pod corev1.Pod
	if err := r.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "agent-small"}, &pod); err != nil {
		t.Fatalf("get pod: %v", err)
	}
	requests := pod.Spec.Containers[0].Resources.Requests
	if cpu := requests.Cpu().String(); cpu != "2" {
		t.Errorf("pod requests %s CPU, want the 2 cores over all nodes", cpu)
	}
	if memory := requests.Memory(); memory.Cmp(*variant.MemoryRequest) != 0 {
		t.Errorf("pod requests %s memory, want the variant's %s", memory, variant.MemoryRequest)
	}
	if got := recommendedCPUBySize(t, ns, "DaemonSet", "agent"); !maps.Equal(got, map[string]float64{"": 2, smallNodes: 2}) {
		t.Errorf("recommended CPU by size = %v, want the 2 cores over all nodes published for the small size", got)
	}
}

// On a cluster of one node size, serving the variant changes nothing: every
// pod is driven to the one variant, which is the Recommendation over all
// nodes, and a pod already running that is left alone and never stale.
func TestReconcile_OnASingleNodeSizeEveryPodRunsTheAllNodesRecommendation(t *testing.T) {
	const ns = "onesize-served"
	id := identityOf(ns, "DaemonSet", "agent")
	usage := append(podUsage(0.37, 210<<20), recommender.WithOOMKills(map[string]recommender.OOM{"app": {Kills: 1, LimitBytes: 256 << 20}}))
	inputs := recommendertest.NewStaticInputs().Set(id, usage...).SetForSize(id, smallNodes, usage...)
	a, b := readyNode("a", "8", "32Gi"), readyNode("b", "8", "32Gi")
	r := reconcilerWithInputs(t, inputs, true, ongoingDaemonSets("p"), establishedDaemonSet(ns, "agent", "p"),
		&a, &b, agentPodOn(ns, "agent", "a", "100m"), agentPodOn(ns, "agent", "b", "100m"))
	r.Capacity = recommendertest.StaticCapacity{Nodes: []corev1.Node{a, b}}

	reconcileOnce(t, r, "p")

	stored := getWLRFor(t, r, ns, "DaemonSet", "agent").Status
	all, variant := stored.Containers["app"].CPURequest, stored.Variants[smallNodes].Containers["app"].CPURequest
	if all == nil || variant == nil || all.Cmp(*variant) != 0 {
		t.Fatalf("stored %v over all nodes and %v for the one size, want them equal", all, variant)
	}
	versionOf := func(pod string) string {
		var got corev1.Pod
		if err := r.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: pod}, &got); err != nil {
			t.Fatalf("get pod %s: %v", pod, err)
		}
		return got.ResourceVersion
	}
	written := map[string]string{}
	for _, pod := range []string{"agent-a", "agent-b"} {
		if got := podCPU(t, r, ns, pod); got != all.String() {
			t.Errorf("%s requests %s, want the %s every node gets", pod, got, all)
		}
		written[pod] = versionOf(pod)
	}

	reconcileOnce(t, r, "p")

	for pod, before := range written {
		if after := versionOf(pod); after != before {
			t.Errorf("%s was written again by a pass with nothing to change", pod)
		}
	}
	if stale := gaugeOf(t, "k8s_sustain_workload_stale_pods", ns, "DaemonSet", "agent"); stale != 0 {
		t.Errorf("stale pods = %v, want none", stale)
	}
}

// recommendedCPUBySize is the recommended CPU series of member kind/name in
// ns, by their node_size.
func recommendedCPUBySize(t *testing.T, ns, kind, name string) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	for _, m := range seriesForWorkload(t, "k8s_sustain_recommended_cpu_cores", ns, kind, name) {
		for _, l := range m.Label {
			if l.GetName() == "node_size" {
				out[l.GetValue()] = m.GetGauge().GetValue()
			}
		}
	}
	return out
}

// The recommended-value gauges of a DaemonSet carry its Recommendation over
// all nodes under an empty node_size and, beside it, one series per node size
// it is trusted on. A size not trusted yet has none, and a variant that goes
// takes its series with it. Every other kind has the empty node_size alone.
func TestSeries_ADaemonSetsRecommendedGaugesCarryOneSeriesPerTrustedNodeSize(t *testing.T) {
	const ns = "series-node-size"
	agent, web := identityOf(ns, "DaemonSet", "agent"), identityOf(ns, "Deployment", "web")
	inputs := recommendertest.NewStaticInputs().
		Set(agent, podUsage(2, 800<<20)...).
		SetForSize(agent, smallNodes, podUsage(0.2, 100<<20)...).
		SetForSize(agent, largeNodes, podUsage(2, 800<<20)...).
		Set(web, podUsage(0.5, 100<<20)...)
	onCreate := sustainv1alpha1.UpdateModeOnCreate
	policy := policyManaging("p", sustainv1alpha1.UpdateTypes{DaemonSet: &onCreate, Deployment: &onCreate})
	r := reconcilerWithInputs(t, inputs, true, policy, establishedDaemonSet(ns, "agent", "p"), establishedDeployment(ns, "web", "p"))
	clk := clocktesting.NewFakeClock(time.Now())
	r.Clock = clk
	r.ledger = ledger.New(clk)
	r.Capacity = recommendertest.StaticCapacity{Nodes: []corev1.Node{readyNode("small", "8", "32Gi"), readyNode("large", "64", "256Gi")}}

	reconcileOnce(t, r, "p")

	if got := recommendedCPUBySize(t, ns, "DaemonSet", "agent"); !maps.Equal(got, map[string]float64{"": 2}) {
		t.Fatalf("recommended cpu by node size = %v, want the 2 cores over all nodes alone while no size is trusted", got)
	}

	clk.Step(recommender.VariantTrustAge)
	reconcileOnce(t, r, "p")

	if got := recommendedCPUBySize(t, ns, "DaemonSet", "agent"); !maps.Equal(got, map[string]float64{"": 2, smallNodes: 0.2, largeNodes: 2}) {
		t.Errorf("recommended cpu by node size = %v, want 2 cores over all nodes, 200m on small nodes and 2 on large ones", got)
	}
	if got := gaugeValue(t, "k8s_sustain_recommended_memory_bytes", map[string]string{
		"namespace": ns, "owner_kind": "DaemonSet", "owner_name": "agent", "container": "app", "container_kind": "regular", "policy": "p", "node_size": smallNodes,
	}); got != 100<<20 {
		t.Errorf("recommended memory on small nodes = %v, want 100Mi", got)
	}
	if got := recommendedCPUBySize(t, ns, "Deployment", "web"); !maps.Equal(got, map[string]float64{"": 0.5}) {
		t.Errorf("a Deployment's recommended cpu by node size = %v, want its one value under an empty node_size", got)
	}

	inputs.Fail(agent, errors.New("prometheus down"))
	clk.Step(time.Minute)
	reconcileOnce(t, r, "p")

	if got := recommendedCPUBySize(t, ns, "DaemonSet", "agent"); !maps.Equal(got, map[string]float64{"": 2, smallNodes: 0.2, largeNodes: 2}) {
		t.Errorf("recommended cpu by node size = %v after a pass that could not compute, want what the WorkloadRecommendation still holds", got)
	}

	var stored sustainv1alpha1.Policy
	if err := r.Get(t.Context(), types.NamespacedName{Name: "p"}, &stored); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	stored.Spec.RightSizing.DaemonSetSizing = sustainv1alpha1.DaemonSetSizingAllNodes
	if err := r.Update(t.Context(), &stored); err != nil {
		t.Fatalf("update policy: %v", err)
	}
	inputs.Set(agent, podUsage(2, 800<<20)...)
	clk.Step(ledger.MaxRetryDelay)
	reconcileOnce(t, r, "p")

	if got := recommendedCPUBySize(t, ns, "DaemonSet", "agent"); !maps.Equal(got, map[string]float64{"": 2}) {
		t.Errorf("recommended cpu by node size = %v under AllNodes, want the removed variants' series gone", got)
	}
}
