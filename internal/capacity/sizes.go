package capacity

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// gibibyte is the unit a node size counts memory in.
const gibibyte = 1 << 30

// NodeSize is the size of n (docs/adr/0016): its capacity.cpu in whole cores
// and its capacity.memory to the nearest GiB, written `<cores>c-<GiB>Gi`.
// False for a node reporting no CPU or no memory capacity, which has no size.
func NodeSize(n *corev1.Node) (string, bool) {
	cpu, hasCPU := n.Status.Capacity[corev1.ResourceCPU]
	memory, hasMemory := n.Status.Capacity[corev1.ResourceMemory]
	if !hasCPU || !hasMemory {
		return "", false
	}
	// As kube-state-metrics reports a capacity, which is what the recording
	// rule sizes a node from.
	return SizeOf(float64(cpu.MilliValue())/1000, float64(memory.MilliValue())/1000), true
}

// ReadNodeSize reads the size of the node named name through r. It is false,
// without an error, for a node r does not hold and for one that has no size.
func ReadNodeSize(ctx context.Context, r client.Reader, name string) (string, bool, error) {
	var node corev1.Node
	switch err := r.Get(ctx, client.ObjectKey{Name: name}, &node); {
	case apierrors.IsNotFound(err):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("reading node %s: %w", name, err)
	}
	size, ok := NodeSize(&node)
	return size, ok, nil
}

// SizedOnly is n reduced to what NodeSize reads, its CPU and memory capacity,
// under the name, UID and resourceVersion that identify the object, for an
// informer that holds Nodes only to size them. n is left as it is.
func SizedOnly(n *corev1.Node) *corev1.Node {
	out := &corev1.Node{
		TypeMeta:   n.TypeMeta,
		ObjectMeta: metav1.ObjectMeta{Name: n.Name, UID: n.UID, ResourceVersion: n.ResourceVersion},
	}
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		q, ok := n.Status.Capacity[name]
		if !ok {
			continue
		}
		if out.Status.Capacity == nil {
			out.Status.Capacity = corev1.ResourceList{}
		}
		out.Status.Capacity[name] = q.DeepCopy()
	}
	return out
}

// SizeOf is the size of a node with a capacity of cores CPUs and memoryBytes
// bytes of memory. The recording rule k8s_sustain:node_size derives the same
// label from the same two values: each is rounded as PromQL's round does,
// half up, and written as count_values writes a value into a label.
// hack/signalcontract fails when the two disagree.
func SizeOf(cores, memoryBytes float64) string {
	return wholeNumber(cores) + "c-" + wholeNumber(memoryBytes/gibibyte) + "Gi"
}

func wholeNumber(v float64) string {
	return strconv.FormatFloat(math.Floor(v+0.5), 'f', -1, 64)
}

// CompareSizes orders two node sizes as SizeOf writes them, by cores then by
// memory, smallest first: their names alone would put 64c before 8c. A string
// that is no node size comes after every size, by name.
func CompareSizes(a, b string) int {
	ac, am, aok := parseSize(a)
	bc, bm, bok := parseSize(b)
	switch {
	case aok && bok:
		return cmp.Or(cmp.Compare(ac, bc), cmp.Compare(am, bm))
	case aok:
		return -1
	case bok:
		return 1
	default:
		return cmp.Compare(a, b)
	}
}

func parseSize(size string) (cores, gib float64, ok bool) {
	c, m, found := strings.Cut(size, "c-")
	m, isGi := strings.CutSuffix(m, "Gi")
	if !found || !isGi {
		return 0, 0, false
	}
	cores, cerr := strconv.ParseFloat(c, 64)
	gib, merr := strconv.ParseFloat(m, 64)
	return cores, gib, cerr == nil && merr == nil
}

// Sizes is the cluster's nodes by node size: which sizes it has a node of,
// and how much a DaemonSet's pod can request on the nodes of each. The zero
// value knows no node. A Sizes a Reader returned is shared with its other
// callers: never modify it.
type Sizes struct {
	byNode map[string]string
	bySize map[string][]sizedNode
}

type sizedNode struct {
	// schedulable is false for a node that is not Ready or is cordoned: its
	// size is present, but it is no capacity a pod is fitted to.
	schedulable bool
	allocatable corev1.ResourceList
	// reserved is what the node's DaemonSet pods request, by the DaemonSet
	// controlling them.
	reserved map[types.UID]corev1.ResourceList
}

// Present lists, sorted, the sizes the cluster has a node of, whatever the
// node's condition.
func (s Sizes) Present() []string {
	return slices.Sorted(maps.Keys(s.bySize))
}

// Nodes is how many nodes of size the cluster has, whatever their condition.
func (s Sizes) Nodes(size string) int {
	return len(s.bySize[size])
}

// Of is the size of the node named name, false when the cluster has no such
// node or it has no size.
func (s Sizes) Of(name string) (string, bool) {
	size, ok := s.byNode[name]
	return size, ok
}

// Capacity is, per resource, the most a pod of the DaemonSets own can request
// on every node of size: over its nodes that are Ready and not cordoned, the
// lowest allocatable less the requests of the pods the other DaemonSets run
// there. Each resource is taken on its own, as Largest takes it. A resource
// it lacks has no capacity known, as when no node of size is schedulable.
func (s Sizes) Capacity(size string, own ...types.UID) Room {
	out := Room{}
	for _, n := range s.bySize[size] {
		if !n.schedulable {
			continue
		}
		var others corev1.ResourceList
		for owner, requests := range n.reserved {
			if !slices.Contains(own, owner) {
				others = sum(others, requests)
			}
		}
		for name, free := range freeOf(n.allocatable, others) {
			if lowest, ok := out[name]; !ok || free.Cmp(lowest) < 0 {
				out[name] = free
			}
		}
	}
	return out
}

// SizesOf is the Sizes of a cluster holding nodes and pods, as a Reader reads
// it.
func SizesOf(nodes []corev1.Node, pods []corev1.Pod) Sizes {
	return sizesOf(nodes, reservedOn(pods))
}

func sizesOf(nodes []corev1.Node, reserved map[string]map[types.UID]corev1.ResourceList) Sizes {
	out := Sizes{byNode: map[string]string{}, bySize: map[string][]sizedNode{}}
	for i := range nodes {
		n := &nodes[i]
		size, ok := NodeSize(n)
		if !ok {
			continue
		}
		out.byNode[n.Name] = size
		out.bySize[size] = append(out.bySize[size], sizedNode{
			schedulable: schedulable(n),
			// A copy: the Node may be the informer cache's own.
			allocatable: n.Status.Allocatable.DeepCopy(),
			reserved:    reserved[n.Name],
		})
	}
	return out
}
