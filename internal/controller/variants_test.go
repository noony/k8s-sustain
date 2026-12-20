package controller

import (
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

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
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
