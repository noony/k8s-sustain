package capacity_test

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
	if size, ok := got.Of("small-b"); !ok || size != "8c-32Gi" {
		t.Errorf("size of small-b = %q (%v), want 8c-32Gi", size, ok)
	}
	for _, name := range []string{"unsized", "gone"} {
		if size, ok := got.Of(name); ok {
			t.Errorf("size of %s = %q, want none", name, size)
		}
	}
}

// A size's capacity for a DaemonSet is what its tightest schedulable node has
// left once the other DaemonSets' pods there are served, each resource on its
// own: the DaemonSet's own pods take nothing from it, and a cordoned node of
// the size is not counted.
func TestSizes_CapacityIsTheTightestNodeLessTheOtherDaemonSets(t *testing.T) {
	cordoned := machine("small-cordoned", "8", "32Gi", "1", "1Gi")
	cordoned.Spec.Unschedulable = true

	got := sizesOf(t,
		machine("small-a", "8", "32Gi", "7", "30Gi"),
		machine("small-b", "8", "32Gi", "7500m", "28Gi"),
		cordoned,
		machine("large", "64", "256Gi", "63", "250Gi"),
		daemon("agent-a", "small-a", "agent", "2", "4Gi"),
		daemon("agent-b", "small-b", "agent", "2", "4Gi"),
		daemon("logs-a", "small-a", "logs", "1", "1Gi"),
		daemon("logs-b", "small-b", "logs", "1", "1Gi"),
		daemon("mesh-a", "small-a", "mesh", "500m", "512Mi"),
		daemon("agent-l", "large", "agent", "2", "4Gi"),
	)

	wantCapacity(t, got.Capacity("8c-32Gi", "agent"), "5500m", "27Gi")
	wantCapacity(t, got.Capacity("8c-32Gi", "logs"), "4500m", "24Gi")
	wantCapacity(t, got.Capacity("8c-32Gi", "agent", "logs"), "6500m", "28Gi")
	wantCapacity(t, got.Capacity("8c-32Gi"), "3500m", "23Gi")
	wantCapacity(t, got.Capacity("64c-256Gi", "agent"), "63", "250Gi")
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
