package capacity_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/noony/k8s-sustain/internal/capacity"
)

// machine is a Ready, schedulable node of capacity cpu and memory, offering
// allocatableCPU and allocatableMemory of it to pods.
func machine(name, cpu, memory, allocatableCPU, allocatableMemory string) *corev1.Node {
	n := node(name, allocatableCPU, allocatableMemory)
	n.Status.Capacity = resources(cpu, memory)
	return n
}

// daemon is a running pod of the DaemonSet owner, bound to nodeName.
func daemon(name, nodeName string, owner types.UID, cpu, memory string) *corev1.Pod {
	p := pod(name, nodeName, "DaemonSet", cpu, memory)
	p.OwnerReferences[0].UID = owner
	return p
}

func sizesOf(t *testing.T, objs ...client.Object) capacity.Sizes {
	t.Helper()
	got, err := capacity.NewReader(clusterOf(t, objs...), nil).Sizes(context.Background())
	if err != nil {
		t.Fatalf("Sizes: %v", err)
	}
	return got
}

// A node's size is its CPU capacity in whole cores and its memory capacity to
// the nearest GiB, half a GiB rounding up: capacities a few hundred MiB apart
// are one size, and a node reporting no capacity of either has none.
func TestNodeSize_IsWholeCoresAndTheNearestGiB(t *testing.T) {
	cases := []struct {
		cpu, memory, want string
	}{
		{"8", "32Gi", "8c-32Gi"},
		{"8", "32561Mi", "8c-32Gi"},
		{"8", "31795Mi", "8c-31Gi"},
		{"8", "32256Mi", "8c-32Gi"},
		{"8", "32255Mi", "8c-31Gi"},
		{"64", "258048Mi", "64c-252Gi"},
		{"3500m", "511Mi", "4c-0Gi"},
		{"3499m", "512Mi", "3c-1Gi"},
	}
	for _, tc := range cases {
		if got, ok := capacity.NodeSize(machine("n", tc.cpu, tc.memory, tc.cpu, tc.memory)); !ok || got != tc.want {
			t.Errorf("size of %s CPU, %s memory = %q (%v), want %q", tc.cpu, tc.memory, got, ok, tc.want)
		}
	}

	for _, missing := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		n := machine("n", "8", "32Gi", "8", "32Gi")
		delete(n.Status.Capacity, missing)
		if got, ok := capacity.NodeSize(n); ok {
			t.Errorf("size without a %s capacity = %q, want none", missing, got)
		}
	}
}

// The sizes present are those of every node, cordoned and not Ready ones
// included, each node answering its own; a node without a capacity has no
// size and is in none.
func TestSizes_ListsTheSizeOfEveryNode(t *testing.T) {
	cordoned := machine("cordoned", "16", "64Gi", "16", "64Gi")
	cordoned.Spec.Unschedulable = true

	got := sizesOf(t,
		machine("small-a", "8", "32Gi", "7", "30Gi"),
		machine("small-b", "8", "32561Mi", "7", "30Gi"),
		machine("large", "64", "256Gi", "63", "250Gi"),
		cordoned,
		node("unsized", "4", "16Gi"),
	)

	if want := []string{"16c-64Gi", "64c-256Gi", "8c-32Gi"}; !slices.Equal(got.Present(), want) {
		t.Errorf("sizes present = %v, want %v", got.Present(), want)
	}
	for size, want := range map[string]int{"8c-32Gi": 2, "16c-64Gi": 1, "64c-256Gi": 1, "4c-16Gi": 0} {
		if n := got.Nodes(size); n != want {
			t.Errorf("nodes of %s = %d, want %d", size, n, want)
		}
	}
	if size, ok := got.Of("small-b"); !ok || size != "8c-32Gi" {
		t.Errorf("size of small-b = %q (%v), want 8c-32Gi", size, ok)
	}
	for _, name := range []string{"unsized", "gone"} {
		if size, ok := got.Of(name); ok {
			t.Errorf("size of %s = %q, want none", name, size)
		}
	}
}

// Node sizes sort by cores, then by memory, smallest first, where their names
// alone would put 64 cores before 8.
func TestCompareSizes_OrdersByCoresThenMemory(t *testing.T) {
	got := []string{"64c-256Gi", "8c-64Gi", "not a size", "8c-32Gi", "16c-64Gi", "another"}
	slices.SortFunc(got, capacity.CompareSizes)
	if want := []string{"8c-32Gi", "8c-64Gi", "16c-64Gi", "64c-256Gi", "another", "not a size"}; !slices.Equal(got, want) {
		t.Errorf("sorted = %v, want %v", got, want)
	}
}

// A size's capacity for a DaemonSet is what its tightest schedulable node has
// left once the other DaemonSets' pods and the mirror pods there are served,
// less 1%, each resource on its own: the DaemonSet's own pods take nothing
// from it, and a cordoned node of the size is not counted. A node that only
// just became Ready counts: the DaemonSet's pod is already on it.
func TestSizes_CapacityIsTheTightestNodeLessTheOtherDaemonSets(t *testing.T) {
	cordoned := machine("small-cordoned", "8", "32Gi", "1", "1Gi")
	cordoned.Spec.Unschedulable = true
	young := machine("small-b", "8", "32Gi", "7500m", "28Gi")
	young.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now)

	got := sizesOf(t,
		machine("small-a", "8", "32Gi", "7", "30Gi"),
		young,
		cordoned,
		machine("large", "64", "256Gi", "63", "250Gi"),
		daemon("agent-a", "small-a", "agent", "2", "4Gi"),
		daemon("agent-b", "small-b", "agent", "2", "4Gi"),
		daemon("logs-a", "small-a", "logs", "1", "1Gi"),
		daemon("logs-b", "small-b", "logs", "1", "1Gi"),
		daemon("mesh-a", "small-a", "mesh", "500m", "512Mi"),
		mirror("etcd", "small-b", "500m", "1Gi"),
		daemon("agent-l", "large", "agent", "2", "4Gi"),
	)

	wantCapacity(t, got.Capacity("8c-32Gi", "agent"), "5445m", "26357Mi")
	wantCapacity(t, got.Capacity("8c-32Gi", "logs"), "4455m", "23316Mi")
	wantCapacity(t, got.Capacity("8c-32Gi", "agent", "logs"), "6435m", "27371Mi")
	wantCapacity(t, got.Capacity("8c-32Gi"), "3465m", "22302Mi")
	wantCapacity(t, got.Capacity("64c-256Gi", "agent"), "62370m", "253440Mi")
}

// A size with no schedulable node, or one no node has, has no capacity known,
// so nothing is fitted to it.
func TestSizes_CapacityIsUnknownWithoutASchedulableNode(t *testing.T) {
	cordoned := machine("cordoned", "16", "64Gi", "16", "64Gi")
	cordoned.Spec.Unschedulable = true

	got := sizesOf(t, cordoned, machine("small", "8", "32Gi", "7", "30Gi"))

	for _, size := range []string{"16c-64Gi", "2c-4Gi"} {
		if room := got.Capacity(size); len(room) != 0 {
			t.Errorf("capacity of %s = %v, want none known", size, room)
		}
	}
	if len((capacity.Sizes{}).Present()) != 0 || len((capacity.Sizes{}).Capacity("8c-32Gi")) != 0 {
		t.Error("the zero Sizes knows a node, want none")
	}
}

// One node's size is read by name, as NodeSize sizes it. A node that is not
// there, or reports no capacity, has no size and that is no error; a read
// that fails is one.
func TestReadNodeSize_IsTheNamedNodesSizeOrNone(t *testing.T) {
	c := clusterOf(t, machine("small", "8", "32561Mi", "7", "30Gi"), node("unsized", "4", "16Gi"))

	if size, ok, err := capacity.ReadNodeSize(context.Background(), c, "small"); err != nil || !ok || size != "8c-32Gi" {
		t.Errorf("size of small = %q (%v, %v), want 8c-32Gi", size, ok, err)
	}
	for _, name := range []string{"unsized", "gone"} {
		if size, ok, err := capacity.ReadNodeSize(context.Background(), c, name); err != nil || ok {
			t.Errorf("size of %s = %q (%v, %v), want none and no error", name, size, ok, err)
		}
	}

	failing := errors.New("cache not synced")
	broken := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return failing
		},
	}).Build()
	if size, ok, err := capacity.ReadNodeSize(context.Background(), broken, "small"); !errors.Is(err, failing) || ok {
		t.Errorf("size through a failing reader = %q (%v, %v), want the read's error", size, ok, err)
	}
}

// A Node kept only to be sized has the size of the whole Node, and nothing of
// it but what identifies it and the two capacities the size is read from. The
// Node it was made from is left as it was.
func TestSizedOnly_KeepsTheSizeAndNothingElse(t *testing.T) {
	whole := machine("small", "8", "32561Mi", "7", "30Gi")
	whole.UID, whole.ResourceVersion = "small-uid", "42"
	whole.Labels = map[string]string{"pool": "general"}
	whole.Status.Capacity[corev1.ResourcePods] = resource.MustParse("110")
	whole.Status.Images = []corev1.ContainerImage{{Names: []string{"registry.example/app:1"}, SizeBytes: 1 << 30}}
	before := whole.DeepCopy()

	got := capacity.SizedOnly(whole)

	want, _ := capacity.NodeSize(whole)
	if size, ok := capacity.NodeSize(got); !ok || size != want {
		t.Errorf("size once reduced = %q (%v), want the whole node's %q", size, ok, want)
	}
	kept := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "small", UID: "small-uid", ResourceVersion: "42"},
		Status:     corev1.NodeStatus{Capacity: resources("8", "32561Mi")},
	}
	if !equality.Semantic.DeepEqual(got, kept) {
		t.Errorf("reduced node = %+v, want only what identifies it and its CPU and memory capacity", got)
	}
	if !equality.Semantic.DeepEqual(whole, before) {
		t.Errorf("the node it was made from changed: %+v", whole)
	}

	unsized := capacity.SizedOnly(node("unsized", "4", "16Gi"))
	if _, ok := capacity.NodeSize(unsized); ok || unsized.Status.Capacity != nil {
		t.Errorf("reduced node without a capacity = %+v, want it without a size", unsized)
	}
}
