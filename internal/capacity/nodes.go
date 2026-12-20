package capacity

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	schedulingv1 "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Placement is what a pod asks of the node it lands on: the part of a pod
// spec, a pod's own or a pod template's, the node fit reads (docs/adr/0018,
// 0019). Pod affinity and anti-affinity, topology spread, volumes, host
// ports, extended resources and runtime class overhead are not part of it. It
// aliases the spec it was read from: never modify it.
type Placement struct {
	NodeSelector map[string]string
	// Required is the node affinity required during scheduling; nil when the
	// spec has none.
	Required    *corev1.NodeSelector
	Tolerations []corev1.Toleration
}

// PlacementOf is the Placement spec asks for.
func PlacementOf(spec *corev1.PodSpec) Placement {
	p := Placement{NodeSelector: spec.NodeSelector, Tolerations: spec.Tolerations}
	if spec.Affinity != nil && spec.Affinity.NodeAffinity != nil {
		p.Required = spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	}
	return p
}

// Key tells placements apart: two with the same key ask the same of a node.
// Two that differ only in how they are written, the order of their
// tolerations say, have different keys and are matched separately.
func (p Placement) Key() string {
	key, err := json.Marshal(p)
	if err != nil {
		return fmt.Sprintf("%p", &p)
	}
	return string(key)
}

// Distinct is placements without those asking the same of a node as an
// earlier one, in order.
func Distinct(placements []Placement) []Placement {
	seen := make(map[string]struct{}, len(placements))
	var out []Placement
	for _, p := range placements {
		key := p.Key()
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

// admits reports whether a pod asking for p can be scheduled on n: n's labels
// and name satisfy the node selector and the required affinity, as the
// scheduler matches them, and p tolerates every taint of n that keeps a pod
// away. An affinity the scheduler cannot parse matches no node.
func (p Placement) admits(n *corev1.Node) bool {
	var affinity *corev1.Affinity
	if p.Required != nil {
		affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: p.Required}}
	}
	if ok, err := nodeaffinity.NewRequiredNodeAffinity(p.NodeSelector, affinity).Match(n); err != nil || !ok {
		return false
	}
	_, untolerated := schedulingv1.FindMatchingUntoleratedTaint(logr.Discard(), n.Spec.Taints, p.Tolerations, repels, true)
	return !untolerated
}

// repels reports whether t keeps a pod that does not tolerate it off its
// node: PreferNoSchedule only ranks nodes.
func repels(t *corev1.Taint) bool {
	return t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute
}

// ReadNodeReady reads through r whether the node named name is Ready,
// cordoned or not. It is false, without an error, for a node r does not hold.
func ReadNodeReady(ctx context.Context, r client.Reader, name string) (bool, error) {
	var node corev1.Node
	switch err := r.Get(ctx, client.ObjectKey{Name: name}, &node); {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("reading node %s: %w", name, err)
	}
	return ready(&node), nil
}

// Nodes is the cluster's nodes that hold new pods, those Ready and not
// cordoned, each with what it offers a pod. The zero value knows no node. A
// Nodes a Reader returned is shared with its other callers.
type Nodes struct {
	nodes []offering
}

type offering struct {
	// node carries only what a Placement is matched against: the node's
	// name, labels and taints.
	node       *corev1.Node
	readySince time.Time
	offer      Offer
}

// NodesOf is the Nodes of a cluster holding nodes and pods, as a Reader reads
// it.
func NodesOf(nodes []corev1.Node, pods []corev1.Pod) Nodes {
	return nodesOf(nodes, reservedOn(pods))
}

func nodesOf(nodes []corev1.Node, reserved map[string]reservation) Nodes {
	var out Nodes
	for i := range nodes {
		n := &nodes[i]
		since, isReady := readySince(n)
		if !isReady || n.Spec.Unschedulable {
			continue
		}
		free := freeOf(n.Status.Allocatable, reserved[n.Name].except())
		cpu, hasCPU := free[corev1.ResourceCPU]
		memory, hasMemory := free[corev1.ResourceMemory]
		if !hasCPU || !hasMemory {
			continue
		}
		out.nodes = append(out.nodes, offering{
			// Copies: the Node may be the informer cache's own.
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: n.Name, Labels: n.Labels},
				Spec:       corev1.NodeSpec{Taints: slices.Clone(n.Spec.Taints)},
			},
			readySince: since,
			offer:      Offer{CPU: cpu, Memory: memory},
		})
	}
	return out
}

// Candidates is the nodes a pod of every one of pods can land on at at
// (docs/adr/0018): those that have been Ready for ReadyFor by then and that
// each of pods admits. A node that only just became Ready is no candidate
// yet, so when every node that would do is that young there is none. With no
// Placement at all, every node Ready that long is one.
func (n Nodes) Candidates(at time.Time, pods ...Placement) Candidates {
	var out Candidates
	var offers []Offer
	for _, o := range n.nodes {
		if at.Sub(o.readySince) < ReadyFor {
			continue
		}
		if slices.ContainsFunc(pods, func(p Placement) bool { return !p.admits(o.node) }) {
			continue
		}
		out.Nodes++
		offers = append(offers, o.offer)
	}
	out.Offers = undominated(offers)
	return out
}

// undominated is offers without those another offer equals or exceeds on
// both resources, the most CPU first: a pod keeps at least as much on the
// offer that exceeds it.
func undominated(offers []Offer) []Offer {
	slices.SortFunc(offers, func(a, b Offer) int {
		return cmp.Or(b.CPU.Cmp(a.CPU), b.Memory.Cmp(a.Memory))
	})
	var out []Offer
	for _, o := range offers {
		if len(out) == 0 || o.Memory.Cmp(out[len(out)-1].Memory) > 0 {
			out = append(out, o)
		}
	}
	return out
}
