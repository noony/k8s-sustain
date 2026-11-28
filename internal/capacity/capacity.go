// Package capacity reads how much a pod can request on the cluster's nodes.
// It only reads Nodes and Pods: k8s-sustain never creates, cordons or drains a
// node.
package capacity

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/noony/k8s-sustain/internal/cache"
)

// Largest is, per resource, the most a pod can request on any node: over the
// nodes that are Ready and not cordoned, the highest allocatable less the
// requests of the DaemonSet-owned pods running there. Each resource is taken
// on its own, so two resources may come from different nodes: it is an upper
// bound, not a node. A resource it lacks has no capacity known, as when no
// node is schedulable. A Largest a Reader returned is shared with its other
// callers: never modify it.
type Largest corev1.ResourceList

// Of is the capacity of the resource named name, false when none is known.
func (l Largest) Of(name corev1.ResourceName) (resource.Quantity, bool) {
	q, ok := l[name]
	return q, ok
}

const (
	// ttl is how long a read is served: node capacity moves with node
	// rotations and DaemonSet rollouts, not within a pass.
	ttl = time.Minute
	// readDeadline bounds one read, which Lists every Node and every Pod.
	readDeadline = 30 * time.Second
)

// Reader reads the cluster's Largest and serves it for a minute. A process
// keeps one, so every pass and every Simulation within the minute share one
// read, and concurrent callers one fetch. A failed read is not kept: the next
// caller reads again.
type Reader struct {
	largest *cache.ReadThrough[struct{}, Largest]
}

// NewReader returns a Reader over r, whose reads age on clk; a nil clk is the
// wall clock.
func NewReader(r client.Reader, clk clock.PassiveClock) *Reader {
	return &Reader{largest: cache.NewReadThrough(
		cache.NewLRU[struct{}, Largest](1, ttl, clk),
		readDeadline,
		func(ctx context.Context, _ struct{}) (Largest, error) { return read(ctx, r) },
		nil,
	)}
}

// Largest is the cluster's Largest as last read, read again once it is older
// than a minute.
func (r *Reader) Largest(ctx context.Context) (Largest, error) {
	return r.largest.Get(ctx, struct{}{})
}

func read(ctx context.Context, r client.Reader) (Largest, error) {
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		return nil, fmt.Errorf("listing nodes: %w", err)
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods); err != nil {
		return nil, fmt.Errorf("listing pods: %w", err)
	}
	return largestOf(nodes.Items, pods.Items), nil
}

func largestOf(nodes []corev1.Node, pods []corev1.Pod) Largest {
	reserved := map[string]corev1.ResourceList{}
	for i := range pods {
		p := &pods[i]
		if p.Spec.NodeName == "" || !live(p) || !ownedByDaemonSet(p) {
			continue
		}
		reserved[p.Spec.NodeName] = sum(reserved[p.Spec.NodeName], podRequests(p))
	}
	out := Largest{}
	for i := range nodes {
		n := &nodes[i]
		if n.Spec.Unschedulable || !ready(n) {
			continue
		}
		for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			allocatable, ok := n.Status.Allocatable[name]
			if !ok {
				continue
			}
			// A copy: the Node may be the informer cache's own.
			free := allocatable.DeepCopy()
			free.Sub(reserved[n.Name][name])
			// A node with nothing left holds no pod: it is no capacity, not
			// a capacity of zero every request would be fitted to.
			if best, ok := out[name]; free.Sign() > 0 && (!ok || free.Cmp(best) > 0) {
				out[name] = free
			}
		}
	}
	return out
}

func ready(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// live is false for a pod that ran to completion, which holds nothing on its
// node any more.
func live(p *corev1.Pod) bool {
	return p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed
}

func ownedByDaemonSet(p *corev1.Pod) bool {
	owner := metav1.GetControllerOf(p)
	return owner != nil && owner.Kind == "DaemonSet"
}

// podRequests is what the scheduler counts p as requesting: its long-running
// containers together, sidecars included, or the most an init container needs
// while it runs beside the sidecars started before it, whichever is higher,
// plus the pod's overhead.
func podRequests(p *corev1.Pod) corev1.ResourceList {
	var running, sidecars, peak corev1.ResourceList
	for _, c := range p.Spec.Containers {
		running = sum(running, c.Resources.Requests)
	}
	for _, c := range p.Spec.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			sidecars = sum(sidecars, c.Resources.Requests)
			continue
		}
		peak = highest(peak, sum(sidecars, c.Resources.Requests))
	}
	return sum(highest(sum(running, sidecars), peak), p.Spec.Overhead)
}

func sum(a, b corev1.ResourceList) corev1.ResourceList {
	return combine(a, b, func(x *resource.Quantity, y resource.Quantity) { x.Add(y) })
}

func highest(a, b corev1.ResourceList) corev1.ResourceList {
	return combine(a, b, func(x *resource.Quantity, y resource.Quantity) {
		if y.Cmp(*x) > 0 {
			*x = y.DeepCopy()
		}
	})
}

func combine(a, b corev1.ResourceList, into func(*resource.Quantity, resource.Quantity)) corev1.ResourceList {
	out := make(corev1.ResourceList, len(a)+len(b))
	for name, q := range a {
		out[name] = q.DeepCopy()
	}
	for name, q := range b {
		acc := out[name]
		into(&acc, q)
		out[name] = acc
	}
	return out
}
