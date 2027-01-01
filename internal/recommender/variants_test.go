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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/inventory"
	"github.com/noony/k8s-sustain/internal/oomwatch"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/recommender/recommendertest"
)

const (
	smallSize = "8c-32Gi"
	largeSize = "64c-256Gi"
)

var agentKey = promclient.WorkloadIdentity{Namespace: "kube-system", OwnerKind: "DaemonSet", OwnerName: "agent"}

// sizedNode is a Ready node of capacity cpu and memory, all of it
// allocatable.
func sizedNode(name, cpu, memory string) corev1.Node {
	rl := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Capacity: rl, Allocatable: rl,
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

// daemonPod is a running pod of the DaemonSet owner on nodeName, requesting
// cpu and memory.
func daemonPod(nodeName string, owner types.UID, cpu, memory string) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "kube-system", Name: string(owner) + "-" + nodeName,
			OwnerReferences: []metav1.OwnerReference{{Kind: "DaemonSet", Name: string(owner), UID: owner, Controller: ptr.To(true)}},
		},
		Spec: corev1.PodSpec{NodeName: nodeName, Containers: []corev1.Container{{Name: "main", Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)},
		}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

// twoSizes is a cluster of one small and one large node.
func twoSizes() recommendertest.StaticCapacity {
	return recommendertest.StaticCapacity{Nodes: []corev1.Node{sizedNode("small", "8", "32Gi"), sizedNode("large", "64", "256Gi")}}
}

// agent is the DaemonSet identity kube-system/agent, with container app,
// old enough for a Recommendation, whose WorkloadRecommendation holds a
// variant first seen at each of since.
func agent(since map[string]time.Time) *inventory.Identity {
	id := &inventory.Identity{
		Key:        agentKey,
		Members:    []inventory.Member{{Object: &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "agent", UID: "agent"}}}},
		Containers: named("app"),
		Since:      fitInstant.Add(-24 * time.Hour),
	}
	if since != nil {
		id.Recommendation = &sustainv1alpha1.WorkloadRecommendation{Status: sustainv1alpha1.WorkloadRecommendationStatus{
			Variants: map[string]sustainv1alpha1.RecommendationVariant{},
		}}
		for size, at := range since {
			id.Recommendation.Status.Variants[size] = sustainv1alpha1.RecommendationVariant{Since: metav1.NewTime(at)}
		}
	}
	return id
}

func usage(cores, mebibytes float64) []recommender.InputsOption {
	return []recommender.InputsOption{
		recommender.WithCPUUsage(promclient.ContainerValues{"app": cores}),
		recommender.WithMemoryUsage(promclient.ContainerValues{"app": mebibytes * mi}),
	}
}

func assembleAgent(t *testing.T, nodes recommender.Capacity, inputs recommender.InputsFetcher, spec sustainv1alpha1.RightSizingSpec, id *inventory.Identity) recommender.Assembled {
	t.Helper()
	a := recommender.Assemble(context.Background(), inputs, unscaled{}, nodes, recommendertest.StaticBounds{},
		func() time.Time { return fitInstant }, spec, []*inventory.Identity{id})[0]
	if a.Err != nil {
		t.Fatalf("assemble: %v", a.Err)
	}
	return a
}

func variantOf(t *testing.T, a recommender.Assembled, size string) recommender.Variant {
	t.Helper()
	if a.Variants == nil {
		t.Fatalf("no variants, want one for %s", size)
	}
	for _, v := range a.Variants.BySize {
		if v.NodeSize == size {
			return v
		}
	}
	t.Fatalf("variants = %+v, want one for %s", a.Variants.BySize, size)
	return recommender.Variant{}
}

var trusted = map[string]time.Time{smallSize: fitInstant.Add(-recommender.VariantTrustAge), largeSize: fitInstant.Add(-recommender.VariantTrustAge)}

// windows is headroom(50) with the CPU and memory windows given.
func windows(cpu, memory string) sustainv1alpha1.RightSizingSpec {
	spec := headroom(50)
	spec.ResourcesConfigs.CPU.Window, spec.ResourcesConfigs.Memory.Window = cpu, memory
	return spec
}

// A DaemonSet gets, beside its Request over all nodes, one Request per node
// size it has inputs for, each computed from that size's inputs alone under
// the same settings: the busiest pod on the large nodes no longer sizes the
// pods on the small ones. The fetch is asked for inputs per node size, and
// told how many sizes the cluster has.
func TestVariants_OnePerNodeSizeOnItsOwnInputs(t *testing.T) {
	inputs := recommendertest.NewStaticInputs().
		Set(agentKey, usage(2, 800)...).
		SetForSize(agentKey, smallSize, usage(0.2, 100)...).
		SetForSize(agentKey, largeSize, usage(2, 800)...)

	a := assembleAgent(t, twoSizes(), inputs, headroom(50), agent(trusted))

	all := recommender.Compute(a.Request)
	wantQuantity(t, "all-nodes cpu request", all.Recs["app"].CPURequest, "3")
	wantQuantity(t, "all-nodes memory request", all.Recs["app"].MemoryRequest, "1200Mi")
	if got := []string{a.Variants.BySize[0].NodeSize, a.Variants.BySize[1].NodeSize}; !slices.Equal(got, []string{largeSize, smallSize}) {
		t.Fatalf("variants of %v, want one per size, sorted", got)
	}
	small := recommender.Compute(variantOf(t, a, smallSize).Request)
	if small.Outcome != recommender.Recommended {
		t.Fatalf("small outcome = %v, want Recommended", small.Outcome)
	}
	wantQuantity(t, "small cpu request", small.Recs["app"].CPURequest, "300m")
	wantQuantity(t, "small memory request", small.Recs["app"].MemoryRequest, "150Mi")
	wantQuantity(t, "small cpu limit", small.Recs["app"].CPULimit, "300m")
	large := recommender.Compute(variantOf(t, a, largeSize).Request)
	wantQuantity(t, "large cpu request", large.Recs["app"].CPURequest, "3")
	wantQuantity(t, "large memory request", large.Recs["app"].MemoryRequest, "1200Mi")

	if want := []string{largeSize, smallSize}; !slices.Equal(a.Variants.Present, want) {
		t.Errorf("sizes present = %v, want %v", a.Variants.Present, want)
	}
	if reqs := inputs.Calls()[0].Requests; len(reqs) != 1 || reqs[0].NodeSizes != 2 {
		t.Errorf("fetched %+v, want the DaemonSet asked for per node size, counted at the cluster's 2 sizes", reqs)
	}
}

// Each variant gets the surge of its own node size: a level held on the large
// nodes raises their variant and the all-nodes value, not the small nodes'.
func TestVariants_EachHasItsOwnSurge(t *testing.T) {
	surge := recommender.WithCPUSurge(promclient.ContainerValues{"app": 4})
	inputs := recommendertest.NewStaticInputs().
		Set(agentKey, append(usage(2, 800), surge)...).
		SetForSize(agentKey, smallSize, usage(0.2, 100)...).
		SetForSize(agentKey, largeSize, append(usage(2, 800), surge)...)

	a := assembleAgent(t, twoSizes(), inputs, headroom(50), agent(trusted))

	wantQuantity(t, "all-nodes cpu request", recommender.Compute(a.Request).Recs["app"].CPURequest, "6")
	wantQuantity(t, "large cpu request", recommender.Compute(variantOf(t, a, largeSize).Request).Recs["app"].CPURequest, "6")
	wantQuantity(t, "small cpu request", recommender.Compute(variantOf(t, a, smallSize).Request).Recs["app"].CPURequest, "300m")
}

// On a cluster of one node size a DaemonSet's one variant is its all-nodes
// Recommendation: the same inputs through the same chain.
func TestVariants_ASingleSizeEqualsTheAllNodesRecommendation(t *testing.T) {
	oom := recommender.WithOOMKills(map[string]recommender.OOM{"app": {Kills: 1, LimitBytes: 256 * mi}})
	values := append(usage(0.37, 210), oom)
	inputs := recommendertest.NewStaticInputs().Set(agentKey, values...).SetForSize(agentKey, smallSize, values...)
	nodes := recommendertest.StaticCapacity{Nodes: []corev1.Node{sizedNode("a", "8", "32Gi"), sizedNode("b", "8", "32Gi")}}

	a := assembleAgent(t, nodes, inputs, headroom(20), agent(trusted))

	if len(a.Variants.BySize) != 1 {
		t.Fatalf("variants = %+v, want the one size's", a.Variants.BySize)
	}
	all, variant := recommender.Compute(a.Request), recommender.Compute(a.Variants.BySize[0].Request)
	if variant.Outcome != recommender.Recommended || all.Outcome != recommender.Recommended {
		t.Fatalf("outcomes = %v and %v, want both Recommended", all.Outcome, variant.Outcome)
	}
	for _, q := range []struct {
		what         string
		all, variant *resource.Quantity
	}{
		{"cpu request", all.Recs["app"].CPURequest, variant.Recs["app"].CPURequest},
		{"memory request", all.Recs["app"].MemoryRequest, variant.Recs["app"].MemoryRequest},
		{"cpu limit", all.Recs["app"].CPULimit, variant.Recs["app"].CPULimit},
		{"memory limit", all.Recs["app"].MemoryLimit, variant.Recs["app"].MemoryLimit},
	} {
		if q.all == nil || q.variant == nil || q.all.Cmp(*q.variant) != 0 {
			t.Errorf("%s = %v over all nodes and %v for the one size, want them equal", q.what, q.all, q.variant)
		}
	}
}

// A size is dated by when the DaemonSet first had inputs for it: the time its
// stored variant records, or the instant of the Request for a size it stores
// none of. It is Too young until that is 4 hours old, or as old as the longer
// of the Policy's CPU and memory windows when that is shorter, and never
// sooner than a workload is trusted, whatever the DaemonSet's own age.
func TestVariants_ASizeIsTooYoungUntilItsFirstInputsAreOldEnough(t *testing.T) {
	seen := func(ago time.Duration) map[string]time.Time {
		return map[string]time.Time{smallSize: fitInstant.Add(-ago)}
	}
	cases := []struct {
		name      string
		spec      sustainv1alpha1.RightSizingSpec
		stored    map[string]time.Time
		wantSince time.Time
		want      recommender.Outcome
	}{
		{"a size the DaemonSet stores no variant of", headroom(50), nil, fitInstant, recommender.TooYoung},
		{"another size's variant only", headroom(50), map[string]time.Time{largeSize: fitInstant.Add(-24 * time.Hour)}, fitInstant, recommender.TooYoung},
		{"default windows, seen as long as a workload must be", headroom(50), seen(recommender.MinWorkloadAge), fitInstant.Add(-recommender.MinWorkloadAge), recommender.TooYoung},
		{"default windows, seen a minute short of 4 hours", headroom(50), seen(4*time.Hour - time.Minute), fitInstant.Add(-4*time.Hour + time.Minute), recommender.TooYoung},
		{"default windows, seen 4 hours", headroom(50), seen(4 * time.Hour), fitInstant.Add(-4 * time.Hour), recommender.Recommended},
		{"windows over 4 hours, seen 4 hours", windows("6h", "12h"), seen(4 * time.Hour), fitInstant.Add(-4 * time.Hour), recommender.Recommended},
		{"longest window 1h, seen 59 minutes", windows("30m", "1h"), seen(59 * time.Minute), fitInstant.Add(-59 * time.Minute), recommender.TooYoung},
		{"longest window 1h, seen 1 hour", windows("1h", "30m"), seen(time.Hour), fitInstant.Add(-time.Hour), recommender.Recommended},
		{"one window 1h, the other the default, seen 1 hour", windows("1h", ""), seen(time.Hour), fitInstant.Add(-time.Hour), recommender.TooYoung},
		{"windows of 5m, seen 9 minutes", windows("5m", "5m"), seen(9 * time.Minute), fitInstant.Add(-9 * time.Minute), recommender.TooYoung},
		{"windows of 5m, seen 10 minutes", windows("5m", "5m"), seen(10 * time.Minute), fitInstant.Add(-10 * time.Minute), recommender.Recommended},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inputs := recommendertest.NewStaticInputs().Set(agentKey, usage(2, 800)...).SetForSize(agentKey, smallSize, usage(0.2, 100)...)

			a := assembleAgent(t, twoSizes(), inputs, tc.spec, agent(tc.stored))

			small := variantOf(t, a, smallSize)
			if !small.Since.Equal(tc.wantSince) {
				t.Errorf("since = %v, want %v", small.Since, tc.wantSince)
			}
			if got := recommender.Compute(small.Request).Outcome; got != tc.want {
				t.Errorf("outcome = %v, want %v", got, tc.want)
			}
			if got := recommender.Compute(a.Request).Outcome; got != recommender.Recommended {
				t.Errorf("all-nodes outcome = %v, want Recommended: the DaemonSet itself is old", got)
			}
		})
	}
}

// Only a variant waits longer than a workload: an identity that is not a
// DaemonSet, a DaemonSet sized over all nodes, and a DaemonSet's own value
// over all nodes are all trusted at the minimum workload age, where the
// DaemonSet's sizes, seen as long, are not.
func TestVariants_OnlyAVariantWaitsLongerThanAWorkload(t *testing.T) {
	aged := func(kind string, age time.Duration) *inventory.Identity {
		id := agent(map[string]time.Time{smallSize: fitInstant.Add(-age)})
		id.Key.OwnerKind = kind
		id.Since = fitInstant.Add(-age)
		return id
	}
	allNodes := headroom(50)
	allNodes.DaemonSetSizing = sustainv1alpha1.DaemonSetSizingAllNodes
	cases := []struct {
		name string
		spec sustainv1alpha1.RightSizingSpec
		id   *inventory.Identity
		want recommender.Outcome
	}{
		{"a StatefulSet a minute short", headroom(50), aged("StatefulSet", recommender.MinWorkloadAge-time.Minute), recommender.TooYoung},
		{"a StatefulSet", headroom(50), aged("StatefulSet", recommender.MinWorkloadAge), recommender.Recommended},
		{"a DaemonSet sized over all nodes", allNodes, aged("DaemonSet", recommender.MinWorkloadAge), recommender.Recommended},
		{"a DaemonSet sized per node size", headroom(50), aged("DaemonSet", recommender.MinWorkloadAge), recommender.Recommended},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inputs := recommendertest.NewStaticInputs().Set(tc.id.Key, usage(2, 800)...).SetForSize(tc.id.Key, smallSize, usage(0.2, 100)...)

			a := assembleAgent(t, twoSizes(), inputs, tc.spec, tc.id)

			if got := recommender.Compute(a.Request).Outcome; got != tc.want {
				t.Errorf("outcome = %v, want %v", got, tc.want)
			}
			if a.Variants == nil {
				return
			}
			if got := recommender.Compute(variantOf(t, a, smallSize).Request).Outcome; got != recommender.TooYoung {
				t.Errorf("the size's outcome = %v, want TooYoung: seen as long as the DaemonSet, it waits longer", got)
			}
		})
	}
}

// A size whose stored variant holds no first-seen time had no data on the
// last pass: it is dated from this one, its data's return, and is Too young
// however long the DaemonSet has existed. An OOM kill on its nodes excuses
// it, as it does a new size.
func TestVariants_ASizeWhoseDataReturnsIsDatedFromItsReturn(t *testing.T) {
	killed := recommender.WithOOMKills(map[string]recommender.OOM{"app": {Kills: 1, LimitBytes: 200 * mi}})
	inputs := recommendertest.NewStaticInputs().
		Set(agentKey, usage(2, 800)...).
		SetForSize(agentKey, smallSize, usage(0.2, 100)...).
		SetForSize(agentKey, largeSize, append(usage(2, 100), killed)...)

	a := assembleAgent(t, twoSizes(), inputs, headroom(0), agent(map[string]time.Time{smallSize: {}, largeSize: {}}))

	small, large := variantOf(t, a, smallSize), variantOf(t, a, largeSize)
	if !small.Since.Equal(fitInstant) || !large.Since.Equal(fitInstant) {
		t.Errorf("since = %v and %v, want both %v, the instant their data returned", small.Since, large.Since, fitInstant)
	}
	if got := recommender.Compute(small.Request).Outcome; got != recommender.TooYoung {
		t.Errorf("small outcome = %v, want TooYoung", got)
	}
	killedSize := recommender.Compute(large.Request)
	if killedSize.Outcome != recommender.Recommended {
		t.Fatalf("outcome of the size with a kill = %v, want Recommended", killedSize.Outcome)
	}
	wantQuantity(t, "memory request of the size with a kill", killedSize.Recs["app"].MemoryRequest, "240Mi")
}

// An OOM kill on the nodes of one size excuses that size's age and floors
// that size's memory, and leaves the other sizes, seen as long, Too young:
// the kills of each size are its own evidence.
func TestVariants_AnOOMKillCountsForItsOwnSize(t *testing.T) {
	killed := recommender.WithOOMKills(map[string]recommender.OOM{"app": {Kills: 2, LimitBytes: 200 * mi}})
	inputs := recommendertest.NewStaticInputs().
		Set(agentKey, append(usage(2, 800), killed)...).
		SetForSize(agentKey, smallSize, append(usage(0.2, 100), killed)...).
		SetForSize(agentKey, largeSize, usage(2, 800)...)

	seenAnHour := map[string]time.Time{smallSize: fitInstant.Add(-time.Hour), largeSize: fitInstant.Add(-time.Hour)}

	a := assembleAgent(t, twoSizes(), inputs, headroom(0), agent(seenAnHour))

	small := recommender.Compute(variantOf(t, a, smallSize).Request)
	if small.Outcome != recommender.Recommended {
		t.Fatalf("small outcome = %v, want Recommended: its kill excuses its age", small.Outcome)
	}
	wantQuantity(t, "small memory request", small.Recs["app"].MemoryRequest, "240Mi")
	if got := recommender.Compute(variantOf(t, a, largeSize).Request).Outcome; got != recommender.TooYoung {
		t.Errorf("large outcome = %v, want TooYoung: no kill happened on its nodes", got)
	}
	wantQuantity(t, "all-nodes memory request", recommender.Compute(a.Request).Recs["app"].MemoryRequest, "800Mi")
}

// Only a DaemonSet whose Policy sizes it per node size has variants: under
// AllNodes, and for every other kind, the fetch is not asked for inputs per
// node size, the nodes' sizes are not read and the Request is the only one.
func TestVariants_OnlyADaemonSetSizedPerNodeSize(t *testing.T) {
	allNodes := headroom(50)
	allNodes.DaemonSetSizing = sustainv1alpha1.DaemonSetSizingAllNodes
	statefulSet := agent(trusted)
	statefulSet.Key.OwnerKind = "StatefulSet"
	cases := []struct {
		name string
		spec sustainv1alpha1.RightSizingSpec
		id   *inventory.Identity
	}{
		{"daemonSetSizing: AllNodes", allNodes, agent(trusted)},
		{"a StatefulSet", headroom(50), statefulSet},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inputs := recommendertest.NewStaticInputs().Set(tc.id.Key, usage(2, 800)...).SetForSize(tc.id.Key, smallSize, usage(0.2, 100)...)
			unreadable := recommendertest.StaticCapacity{Err: errors.New("sizes must not be read")}
			unfitted := tc.spec
			unfitted.NodeFit = sustainv1alpha1.NodeFitDisabled

			a := assembleAgent(t, unreadable, inputs, unfitted, tc.id)

			if a.Variants != nil {
				t.Errorf("variants = %+v, want none", a.Variants)
			}
			if reqs := inputs.Calls()[0].Requests; reqs[0].NodeSizes != 0 {
				t.Errorf("fetched %+v, want no inputs per node size asked for", reqs)
			}
			wantQuantity(t, "cpu request", recommender.Compute(a.Request).Recs["app"].CPURequest, "3")
		})
	}
}

// A variant is fitted to the nodes of its own size: to the tightest of them
// once the other DaemonSets' pods there are served, less the margin, the
// DaemonSet's own pods taking nothing from it; it has no candidate nodes to
// record. The Request over all nodes stays unfitted, and so does every
// variant under nodeFit: Disabled.
func TestVariants_EachIsFittedToItsOwnSize(t *testing.T) {
	nodes := recommendertest.StaticCapacity{
		Nodes: []corev1.Node{sizedNode("small-a", "8", "32Gi"), sizedNode("small-b", "8", "32Gi"), sizedNode("large", "64", "256Gi")},
		Pods: []corev1.Pod{
			daemonPod("small-a", "agent", "2", "4Gi"),
			daemonPod("small-a", "logs", "1", "1Gi"),
			daemonPod("small-b", "agent", "2", "4Gi"),
			daemonPod("small-b", "logs", "3", "2Gi"),
			daemonPod("large", "agent", "2", "4Gi"),
		},
	}
	inputs := func() *recommendertest.StaticInputs {
		return recommendertest.NewStaticInputs().
			Set(agentKey, usage(40, 100)...).
			SetForSize(agentKey, smallSize, usage(4, 100)...).
			SetForSize(agentKey, largeSize, usage(40, 100)...)
	}

	a := assembleAgent(t, nodes, inputs(), headroom(50), agent(trusted))

	small := recommender.Compute(variantOf(t, a, smallSize).Request)
	wantQuantity(t, "small cpu request", small.Recs["app"].CPURequest, "4950m")
	fit := small.Traces["app"].CPU.Request[len(small.Traces["app"].CPU.Request)-1]
	if want := map[string]string{"capacity": "4950m", "podRequest": "6"}; fit.Stage != "nodeFit" || !maps.Equal(fit.Facts, want) {
		t.Errorf("small's last cpu stage = %+v, want a node fit with %v: the 5 cores small-b leaves beside the logs DaemonSet, less 1%%", fit, want)
	}
	large := recommender.Compute(variantOf(t, a, largeSize).Request)
	wantQuantity(t, "large cpu request", large.Recs["app"].CPURequest, "60")
	wantNoFit(t, large)
	all := recommender.Compute(a.Request)
	wantQuantity(t, "all-nodes cpu request", all.Recs["app"].CPURequest, "60")
	wantNoFit(t, all)

	disabled := headroom(50)
	disabled.NodeFit = sustainv1alpha1.NodeFitDisabled
	unfitted := recommender.Compute(variantOf(t, assembleAgent(t, nodes, inputs(), disabled, agent(trusted)), smallSize).Request)
	wantQuantity(t, "small cpu request under nodeFit: Disabled", unfitted.Recs["app"].CPURequest, "6")
	wantNoFit(t, unfitted)
}

// When the nodes cannot be read the DaemonSet still gets the variants its
// inputs hold, unfitted, no size is known present, and the fetch counts one
// size.
func TestVariants_AFailedNodeReadLeavesThemUnfitted(t *testing.T) {
	inputs := recommendertest.NewStaticInputs().Set(agentKey, usage(40, 100)...).SetForSize(agentKey, smallSize, usage(40, 100)...)
	nodes := recommendertest.StaticCapacity{Err: errors.New("nodes is forbidden")}

	a := assembleAgent(t, nodes, inputs, headroom(50), agent(trusted))

	small := recommender.Compute(variantOf(t, a, smallSize).Request)
	wantQuantity(t, "small cpu request", small.Recs["app"].CPURequest, "60")
	wantNoFit(t, small)
	if len(a.Variants.Present) != 0 {
		t.Errorf("sizes present = %v, want none known", a.Variants.Present)
	}
	if reqs := inputs.Calls()[0].Requests; reqs[0].NodeSizes != 1 {
		t.Errorf("fetched %+v, want per node size, counted at one size", reqs)
	}
}

// A DaemonSet with no inputs for any size is still sized per node size: it
// holds no variant, and its Request over all nodes is computed as ever.
func TestVariants_NoneWithoutInputsPerSize(t *testing.T) {
	inputs := recommendertest.NewStaticInputs().Set(agentKey, usage(2, 800)...)

	a := assembleAgent(t, twoSizes(), inputs, headroom(50), agent(nil))

	if a.Variants == nil || len(a.Variants.BySize) != 0 {
		t.Errorf("variants = %+v, want the DaemonSet sized per node size with none yet", a.Variants)
	}
	wantQuantity(t, "all-nodes cpu request", recommender.Compute(a.Request).Recs["app"].CPURequest, "3")
}

// sizedKills is an oomwatch.Source holding one identity's kills on every
// node and, per node size, those on nodes of that size.
type sizedKills struct {
	all    map[string]*oomwatch.OOMRecord
	bySize map[string]map[string]*oomwatch.OOMRecord
}

func (s sizedKills) ByWorkload(promclient.WorkloadIdentity) map[string]*oomwatch.OOMRecord {
	return s.all
}

func (s sizedKills) BySize(promclient.WorkloadIdentity) map[string]map[string]*oomwatch.OOMRecord {
	return s.bySize
}

// A kill the OOM watcher saw counts for the size of the node it happened on
// and for the Request over all nodes, not for the other sizes. A size the
// rules hold nothing of yet gets its inputs from the kill alone.
func TestVariants_ALiveKillCountsForItsNodesSizeAndForAllNodes(t *testing.T) {
	kill := &oomwatch.OOMRecord{Container: "app", ObservedAt: fitInstant.Add(-time.Minute), TerminatedAt: fitInstant.Add(-time.Minute), OOMLimitBytes: 200 << 20}
	stale := &oomwatch.OOMRecord{Container: "app", ObservedAt: fitInstant.Add(-time.Hour), TerminatedAt: fitInstant.Add(-time.Hour), OOMLimitBytes: 200 << 20}
	static := recommendertest.NewStaticInputs().
		Set(agentKey, usage(2, 100)...).
		SetForSize(agentKey, smallSize, usage(0.2, 100)...).
		SetForSize(agentKey, largeSize, usage(2, 100)...)
	live := recommender.WithLiveOOMs(static, sizedKills{
		all: map[string]*oomwatch.OOMRecord{"app": kill},
		bySize: map[string]map[string]*oomwatch.OOMRecord{
			smallSize:  {"app": kill},
			"4c-16Gi":  {"app": kill},
			"2c-8Gi":   {"app": stale},
			"16c-64Gi": nil,
		},
	})

	a := assembleAgent(t, twoSizes(), live, headroom(0), agent(trusted))

	wantQuantity(t, "small memory request", recommender.Compute(variantOf(t, a, smallSize).Request).Recs["app"].MemoryRequest, "240Mi")
	wantQuantity(t, "large memory request", recommender.Compute(variantOf(t, a, largeSize).Request).Recs["app"].MemoryRequest, "100Mi")
	wantQuantity(t, "all-nodes memory request", recommender.Compute(a.Request).Recs["app"].MemoryRequest, "240Mi")
	fresh := recommender.Compute(variantOf(t, a, "4c-16Gi").Request)
	if fresh.Outcome != recommender.Recommended {
		t.Fatalf("outcome of the size known by its kill alone = %v, want Recommended", fresh.Outcome)
	}
	wantQuantity(t, "memory request of the size known by its kill alone", fresh.Recs["app"].MemoryRequest, "240Mi")
	if len(a.Variants.BySize) != 3 {
		t.Errorf("variants = %+v, want none for a size whose only kill is past the live window", a.Variants.BySize)
	}
}
