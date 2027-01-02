package workload

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	smallSize = "8c-32Gi"
	largeSize = "64c-256Gi"
)

func cpuRecs(cpu string) map[string]ContainerRecommendation {
	return map[string]ContainerRecommendation{"app": {CPURequest: qtyp(cpu)}}
}

// sizedRec is the Recommendation of testMember sized per node size: 2 cores
// over all nodes, which its busiest pod, on a large node, sets, 200m on the
// small nodes and 2 cores on the large ones.
func sizedRec() Recommendation {
	return Recommendation{
		AllNodes: cpuRecs("2"),
		Variants: map[string]map[string]ContainerRecommendation{smallSize: cpuRecs("200m"), largeSize: cpuRecs("2")},
	}
}

func sizedNode(name, cpu, memory string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory),
			},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

// sizedNodes are the nodes of the cluster testMember runs on: two small, one
// large, one of a size sizedRec holds no variant of, and one reporting no
// capacity.
func sizedNodes() []client.Object {
	return []client.Object{
		sizedNode("small-a", "8", "32Gi"),
		sizedNode("small-b", "8", "32561Mi"),
		sizedNode("large", "64", "256Gi"),
		sizedNode("medium", "16", "64Gi"),
		nodeReady("unsized", corev1.ConditionTrue),
	}
}

// on is pod bound to node.
func on(node string, pod *corev1.Pod) *corev1.Pod {
	pod.Spec.NodeName = node
	return pod
}

// pinnedTo is pod not bound yet, required to land on one of nodes by a
// matchFields on metadata.name, as the DaemonSet controller pins each pod it
// creates to its node.
func pinnedTo(pod *corev1.Pod, nodes ...string) *corev1.Pod {
	pod.Status = corev1.PodStatus{Phase: corev1.PodPending}
	pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
			MatchFields: []corev1.NodeSelectorRequirement{{Key: metav1.ObjectNameField, Operator: corev1.NodeSelectorOpIn, Values: nodes}},
		}}},
	}}
	return pod
}

// sizedClient is a cluster of sizedNodes holding objs, on which a resize
// rewrites the pod and an eviction replaces it by "<name>-new" on the same
// node, carrying what sizedRec gives that node.
func sizedClient(t *testing.T, evicted *[]string, objs ...client.Object) client.Client {
	t.Helper()
	sizes := map[string]string{"small-a": smallSize, "small-b": smallSize, "large": largeSize}
	return fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(append(sizedNodes(), objs...)...).WithInterceptorFuncs(interceptor.Funcs{
		SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
			if sub != "eviction" {
				return nil
			}
			*evicted = append(*evicted, obj.GetName())
			node, _ := NodeOf(obj.(*corev1.Pod))
			return replaceEvicted(ctx, inner, obj, obj.GetName()+"-new", obj.GetUID()+"-new", sizedRec().ForNodeSize(sizes[node]))
		},
	}).Build()
}

func cpuRequestOf(t *testing.T, c client.Client, name string) string {
	t.Helper()
	var pod corev1.Pod
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, &pod); err != nil {
		t.Fatalf("get pod %s: %v", name, err)
	}
	return pod.Spec.Containers[0].Resources.Requests.Cpu().String()
}

// The Recommendation of a pod is its node size's variant, and the value over
// all nodes whenever that size holds none or is not known. A container the
// variant does not size takes its value over all nodes, and no variant is
// served by a Recommendation that holds no value over all nodes.
func TestRecommendation_ForNodeSizeIsTheVariantOrTheValueOverAllNodes(t *testing.T) {
	rec := Recommendation{
		AllNodes: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("2")}, "init": {CPURequest: qtyp("500m")}},
		Variants: map[string]map[string]ContainerRecommendation{smallSize: cpuRecs("200m"), largeSize: {}},
	}
	for _, tc := range []struct {
		name string
		rec  Recommendation
		size string
		want map[string]string
	}{
		{"a size with a variant", rec, smallSize, map[string]string{"app": "200m", "init": "500m"}},
		{"a size without a variant", rec, "16c-64Gi", map[string]string{"app": "2", "init": "500m"}},
		{"a size whose variant holds no value", rec, largeSize, map[string]string{"app": "2", "init": "500m"}},
		{"a size that is not known", rec, "", map[string]string{"app": "2", "init": "500m"}},
		{"a variant without a value over all nodes", Recommendation{Variants: rec.Variants}, smallSize, map[string]string{}},
		{"no Recommendation", Recommendation{}, smallSize, map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := map[string]string{}
			for name, r := range tc.rec.ForNodeSize(tc.size) {
				got[name] = r.CPURequest.String()
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("cpu requests = %v, want %v", got, tc.want)
			}
		})
	}
	if got := rec.AllNodes["app"].CPURequest.String(); got != "2" {
		t.Errorf("value over all nodes = %s after a variant was served, want it left at 2", got)
	}
}

// A variant is completed per resource: a resource it holds no value for is
// served from the value over all nodes, request and limit together, and one
// it holds any value for is served as the variant holds it, never mixed with
// the other's.
func TestRecommendation_ForNodeSizeCompletesAVariantPerResource(t *testing.T) {
	allNodes := ContainerRecommendation{
		CPURequest: qtyp("2"), CPULimit: qtyp("4"),
		MemoryRequest: qtyp("1Gi"), MemoryLimit: qtyp("2Gi"),
	}
	for _, tc := range []struct {
		name    string
		variant ContainerRecommendation
		want    ContainerRecommendation
	}{
		{
			"memory alone, as a live OOM kill leaves it",
			ContainerRecommendation{MemoryRequest: qtyp("240Mi"), MemoryLimit: qtyp("240Mi")},
			ContainerRecommendation{CPURequest: qtyp("2"), CPULimit: qtyp("4"), MemoryRequest: qtyp("240Mi"), MemoryLimit: qtyp("240Mi")},
		},
		{
			"CPU alone",
			ContainerRecommendation{CPURequest: qtyp("200m"), RemoveCPULimit: true},
			ContainerRecommendation{CPURequest: qtyp("200m"), RemoveCPULimit: true, MemoryRequest: qtyp("1Gi"), MemoryLimit: qtyp("2Gi")},
		},
		{
			"a request without a limit keeps none",
			ContainerRecommendation{CPURequest: qtyp("200m"), MemoryRequest: qtyp("100Mi")},
			ContainerRecommendation{CPURequest: qtyp("200m"), MemoryRequest: qtyp("100Mi")},
		},
		{
			"a limit removed alone is the variant's value",
			ContainerRecommendation{CPURequest: qtyp("200m"), RemoveMemoryLimit: true},
			ContainerRecommendation{CPURequest: qtyp("200m"), RemoveMemoryLimit: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := Recommendation{
				AllNodes: map[string]ContainerRecommendation{"app": allNodes},
				Variants: map[string]map[string]ContainerRecommendation{smallSize: {"app": tc.variant}},
			}
			if got := rec.ForNodeSize(smallSize)["app"]; !equality.Semantic.DeepEqual(got, tc.want) {
				t.Errorf("served %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A pod's node is the one it is bound to, or else the one node its required
// affinity pins it to on metadata.name. A pod that may land on more than one
// node, or names none, has no node.
func TestNodeOf(t *testing.T) {
	nameIn := func(values ...string) corev1.NodeSelectorRequirement {
		return corev1.NodeSelectorRequirement{Key: metav1.ObjectNameField, Operator: corev1.NodeSelectorOpIn, Values: values}
	}
	zone := corev1.NodeSelectorRequirement{Key: "topology.kubernetes.io/zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}
	required := func(terms ...corev1.NodeSelectorTerm) *corev1.Affinity {
		return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms},
		}}
	}
	for _, tc := range []struct {
		name     string
		nodeName string
		affinity *corev1.Affinity
		want     string
	}{
		{name: "bound to a node", nodeName: "n1", want: "n1"},
		{name: "bound to a node and pinned to another", nodeName: "n1", affinity: required(corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{nameIn("n2")}}), want: "n1"},
		{name: "pinned to one node", affinity: required(corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{nameIn("n1")}}), want: "n1"},
		{
			name: "every term pinned to the same node, beside its own expressions",
			affinity: required(
				corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{zone}, MatchFields: []corev1.NodeSelectorRequirement{nameIn("n1")}},
				corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{nameIn("n1")}},
			),
			want: "n1",
		},
		{name: "pinned to two nodes", affinity: required(corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{nameIn("n1", "n2")}})},
		{
			name: "terms pinned to different nodes",
			affinity: required(
				corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{nameIn("n1")}},
				corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{nameIn("n2")}},
			),
		},
		{
			name: "a term that names no node",
			affinity: required(
				corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{nameIn("n1")}},
				corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{zone}},
			),
		},
		{
			name: "kept away from a node",
			affinity: required(corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{
				{Key: metav1.ObjectNameField, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"n1"}},
			}}),
		},
		{name: "a required affinity without a term", affinity: required()},
		{name: "a preference alone", affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{
				Weight: 1, Preference: corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{nameIn("n1")}},
			}},
		}}},
		{name: "neither bound nor pinned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{Spec: corev1.PodSpec{NodeName: tc.nodeName, Affinity: tc.affinity}}
			if got, ok := NodeOf(pod); got != tc.want || ok != (tc.want != "") {
				t.Errorf("node = %q (%v), want %q", got, ok, tc.want)
			}
		})
	}
}

// A DaemonSet's pod counts stale against the variant of its own node's size,
// and against the Recommendation over all nodes wherever its node's size is
// not known for certain or holds no variant: a pod running its variant is not
// stale for differing from the value over all nodes, and a pod on a large
// node running a small node's variant is.
func TestApply_ADaemonSetPodIsStaleAgainstItsNodeSizesVariant(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pod       *corev1.Pod
		wantStale int
	}{
		{name: "on a small node, running the small variant", pod: on("small-a", cpuPod("p", "200m"))},
		{name: "on a small node, running the value over all nodes", pod: on("small-a", cpuPod("p", "2")), wantStale: 1},
		{name: "on a node whose memory rounds to the small size, running the small variant", pod: on("small-b", cpuPod("p", "200m"))},
		{name: "on a large node, running the large variant", pod: on("large", cpuPod("p", "2"))},
		{name: "on a large node, running the small variant", pod: on("large", cpuPod("p", "200m")), wantStale: 1},
		{name: "on a node of a size without a variant, running the value over all nodes", pod: on("medium", cpuPod("p", "2"))},
		{name: "on a node of a size without a variant, running the small variant", pod: on("medium", cpuPod("p", "200m")), wantStale: 1},
		{name: "on a node the cluster no longer holds, running the value over all nodes", pod: on("gone", cpuPod("p", "2"))},
		{name: "on a node the cluster no longer holds, running the small variant", pod: on("gone", cpuPod("p", "200m")), wantStale: 1},
		{name: "on a node reporting no capacity, running the value over all nodes", pod: on("unsized", cpuPod("p", "2"))},
		{name: "not bound yet and pinned to a small node, carrying the small variant", pod: pinnedTo(cpuPod("p", "200m"), "small-a")},
		{name: "not bound yet and pinned to a small node, carrying the value over all nodes", pod: pinnedTo(cpuPod("p", "2"), "small-a"), wantStale: 1},
		{name: "pinned to a small and a large node, carrying the value over all nodes", pod: pinnedTo(cpuPod("p", "2"), "small-a", "large")},
		{name: "pinned to a small and a large node, carrying the small variant", pod: pinnedTo(cpuPod("p", "200m"), "small-a", "large"), wantStale: 1},
		{name: "neither bound nor pinned, carrying the value over all nodes", pod: cpuPod("p", "2")},
		{name: "neither bound nor pinned, carrying the small variant", pod: cpuPod("p", "200m"), wantStale: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var evicted []string
			c := sizedClient(t, &evicted, testMember().Object, tc.pod)

			out := New(c, true).Apply(context.Background(), testMember(), sizedRec(), ApplySettings{DryRun: true})

			if want := (PodCounts{Total: 1, Stale: tc.wantStale}); out.Kind != ResultCountedOnly || !out.Counted || out.Pods != want {
				t.Errorf("result = kind %v counted %v pods %+v, want counted %+v", out.Kind, out.Counted, out.Pods, want)
			}
		})
	}
}

// A variant that sizes none of the member's containers is no variant for its
// pods, and a Recommendation with variants and no value over all nodes
// applies nothing.
func TestApply_AVariantIsNarrowedToTheMembersContainers(t *testing.T) {
	var evicted []string
	c := sizedClient(t, &evicted, testMember().Object, on("small-a", cpuPod("p", "2")))
	rec := sizedRec()
	rec.Variants[smallSize] = map[string]ContainerRecommendation{"other": {CPURequest: qtyp("200m")}}

	out := New(c, true).Apply(context.Background(), testMember(), rec, ApplySettings{DryRun: true})
	if want := (PodCounts{Total: 1}); out.Pods != want {
		t.Errorf("pods = %+v, want the pod judged against the value over all nodes it runs: %+v", out.Pods, want)
	}

	rec.AllNodes = nil
	if out := New(c, true).Apply(context.Background(), testMember(), rec, ApplySettings{}); out.Kind != ResultIdle {
		t.Errorf("result = kind %v, want idle without a value over all nodes", out.Kind)
	}
}

// In place, each pod of a DaemonSet is resized to the variant of its own
// node's size: two pods of one DaemonSet on nodes of different sizes end on
// different requests, a pod already on its variant is left alone, and a pod
// whose node is not known gets the Recommendation over all nodes.
func TestApply_InPlace_ResizesEachPodToItsNodeSizesVariant(t *testing.T) {
	m := wanting(testMember(), 4)
	var evicted []string
	c := sizedClient(t, &evicted, m.Object,
		on("small-a", cpuPod("small-on-all-nodes", "2")),
		on("small-b", cpuPod("small-on-variant", "200m")),
		on("large", cpuPod("large-on-template", "100m")),
		on("gone", cpuPod("nowhere-on-template", "100m")),
	)

	out := New(c, true).Apply(context.Background(), m, sizedRec(), ApplySettings{})

	if out.Kind != ResultDone || len(evicted) != 0 {
		t.Fatalf("result = kind %v err %v, evicted %v; want done and nothing evicted", out.Kind, out.Err, evicted)
	}
	if want := []string{"large-on-template", "nowhere-on-template", "small-on-all-nodes"}; !slices.Equal(out.Resized, want) {
		t.Errorf("resized %v, want %v", out.Resized, want)
	}
	for name, want := range map[string]string{
		"small-on-all-nodes": "200m", "small-on-variant": "200m", "large-on-template": "2", "nowhere-on-template": "2",
	} {
		if got := cpuRequestOf(t, c, name); got != want {
			t.Errorf("%s requests %s CPU, want %s", name, got, want)
		}
	}
	if want := (PodCounts{Total: 4}); out.Pods != want {
		t.Errorf("pods = %+v, want %+v", out.Pods, want)
	}
}

// Without in-place resize, a DaemonSet's pod is evicted only for differing
// from its own node size's variant, so its replacement, admitted with that
// variant, is not evicted again. A pod running its variant stays, however far
// that is from the value over all nodes.
func TestApply_EvictsADaemonSetPodOnlyOffItsOwnVariant(t *testing.T) {
	m := wanting(testMember(), 3)
	var evicted []string
	c := sizedClient(t, &evicted, m.Object,
		on("small-a", cpuPod("small-on-all-nodes", "2")),
		on("small-b", cpuPod("small-on-variant", "200m")),
		on("large", cpuPod("large-on-variant", "2")),
	)
	p := New(c, false, testEvictionOpts()...)

	out := p.Apply(context.Background(), m, sizedRec(), ApplySettings{})

	if want := []string{"small-on-all-nodes"}; out.Kind != ResultDone || !slices.Equal(evicted, want) {
		t.Fatalf("result = kind %v err %v, evicted %v; want done and %v evicted", out.Kind, out.Err, evicted, want)
	}
	if got := cpuRequestOf(t, c, "small-on-all-nodes-new"); got != "200m" {
		t.Errorf("replacement requests %s CPU, want the small variant's 200m", got)
	}
	if want := (PodCounts{Total: 3}); out.Pods != want {
		t.Errorf("pods = %+v, want %+v", out.Pods, want)
	}

	evicted = nil
	again := p.Apply(context.Background(), m, sizedRec(), ApplySettings{})
	if again.Kind != ResultDone || len(evicted) != 0 || again.Pods != (PodCounts{Total: 3}) {
		t.Errorf("second pass = kind %v err %v, evicted %v, pods %+v; want nothing left to evict", again.Kind, again.Err, evicted, again.Pods)
	}
}

// A size becoming trusted moves its pods from the value over all nodes to
// the variant through the downsize threshold, like any other decrease.
func TestApply_ADecreaseToAVariantGoesThroughTheDownsizeThreshold(t *testing.T) {
	m := wanting(testMember(), 1)
	var evicted []string
	c := sizedClient(t, &evicted, m.Object, on("small-a", cpuPod("p", "205m")))

	out := New(c, true).Apply(context.Background(), m, sizedRec(), ApplySettings{Tolerance: tol5})

	if out.Kind != ResultDone || out.Changed() != 0 || out.Pods != (PodCounts{Total: 1}) {
		t.Errorf("result = kind %v err %v changed %d pods %+v, want the pod left at 205m and not stale", out.Kind, out.Err, out.Changed(), out.Pods)
	}
	if got := out.Suppressed[Suppression{Resource: corev1.ResourceCPU, Direction: Decrease}]; got != 1 {
		t.Errorf("suppressed CPU decreases = %d, want the one to the small variant's 200m", got)
	}
}

// Whether replacements arrive healthy is read from the pods already carrying
// their own Recommendation. A crash-looping pod on its node size's variant is
// evidence against it and holds every eviction back; one still on the value
// over all nodes is stale, and is evicted like any other.
func TestApply_HealthIsReadFromPodsCarryingTheirOwnVariant(t *testing.T) {
	t.Run("a crash-looping pod on its variant", func(t *testing.T) {
		m := wanting(testMember(), 2)
		var evicted []string
		c := sizedClient(t, &evicted, m.Object,
			on("small-a", crashLooping(cpuPod("small", "200m"))),
			on("large", cpuPod("large", "100m")),
		)

		out := New(c, false, testEvictionOpts()...).Apply(context.Background(), m, sizedRec(), ApplySettings{EvictLastReady: true})

		if out.Kind != ResultFailed || !errors.Is(out.Err, errCrashLoopBackOff) || len(evicted) != 0 {
			t.Errorf("result = kind %v err %v, evicted %v; want the crash-loop halt and nothing evicted", out.Kind, out.Err, evicted)
		}
	})
	t.Run("a crash-looping pod off its variant", func(t *testing.T) {
		m := wanting(testMember(), 2)
		var evicted []string
		c := sizedClient(t, &evicted, m.Object,
			on("small-a", crashLooping(cpuPod("small", "2"))),
			on("large", cpuPod("large", "2")),
		)

		out := New(c, false, testEvictionOpts()...).Apply(context.Background(), m, sizedRec(), ApplySettings{EvictLastReady: true})

		if want := []string{"small"}; out.Kind != ResultDone || !slices.Equal(evicted, want) {
			t.Errorf("result = kind %v err %v, evicted %v; want done and %v evicted", out.Kind, out.Err, evicted, want)
		}
	})
}

// The last Ready pod of a DaemonSet is kept from an eviction only when its
// own Recommendation calls for one: on its node size's variant there is
// nothing to withhold.
func TestApply_LastReadyPodIsJudgedAgainstItsOwnVariant(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cpu      string
		wantKept []string
		want     PodCounts
	}{
		{name: "on its variant", cpu: "200m", want: PodCounts{Total: 1}},
		{name: "on the value over all nodes", cpu: "2", wantKept: []string{"p"}, want: PodCounts{Total: 1, Stale: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := wanting(testMember(), 1)
			var evicted []string
			c := sizedClient(t, &evicted, m.Object, on("small-a", cpuPod("p", tc.cpu)))

			out := New(c, false, testEvictionOpts()...).Apply(context.Background(), m, sizedRec(), ApplySettings{})

			if out.Kind != ResultDone || len(evicted) != 0 || !slices.Equal(out.Withheld[WithheldLastReady], tc.wantKept) || out.Pods != tc.want {
				t.Errorf("result = kind %v err %v, evicted %v, kept %v, pods %+v; want kept %v and %+v",
					out.Kind, out.Err, evicted, out.Withheld[WithheldLastReady], out.Pods, tc.wantKept, tc.want)
			}
		})
	}
}

// A staged resize the kubelet will not enact is weighed against the pod's own
// Recommendation: on a small node, a pod whose staged raise to the value over
// all nodes is Infeasible is resized to its variant, which asks less and may
// fit, instead of being evicted.
func TestApply_StagedResizeIsWeighedAgainstThePodsOwnVariant(t *testing.T) {
	m := wanting(testMember(), 1)
	pod := on("small-a", cpuPod("p", "2"))
	pendingSince(pod, corev1.PodReasonInfeasible, stagedNow)
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Resources: &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
	}}}
	var acts podActions
	c := acts.client(t, append(sizedNodes(), m.Object, pod)...)
	p := New(c, true, WithClock(clocktesting.NewFakeClock(stagedNow)), WithResizeDeferredTimeout(deferredTimeout))

	out := p.Apply(context.Background(), m, sizedRec(), ApplySettings{EvictLastReady: true})

	if want := []string{"p"}; out.Kind != ResultDone || len(acts.evicted) != 0 || !slices.Equal(acts.resized, want) {
		t.Errorf("result = kind %v err %v, evicted %v, resized %v; want %v resized to its variant and nothing evicted",
			out.Kind, out.Err, acts.evicted, acts.resized, want)
	}
}

// failingNodes is a cluster whose Node reads fail with err and are counted.
func failingNodes(t *testing.T, err error, reads *int, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, w client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Node); ok {
				*reads++
				return err
			}
			return w.Get(ctx, key, obj, opts...)
		},
		SubResourceCreate: func(context.Context, client.Client, string, client.Object, client.Object, ...client.SubResourceCreateOption) error {
			t.Error("a pod was evicted")
			return nil
		},
		SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
			t.Error("a pod was resized")
			return nil
		},
	}).Build()
}

// A node that cannot be read fails the member before any pod is touched:
// judged against the Recommendation over all nodes, every pod on its variant
// would be moved away from what the webhook gives its replacement. A dry run
// counts nothing instead.
func TestApply_UnreadableNodeFailsTheMemberAndTouchesNoPod(t *testing.T) {
	unreadable := errors.New("node informer not synced")
	m := wanting(testMember(), 1)
	reads := 0
	c := failingNodes(t, unreadable, &reads, m.Object, on("small-a", cpuPod("p", "200m")))

	out := New(c, true).Apply(context.Background(), m, sizedRec(), ApplySettings{})
	if out.Kind != ResultFailed || out.Step != StepPatch || !errors.Is(out.Err, unreadable) || out.Counted {
		t.Errorf("result = kind %v step %q err %v counted %v, want failed at %q on the node read, uncounted", out.Kind, out.Step, out.Err, out.Counted, StepPatch)
	}

	dry := New(c, true).Apply(context.Background(), m, sizedRec(), ApplySettings{DryRun: true})
	if dry.Kind != ResultCountedOnly || dry.Counted || dry.Err != nil {
		t.Errorf("dry run = kind %v counted %v err %v, want nothing counted and no failure", dry.Kind, dry.Counted, dry.Err)
	}
}

// A Recommendation without variants, which is every kind's but a DaemonSet
// sized per node size, reads no node.
func TestApply_WithoutVariantsReadsNoNode(t *testing.T) {
	m := wanting(testMember(), 1)
	reads := 0
	c := failingNodes(t, errors.New("unreadable"), &reads, m.Object, on("small-a", cpuPod("p", "2")))

	out := New(c, true).Apply(context.Background(), m, Recommendation{AllNodes: cpuRecs("2")}, ApplySettings{})

	if out.Kind != ResultDone || reads != 0 || out.Pods != (PodCounts{Total: 1}) {
		t.Errorf("result = kind %v err %v pods %+v after %d node reads, want done without reading a node", out.Kind, out.Err, out.Pods, reads)
	}
}
