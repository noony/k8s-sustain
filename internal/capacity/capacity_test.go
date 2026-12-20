package capacity_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/noony/k8s-sustain/internal/capacity"
)

func resources(cpu, memory string) corev1.ResourceList {
	return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}
}

// node is a Ready, schedulable node offering cpu and memory to pods.
func node(name, cpu, memory string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Allocatable: resources(cpu, memory),
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

// pod is a running pod bound to nodeName whose one container requests cpu and
// memory, controlled by an owner of ownerKind when it is set.
func pod(name, nodeName, ownerKind, cpu, memory string) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: name},
		Spec: corev1.PodSpec{
			NodeName:   nodeName,
			Containers: []corev1.Container{{Name: "main", Resources: corev1.ResourceRequirements{Requests: resources(cpu, memory)}}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if ownerKind != "" {
		p.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: ownerKind, Name: "owner", UID: "owner-uid", Controller: ptr.To(true)}}
	}
	return p
}

// mirror is the running mirror pod of a static pod of nodeName.
func mirror(name, nodeName, cpu, memory string) *corev1.Pod {
	p := pod(name, nodeName, "Node", cpu, memory)
	p.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "0123abcd"}
	return p
}

// cluster is a client over objs that counts its Lists and fails them while
// failing is set: all of them, or only those into a list of the type named
// failingList. A List into a list of the type named hangingList answers only
// once its caller gave up.
type cluster struct {
	client.Client
	lists       atomic.Int64
	failing     error
	failingList string
	hangingList string
}

func create(t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	if err := c.Create(context.Background(), obj); err != nil {
		t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
	}
}

func clusterOf(t *testing.T, objs ...client.Object) *cluster {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, storagev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatalf("scheme: %v", err)
		}
	}
	c := &cluster{}
	c.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, w client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			c.lists.Add(1)
			if c.hangingList == fmt.Sprintf("%T", list) {
				<-ctx.Done()
				return ctx.Err()
			}
			if c.failing != nil && (c.failingList == "" || c.failingList == fmt.Sprintf("%T", list)) {
				return c.failing
			}
			return w.List(ctx, list, opts...)
		},
	}).Build()
	return c
}

func wantCapacity(t *testing.T, got capacity.Room, cpu, memory string) {
	t.Helper()
	for name, want := range resources(cpu, memory) {
		if q, ok := got.Of(name); !ok || q.Cmp(want) != 0 {
			t.Errorf("%s = %s (%v), want %s", name, q.String(), ok, want.String())
		}
	}
}

var now = time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)

// pooled is a node of the node pool named pool in zone, Ready for readyFor at
// now, carrying taints.
func pooled(name, pool, zone, cpu, memory string, readyFor time.Duration, taints ...corev1.Taint) corev1.Node {
	n := node(name, cpu, memory)
	n.Labels = map[string]string{"pool": pool, "zone": zone}
	n.Spec.Taints = taints
	n.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-readyFor))
	return *n
}

func taint(key string, effect corev1.TaintEffect) corev1.Taint {
	return corev1.Taint{Key: key, Value: "true", Effect: effect}
}

func tolerating(keys ...string) []corev1.Toleration {
	out := make([]corev1.Toleration, len(keys))
	for i, key := range keys {
		out[i] = corev1.Toleration{Key: key, Operator: corev1.TolerationOpExists}
	}
	return out
}

func in(key string, values ...string) corev1.NodeSelectorRequirement {
	return corev1.NodeSelectorRequirement{Key: key, Operator: corev1.NodeSelectorOpIn, Values: values}
}

// anyOf is a required node affinity of terms, any one of which admits a node.
func anyOf(terms ...corev1.NodeSelectorTerm) *corev1.NodeSelector {
	return &corev1.NodeSelector{NodeSelectorTerms: terms}
}

// The nodes a pod can land on are those Ready for ten minutes and not
// cordoned whose labels and name satisfy its node selector and required
// affinity and whose NoSchedule and NoExecute taints it tolerates. Each
// offers its allocatable less its DaemonSet and mirror pods, less 1%, and an
// offer another equals or exceeds on both resources is left out.
func TestCandidates_AreTheNodesAPodCanLandOn(t *testing.T) {
	const hour = time.Hour
	cordoned := pooled("cordoned", "general", "a", "64", "256Gi", hour)
	cordoned.Spec.Unschedulable = true
	notReady := pooled("not-ready", "general", "a", "64", "256Gi", hour)
	notReady.Status.Conditions[0].Status = corev1.ConditionFalse
	finished := pod("agent-done", "system", "DaemonSet", "4", "4Gi")
	finished.Status.Phase = corev1.PodSucceeded
	nodes := []corev1.Node{
		pooled("general", "general", "a", "8", "32Gi", hour),
		pooled("settled", "general", "b", "2", "4Gi", 11*time.Minute),
		pooled("young", "general", "c", "64", "256Gi", 9*time.Minute),
		pooled("spot", "spot", "a", "4", "64Gi", hour, taint("spot", corev1.TaintEffectPreferNoSchedule)),
		pooled("gpu", "gpu", "a", "16", "64Gi", hour, taint("gpu", corev1.TaintEffectNoSchedule)),
		pooled("system", "system", "a", "8", "16Gi", hour, taint("control-plane", corev1.TaintEffectNoExecute)),
		cordoned,
		notReady,
	}
	pods := []corev1.Pod{
		*mirror("etcd", "system", "2", "4Gi"),
		*pod("agent", "system", "DaemonSet", "1", "1Gi"),
		*finished,
		*pod("web", "general", "ReplicaSet", "6", "16Gi"),
		*pod("pending", "", "DaemonSet", "8", "16Gi"),
	}
	general, settled, young := "7920m/32440Mi", "1980m/4055Mi", "63360m/259522Mi"
	spot, gpu, system := "3960m/64880Mi", "15840m/64880Mi", "4950m/11151Mi"

	cases := []struct {
		name  string
		after time.Duration
		pods  []capacity.Placement
		nodes int
		want  []string
	}{
		{name: "a pod asking nothing, kept off tainted nodes only", pods: []capacity.Placement{{}}, nodes: 3, want: []string{general, spot}},
		{name: "no pod at all", nodes: 5, want: []string{gpu}},
		{name: "a node selector", pods: []capacity.Placement{{NodeSelector: map[string]string{"pool": "spot"}}}, nodes: 1, want: []string{spot}},
		{
			name: "a required affinity of two terms, either of which will do",
			pods: []capacity.Placement{{Required: anyOf(
				corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{in("pool", "spot")}},
				corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{in("zone", "b")}},
			)}},
			nodes: 2, want: []string{spot},
		},
		{
			name: "a node selector and a required affinity, both of which must hold",
			pods: []capacity.Placement{{
				NodeSelector: map[string]string{"pool": "general"},
				Required:     anyOf(corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{in("zone", "b", "c")}}),
			}},
			nodes: 1, want: []string{settled},
		},
		{
			name: "matchFields on the node's name",
			pods: []capacity.Placement{{Required: anyOf(
				corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{in("metadata.name", "settled")}},
			)}},
			nodes: 1, want: []string{settled},
		},
		{name: "a NoSchedule taint not tolerated", pods: []capacity.Placement{{NodeSelector: map[string]string{"pool": "gpu"}}}},
		{
			name:  "a NoSchedule taint tolerated",
			pods:  []capacity.Placement{{NodeSelector: map[string]string{"pool": "gpu"}, Tolerations: tolerating("gpu")}},
			nodes: 1, want: []string{gpu},
		},
		{
			name:  "a NoExecute taint tolerated, on a node holding a mirror pod and a DaemonSet pod",
			pods:  []capacity.Placement{{NodeSelector: map[string]string{"pool": "system"}, Tolerations: tolerating("control-plane")}},
			nodes: 1, want: []string{system},
		},
		{
			name:  "every taint tolerated: the offers another exceeds are left out",
			pods:  []capacity.Placement{{Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}}}},
			nodes: 5, want: []string{gpu},
		},
		{
			name: "two pods: the nodes both can land on",
			pods: []capacity.Placement{
				{NodeSelector: map[string]string{"pool": "general"}},
				{Required: anyOf(corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{in("zone", "b", "c")}})},
			},
			nodes: 1, want: []string{settled},
		},
		{name: "a node Ready for 9 minutes", pods: []capacity.Placement{{NodeSelector: map[string]string{"zone": "c"}}}},
		{
			name: "the same node a minute later", after: time.Minute,
			pods:  []capacity.Placement{{NodeSelector: map[string]string{"zone": "c"}}},
			nodes: 1, want: []string{young},
		},
		{name: "a selector no node satisfies", pods: []capacity.Placement{{NodeSelector: map[string]string{"pool": "arm"}}}},
		{
			name: "an affinity the scheduler cannot parse",
			pods: []capacity.Placement{{Required: anyOf(corev1.NodeSelectorTerm{
				MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "pool", Operator: "Near", Values: []string{"spot"}}},
			})}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := capacity.NodesOf(nodes, pods, capacity.Storage{}).Candidates(now.Add(tc.after), tc.pods...)

			var offers []string
			for _, o := range got.Offers {
				offers = append(offers, o.CPU.String()+"/"+o.Memory.String())
			}
			if got.Nodes != tc.nodes || !slices.Equal(offers, tc.want) {
				t.Errorf("candidates = %d nodes offering %v, want %d offering %v", got.Nodes, offers, tc.nodes, tc.want)
			}
		})
	}
}

// One read answers each instant on its own: an answer given before a node
// had been Ready long enough is not served once it has.
func TestCandidates_AnswerEachInstantOnItsOwn(t *testing.T) {
	read := capacity.NodesOf([]corev1.Node{pooled("young", "general", "a", "4", "16Gi", 9*time.Minute)}, nil, capacity.Storage{})
	ask := capacity.Placement{NodeSelector: map[string]string{"pool": "general"}}

	for _, want := range []int{0, 0, 1, 1} {
		at := now
		if want == 1 {
			at = now.Add(time.Minute)
		}
		if got := read.Candidates(at, ask); got.Nodes != want || len(got.Offers) != want {
			t.Errorf("candidates at %s = %+v, want %d node", at.Sub(now), got, want)
		}
	}
}

// What a pod is counted as holding on its node is what the scheduler counts:
// its long-running containers and sidecars together, or an init container
// beside the sidecars started before it when that is more, plus its overhead.
// A node with nothing left of one resource holds no pod.
func TestCandidates_CountAPodsRequestsAsTheSchedulerDoes(t *testing.T) {
	sidecars := pod("mesh", "a", "DaemonSet", "250m", "1Gi")
	sidecars.Spec.InitContainers = []corev1.Container{
		{Name: "proxy", RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways), Resources: corev1.ResourceRequirements{Requests: resources("250m", "1Gi")}},
		{Name: "setup", Resources: corev1.ResourceRequirements{Requests: resources("100m", "3Gi")}},
	}
	sidecars.Spec.Overhead = resources("500m", "0")
	nodes := []corev1.Node{*node("a", "8", "64Gi"), *node("full", "2", "4Gi")}
	pods := []corev1.Pod{*sidecars, *mirror("apiserver", "full", "2", "1Gi")}

	got := capacity.NodesOf(nodes, pods, capacity.Storage{}).Candidates(now)

	if got.Nodes != 1 || len(got.Offers) != 1 {
		t.Fatalf("candidates = %+v, want the one node with room", got)
	}
	wantCapacity(t, got.Offers[0].Room(), "6930m", "60825Mi")
}

// A read is served for a minute, then read again; a failed read is not kept,
// so the next caller reads again and gets what the cluster now answers.
func TestReader_ServesAReadForAMinuteAndKeepsNoFailure(t *testing.T) {
	ctx := context.Background()
	clk := clocktesting.NewFakePassiveClock(now)
	c := clusterOf(t, node("a", "4", "16Gi"))
	r := capacity.NewReader(c, clk)
	down := errors.New("apiserver unavailable")
	largest := func(when string) capacity.Room {
		t.Helper()
		got, err := r.Candidates(ctx, clk.Now(), nil)
		if err != nil {
			t.Fatalf("Candidates %s: %v", when, err)
		}
		if len(got.Offers) != 1 {
			t.Fatalf("Candidates %s = %+v, want one offer", when, got)
		}
		return got.Offers[0].Room()
	}

	c.failing = down
	if _, err := r.Candidates(ctx, clk.Now(), nil); !errors.Is(err, down) {
		t.Fatalf("Candidates = %v, want the read's failure", err)
	}
	c.failing = nil
	wantCapacity(t, largest("after the failure"), "3960m", "16220Mi")
	read := c.lists.Load()

	if err := c.Create(ctx, node("b", "8", "32Gi")); err != nil {
		t.Fatalf("create node: %v", err)
	}
	clk.SetTime(clk.Now().Add(59 * time.Second))
	wantCapacity(t, largest("within the minute"), "3960m", "16220Mi")
	if got := c.lists.Load(); got != read {
		t.Errorf("lists = %d, want the %d of the first read: it is served for a minute", got, read)
	}

	clk.SetTime(clk.Now().Add(2 * time.Second))
	wantCapacity(t, largest("after the minute"), "7920m", "32440Mi")
}

// A node is Ready when its Ready condition is True, cordoned or not. One that
// is not there is not Ready and that is no error; a read that fails is one.
func TestReadNodeReady_IsTheNamedNodesReadyCondition(t *testing.T) {
	cordoned := node("cordoned", "4", "16Gi")
	cordoned.Spec.Unschedulable = true
	down := node("down", "4", "16Gi")
	down.Status.Conditions[0].Status = corev1.ConditionFalse
	unreachable := node("unreachable", "4", "16Gi")
	unreachable.Status.Conditions[0].Status = corev1.ConditionUnknown
	silent := node("silent", "4", "16Gi")
	silent.Status.Conditions = nil
	c := clusterOf(t, node("up", "4", "16Gi"), cordoned, down, unreachable, silent)

	for name, want := range map[string]bool{"up": true, "cordoned": true, "down": false, "unreachable": false, "silent": false, "gone": false} {
		if got, err := capacity.ReadNodeReady(context.Background(), c, name); err != nil || got != want {
			t.Errorf("%s Ready = %v (%v), want %v and no error", name, got, err, want)
		}
	}

	failing := errors.New("cache not synced")
	broken := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return failing
		},
	}).Build()
	if got, err := capacity.ReadNodeReady(context.Background(), broken, "up"); !errors.Is(err, failing) || got {
		t.Errorf("Ready through a failing reader = %v (%v), want the read's error", got, err)
	}
}
