package webhook

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/config"
	"github.com/noony/k8s-sustain/internal/governance"
)

const (
	smallNodes  = "8c-32Gi"
	mediumNodes = "16c-64Gi"
	largeNodes  = "64c-256Gi"
)

// daemonSetPolicy is Policy p managing DaemonSets.
func daemonSetPolicy() *sustainv1alpha1.Policy {
	p := basicPolicy("p", sustainv1alpha1.UpdateModeOnCreate)
	mode := sustainv1alpha1.UpdateModeOnCreate
	p.Spec.RightSizing.Update.Types = sustainv1alpha1.UpdateTypes{DaemonSet: &mode}
	return p
}

// agentPod is a pod of DaemonSet agent in namespace default, opting into p,
// neither bound nor pinned to a node.
func agentPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default", Name: "agent-x7k2p",
			Annotations: map[string]string{sustainv1alpha1.PolicyAnnotation: "p"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "DaemonSet", Name: "agent", UID: "agent-uid", Controller: ptr.To(true),
			}},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
	}
}

// pinnedTo is agentPod as the DaemonSet controller creates it for nodes: not
// bound, required to land there by a matchFields on metadata.name.
func pinnedTo(nodes ...string) *corev1.Pod {
	pod := agentPod()
	pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
			MatchFields: []corev1.NodeSelectorRequirement{{Key: metav1.ObjectNameField, Operator: corev1.NodeSelectorOpIn, Values: nodes}},
		}}},
	}}
	return pod
}

func boundTo(node string) *corev1.Pod {
	pod := agentPod()
	pod.Spec.NodeName = node
	return pod
}

// agentWLR is DaemonSet agent's WorkloadRecommendation, computed by p just
// now: 2 cores over all nodes, a variant of 200m on small nodes and of 1500m
// on large ones, and the medium size seen and not trusted yet. f is applied
// to it.
func agentWLR(f func(*sustainv1alpha1.WorkloadRecommendation)) *sustainv1alpha1.WorkloadRecommendation {
	w := freshWLR("DaemonSet", "default", "agent", map[string]sustainv1alpha1.ContainerRecommendation{"app": wlrRec("2", "800Mi")})
	seen := metav1.NewTime(time.Now().Add(-time.Hour))
	variant := func(cpu, memory string) sustainv1alpha1.RecommendationVariant {
		return sustainv1alpha1.RecommendationVariant{
			Since: seen, LastSeen: seen,
			Containers: map[string]sustainv1alpha1.ContainerRecommendation{"app": wlrRec(cpu, memory)},
		}
	}
	w.Status.Variants = map[string]sustainv1alpha1.RecommendationVariant{
		smallNodes:  variant("200m", "100Mi"),
		largeNodes:  variant("1500m", "700Mi"),
		mediumNodes: {Since: seen, LastSeen: seen},
	}
	withSnapshot(w)
	if f != nil {
		f(w)
	}
	return w
}

func node(name, cpu, memory string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Capacity: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory),
		}},
	}
}

// sizedCluster holds Policy p, DaemonSet agent's WorkloadRecommendation as
// wlr leaves it, and a node of each size it knows, one of a size it holds no
// variant of, and one reporting no capacity.
func sizedCluster(wlr func(*sustainv1alpha1.WorkloadRecommendation), funcs interceptor.Funcs) client.Client {
	return sizedClusterUnder(daemonSetPolicy(), wlr, funcs)
}

func sizedClusterUnder(policy *sustainv1alpha1.Policy, wlr func(*sustainv1alpha1.WorkloadRecommendation), funcs interceptor.Funcs) client.Client {
	return fake.NewClientBuilder().WithScheme(config.Scheme()).
		WithObjects(policy, agentWLR(wlr),
			node("small", "8", "32561Mi"), node("medium", "16", "64Gi"), node("large", "64", "256Gi"),
			node("tiny", "2", "4Gi"), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "unsized"}}).
		WithStatusSubresource(&sustainv1alpha1.WorkloadRecommendation{}).
		WithInterceptorFuncs(funcs).Build()
}

// A DaemonSet's pod is injected the variant of the size of the node it is
// bound for, read from the Node cache, and the Recommendation over all nodes
// whenever that size is not known for certain or holds no trusted variant: a
// pod given another size's variant would be under-sized. A variant is served
// under the rules of the Recommendation it comes with, and the reasons an
// admission ends on are the ones it always had.
func TestDecide_ADaemonSetPodGetsItsNodeSizesVariant(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pod      *corev1.Pod
		wlr      func(*sustainv1alpha1.WorkloadRecommendation)
		funcs    interceptor.Funcs
		reason   reason
		source   string
		nodeSize string
		writes   []string
	}{
		{name: "pinned to a small node", pod: pinnedTo("small"), reason: reasonInjected, source: RecSourceHit, nodeSize: smallNodes, writes: []string{"app=200m"}},
		{name: "bound to a small node", pod: boundTo("small"), reason: reasonInjected, source: RecSourceHit, nodeSize: smallNodes, writes: []string{"app=200m"}},
		{name: "pinned to a large node", pod: pinnedTo("large"), reason: reasonInjected, source: RecSourceHit, nodeSize: largeNodes, writes: []string{"app=1500m"}},
		{name: "pinned to a node the cache does not hold", pod: pinnedTo("joining"), reason: reasonInjected, source: RecSourceHit, writes: []string{"app=2"}},
		{name: "neither bound nor pinned", pod: agentPod(), reason: reasonInjected, source: RecSourceHit, writes: []string{"app=2"}},
		{name: "pinned to a small and a large node", pod: pinnedTo("small", "large"), reason: reasonInjected, source: RecSourceHit, writes: []string{"app=2"}},
		{name: "pinned to a node whose size is not trusted yet", pod: pinnedTo("medium"), reason: reasonInjected, source: RecSourceHit, writes: []string{"app=2"}},
		{name: "pinned to a node of a size without a variant", pod: pinnedTo("tiny"), reason: reasonInjected, source: RecSourceHit, writes: []string{"app=2"}},
		{name: "pinned to a node reporting no capacity", pod: pinnedTo("unsized"), reason: reasonInjected, source: RecSourceHit, writes: []string{"app=2"}},
		{
			name: "pinned to a small node the cache cannot be read for", pod: pinnedTo("small"), funcs: failGet[*corev1.Node](),
			reason: reasonInjected, source: RecSourceHit, writes: []string{"app=2"},
		},
		{
			name: "a retained Recommendation, pinned to a small node", pod: pinnedTo("small"),
			wlr:    func(w *sustainv1alpha1.WorkloadRecommendation) { w.Status.Outcome = sustainv1alpha1.OutcomeConflicted },
			reason: reasonInjected, source: RecSourceRetained, nodeSize: smallNodes, writes: []string{"app=200m"},
		},
		{
			name: "variants another Policy computed, on an object the pod's Policy adopted", pod: pinnedTo("small"),
			wlr:    func(w *sustainv1alpha1.WorkloadRecommendation) { w.Status.ComputedBy = "previous" },
			reason: reason(RecSourceOtherPolicy), source: RecSourceOtherPolicy,
		},
		{
			name: "variants of an object another Policy governs", pod: pinnedTo("small"),
			wlr:    func(w *sustainv1alpha1.WorkloadRecommendation) { w.Spec.Policy, w.Status.ComputedBy = "other", "other" },
			reason: reason(RecSourceOtherPolicy), source: RecSourceOtherPolicy,
		},
		{
			name: "variants past the Recommendation's servableUntil", pod: pinnedTo("small"),
			wlr: func(w *sustainv1alpha1.WorkloadRecommendation) {
				w.Status.ServableUntil = metav1.NewTime(time.Now().Add(-time.Minute))
			},
			reason: reason(RecSourceStale), source: RecSourceStale,
		},
		{
			name: "variants without a Recommendation over all nodes", pod: pinnedTo("small"),
			wlr:    func(w *sustainv1alpha1.WorkloadRecommendation) { w.Status.Containers = nil },
			reason: reason(RecSourceNoData), source: RecSourceNoData,
		},
		{
			name: "already carrying its node size's variant", reason: reasonAtRecommendation, source: RecSourceHit, nodeSize: smallNodes,
			pod: func() *corev1.Pod {
				pod := pinnedTo("small")
				pod.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("200m"), corev1.ResourceMemory: resource.MustParse("100Mi"),
				}
				return pod
			}(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handler{Client: sizedCluster(tc.wlr, tc.funcs), Policies: governance.NewPolicyLister(nil)}

			a := h.decide(context.Background(), tc.pod)

			if a.reason != tc.reason || a.source != tc.source {
				t.Errorf("reason = %q, source = %q, want %q and %q (err %v)", a.reason, a.source, tc.reason, tc.source, a.err)
			}
			if a.nodeSize != tc.nodeSize {
				t.Errorf("variant served = %q, want %q", a.nodeSize, tc.nodeSize)
			}
			if got := writesOf(a); !slices.Equal(got, tc.writes) {
				t.Errorf("writes = %v, want %v", got, tc.writes)
			}
		})
	}
}

// A Policy set to size DaemonSets over all nodes serves no variant from its
// very next admission, though the ones a pass stored are there until the next
// pass removes them.
func TestDecide_APolicySizingOverAllNodesServesNoStoredVariant(t *testing.T) {
	policy := daemonSetPolicy()
	policy.Spec.RightSizing.DaemonSetSizing = sustainv1alpha1.DaemonSetSizingAllNodes
	h := &Handler{Client: sizedClusterUnder(policy, nil, interceptor.Funcs{}), Policies: governance.NewPolicyLister(nil)}

	a := h.decide(context.Background(), pinnedTo("small"))

	if want := []string{"app=2"}; a.reason != reasonInjected || a.nodeSize != "" || !slices.Equal(writesOf(a), want) {
		t.Errorf("reason = %q, variant %q, writes %v; want %v, the Recommendation over all nodes, injected", a.reason, a.nodeSize, writesOf(a), want)
	}
}

// A container the node size's variant does not size is injected its value
// over all nodes.
func TestDecide_AVariantIsCompletedFromTheRecommendationOverAllNodes(t *testing.T) {
	c := sizedCluster(func(w *sustainv1alpha1.WorkloadRecommendation) {
		w.Status.Containers["migrate"] = wlrRec("500m", "64Mi")
	}, interceptor.Funcs{})
	h := &Handler{Client: c, Policies: governance.NewPolicyLister(nil)}
	pod := pinnedTo("small")
	pod.Spec.InitContainers = []corev1.Container{{Name: "migrate"}}

	a := h.decide(context.Background(), pod)

	if want := []string{"app=200m", "init:migrate=500m"}; a.reason != reasonInjected || !slices.Equal(writesOf(a), want) {
		t.Errorf("reason = %q, writes = %v; want injected %v", a.reason, writesOf(a), want)
	}
}

// An identity that holds no variant, as every kind but a DaemonSet does, is
// admitted without a Node read, wherever its pod is bound.
func TestDecide_WithoutVariantsReadsNoNode(t *testing.T) {
	reads := 0
	c := fake.NewClientBuilder().WithScheme(config.Scheme()).
		WithObjects(basicPolicy("p", sustainv1alpha1.UpdateModeOnCreate), webRS(), webWLR(withSnapshot), node("small", "8", "32Gi")).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, w client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Node); ok {
					reads++
				}
				return w.Get(ctx, key, obj, opts...)
			},
		}).Build()
	h := &Handler{Client: c, Policies: governance.NewPolicyLister(nil)}
	pod := webPod("p")
	pod.Spec.NodeName = "small"

	a := h.decide(context.Background(), pod)

	if want := []string{"app=100m"}; a.reason != reasonInjected || a.nodeSize != "" || !slices.Equal(writesOf(a), want) || reads != 0 {
		t.Errorf("reason = %q, variant %q, writes %v after %d node reads; want %v injected without reading a node",
			a.reason, a.nodeSize, writesOf(a), reads, want)
	}
}

// The pod the DaemonSet controller creates, pinned to its node and not bound
// yet, leaves the admission with its node size's variant in the patch.
func TestAdmit_PatchesADaemonSetPodWithItsNodeSizesVariant(t *testing.T) {
	h := &Handler{Client: sizedCluster(nil, interceptor.Funcs{}), Policies: governance.NewPolicyLister(nil)}

	patches := patchesOf(t, h.admit(context.Background(), admissionRequestFor(t, pinnedTo("small"))))

	if len(patches) != 1 || patches[0].Path != "/spec/containers/0/resources" {
		t.Fatalf("patches = %+v, want the one container's resources", patches)
	}
	var res corev1.ResourceRequirements
	if err := json.Unmarshal(patches[0].Value, &res); err != nil {
		t.Fatalf("patch value: %v", err)
	}
	if cpu, memory := res.Requests.Cpu().String(), res.Requests.Memory().String(); cpu != "200m" || memory != "100Mi" {
		t.Errorf("patched requests = %s CPU, %s memory; want the small variant's 200m and 100Mi", cpu, memory)
	}
}

// A panic sizing the pod's node ends like any other past decoding: the pod is
// admitted unmutated.
func TestAdmit_APanicSizingTheNodeAdmitsThePodUnmutated(t *testing.T) {
	c := sizedCluster(nil, interceptor.Funcs{
		Get: func(ctx context.Context, w client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Node); ok {
				panic("boom")
			}
			return w.Get(ctx, key, obj, opts...)
		},
	})
	h := &Handler{Client: c, Policies: governance.NewPolicyLister(nil)}

	before := testutil.ToFloat64(PanicTotal.WithLabelValues(panicLabelAdmit))
	resp := h.admit(log.IntoContext(context.Background(), logr.Discard()), admissionRequestFor(t, pinnedTo("small")))

	if got := testutil.ToFloat64(PanicTotal.WithLabelValues(panicLabelAdmit)) - before; got != 1 {
		t.Errorf("panics counted = %v, want 1", got)
	}
	if patches := patchesOf(t, resp); len(patches) != 0 {
		t.Errorf("patches = %v, want none", patches)
	}
}

// The admission's log line names the node size whose variant the pod was
// served, and none when it was served the Recommendation over all nodes.
func TestAdmit_LogsTheNodeSizeOfTheVariantServed(t *testing.T) {
	for pinned, want := range map[string]bool{"small": true, "joining": false} {
		h := &Handler{Client: sizedCluster(nil, interceptor.Funcs{}), Policies: governance.NewPolicyLister(nil)}
		var mu sync.Mutex
		var lines []string
		logger := funcr.New(func(_, args string) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, args)
		}, funcr.Options{})

		h.admit(log.IntoContext(context.Background(), logger), admissionRequestFor(t, pinnedTo(pinned)))

		mu.Lock()
		injected := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, `"reason"="injected"`) })
		if injected < 0 {
			t.Errorf("pinned to %s: no injection logged in %v", pinned, lines)
		} else if got := strings.Contains(lines[injected], `"nodeSize"="`+smallNodes+`"`); got != want {
			t.Errorf("pinned to %s: log line %s names the small size: %v, want %v", pinned, lines[injected], got, want)
		}
		mu.Unlock()
	}
}
