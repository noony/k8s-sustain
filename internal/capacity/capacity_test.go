package capacity_test

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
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

// cluster is a client over objs that counts its Lists and fails them all
// while failing is set.
type cluster struct {
	client.Client
	lists   int
	failing error
}

func clusterOf(t *testing.T, objs ...client.Object) *cluster {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	c := &cluster{}
	c.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, w client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			c.lists++
			if c.failing != nil {
				return c.failing
			}
			return w.List(ctx, list, opts...)
		},
	}).Build()
	return c
}

func largestOf(t *testing.T, objs ...client.Object) capacity.Largest {
	t.Helper()
	got, err := capacity.NewReader(clusterOf(t, objs...), nil).Largest(context.Background())
	if err != nil {
		t.Fatalf("Largest: %v", err)
	}
	return got
}

func wantCapacity(t *testing.T, got capacity.Largest, cpu, memory string) {
	t.Helper()
	for name, want := range resources(cpu, memory) {
		if q, ok := got.Of(name); !ok || q.Cmp(want) != 0 {
			t.Errorf("%s = %s (%v), want %s", name, q.String(), ok, want.String())
		}
	}
}

// The capacity of a resource is the most any node offers once its DaemonSet
// pods are served, each resource on its own: here the CPU of one node and the
// memory of another. Pods of other owners, finished pods and pods not bound
// yet take nothing.
func TestLargest_IsEachResourcesBestNodeLessItsDaemonSetPods(t *testing.T) {
	finished := pod("agent-done", "cpu-heavy", "DaemonSet", "4", "4Gi")
	finished.Status.Phase = corev1.PodSucceeded
	sidecars := pod("mesh", "memory-heavy", "DaemonSet", "250m", "1Gi")
	sidecars.Spec.InitContainers = []corev1.Container{
		{Name: "proxy", RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways), Resources: corev1.ResourceRequirements{Requests: resources("250m", "1Gi")}},
		{Name: "setup", Resources: corev1.ResourceRequirements{Requests: resources("100m", "3Gi")}},
	}
	sidecars.Spec.Overhead = resources("500m", "0")

	got := largestOf(t,
		node("cpu-heavy", "16", "32Gi"),
		node("memory-heavy", "8", "64Gi"),
		pod("agent", "cpu-heavy", "DaemonSet", "1", "2Gi"),
		pod("logs", "cpu-heavy", "DaemonSet", "500m", "1Gi"),
		finished,
		pod("web", "cpu-heavy", "ReplicaSet", "8", "16Gi"),
		pod("pending", "", "DaemonSet", "8", "16Gi"),
		sidecars,
	)

	wantCapacity(t, got, "14500m", "60Gi")
}

// A cordoned node and a node that is not Ready hold no new pod, however large.
func TestLargest_IgnoresCordonedAndNotReadyNodes(t *testing.T) {
	cordoned := node("cordoned", "64", "256Gi")
	cordoned.Spec.Unschedulable = true
	notReady := node("not-ready", "64", "256Gi")
	notReady.Status.Conditions[0].Status = corev1.ConditionFalse
	unknown := node("unreported", "64", "256Gi")
	unknown.Status.Conditions = nil

	got := largestOf(t, node("small", "4", "16Gi"), cordoned, notReady, unknown)

	wantCapacity(t, got, "4", "16Gi")
}

// With no node to schedule on, or none with room, no capacity is known: a
// capacity of zero would fit every request down to its floor.
func TestLargest_KnowsNoCapacityWithoutANodeWithRoom(t *testing.T) {
	cordoned := node("cordoned", "4", "16Gi")
	cordoned.Spec.Unschedulable = true

	got := largestOf(t, cordoned, node("full", "2", "4Gi"), pod("agent", "full", "DaemonSet", "2", "1Gi"))

	if q, ok := got.Of(corev1.ResourceCPU); ok {
		t.Errorf("cpu = %s, want none known: the one schedulable node has none left", q.String())
	}
	if q, ok := got.Of(corev1.ResourceMemory); !ok || q.Cmp(resource.MustParse("3Gi")) != 0 {
		t.Errorf("memory = %s (%v), want 3Gi", q.String(), ok)
	}
}

// A read is served for a minute, then read again; a failed read is not kept,
// so the next caller reads again and gets what the cluster now answers.
func TestReader_ServesAReadForAMinuteAndKeepsNoFailure(t *testing.T) {
	ctx := context.Background()
	clk := clocktesting.NewFakePassiveClock(time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC))
	c := clusterOf(t, node("a", "4", "16Gi"))
	r := capacity.NewReader(c, clk)
	down := errors.New("apiserver unavailable")

	c.failing = down
	if _, err := r.Largest(ctx); !errors.Is(err, down) {
		t.Fatalf("Largest = %v, want the read's failure", err)
	}
	c.failing = nil
	first, err := r.Largest(ctx)
	if err != nil {
		t.Fatalf("Largest after the failure: %v", err)
	}
	wantCapacity(t, first, "4", "16Gi")
	read := c.lists

	if err := c.Create(ctx, node("b", "8", "32Gi")); err != nil {
		t.Fatalf("create node: %v", err)
	}
	clk.SetTime(clk.Now().Add(59 * time.Second))
	within, err := r.Largest(ctx)
	if err != nil {
		t.Fatalf("Largest within the minute: %v", err)
	}
	wantCapacity(t, within, "4", "16Gi")
	if c.lists != read {
		t.Errorf("lists = %d, want the %d of the first read: it is served for a minute", c.lists, read)
	}

	clk.SetTime(clk.Now().Add(2 * time.Second))
	after, err := r.Largest(ctx)
	if err != nil {
		t.Fatalf("Largest after the minute: %v", err)
	}
	wantCapacity(t, after, "8", "32Gi")
}
