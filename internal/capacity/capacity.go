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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/noony/k8s-sustain/internal/cache"
)

// Room is, per resource, how much a pod can request on a set of nodes. Each
// resource is taken on its own, so two resources may come from different
// nodes: it is a bound, not a node. A resource it lacks has no capacity
// known. A Room a Reader returned is shared with its other callers: never
// modify it.
type Room corev1.ResourceList

// Of is the capacity of the resource named name, false when none is known.
func (r Room) Of(name corev1.ResourceName) (resource.Quantity, bool) {
	q, ok := r[name]
	return q, ok
}

// Largest is the most a pod can request on any node: over the nodes that are
// Ready and not cordoned, the highest allocatable less the requests of the
// DaemonSet-owned pods running there. It lacks every resource when no node is
// schedulable.
type Largest = Room

const (
	// ttl is how long a read is served: node capacity moves with node
	// rotations and DaemonSet rollouts, not within a pass.
	ttl = time.Minute
	// readDeadline bounds one read, which Lists every Node and every Pod.
	readDeadline = 30 * time.Second
)

// Reader reads the cluster's nodes and the DaemonSet pods on them, and serves
// what it read for a minute. A process keeps one, so every pass and every
// Simulation within the minute share one read, and concurrent callers one
// fetch. A failed read is not kept: the next caller reads again.
type Reader struct {
	nodes *cache.ReadThrough[struct{}, snapshot]
}

// snapshot is one read of the cluster.
type snapshot struct {
	largest Largest
	sizes   Sizes
}

// NewReader returns a Reader over r, whose reads age on clk; a nil clk is the
// wall clock.
func NewReader(r client.Reader, clk clock.PassiveClock) *Reader {
	return &Reader{nodes: cache.NewReadThrough(
		cache.NewLRU[struct{}, snapshot](1, ttl, clk),
		readDeadline,
		func(ctx context.Context, _ struct{}) (snapshot, error) { return read(ctx, r) },
		nil,
	)}
}

// Largest is the cluster's Largest as last read, read again once it is older
// than a minute.
func (r *Reader) Largest(ctx context.Context) (Largest, error) {
	snap, err := r.nodes.Get(ctx, struct{}{})
	return snap.largest, err
}

// Sizes is the cluster's Sizes, from the read Largest is served from.
func (r *Reader) Sizes(ctx context.Context) (Sizes, error) {
	snap, err := r.nodes.Get(ctx, struct{}{})
	return snap.sizes, err
}

func read(ctx context.Context, r client.Reader) (snapshot, error) {
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		return snapshot{}, fmt.Errorf("listing nodes: %w", err)
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods); err != nil {
		return snapshot{}, fmt.Errorf("listing pods: %w", err)
	}
	reserved := reservedOn(pods.Items)
	return snapshot{largest: largestOf(nodes.Items, reserved), sizes: sizesOf(nodes.Items, reserved)}, nil
}

// reservedOn is what each node's DaemonSet pods request, by node name, then
// by the DaemonSet controlling them.
func reservedOn(pods []corev1.Pod) map[string]map[types.UID]corev1.ResourceList {
	out := map[string]map[types.UID]corev1.ResourceList{}
	for i := range pods {
		p := &pods[i]
		owner := metav1.GetControllerOf(p)
		if p.Spec.NodeName == "" || !live(p) || owner == nil || owner.Kind != "DaemonSet" {
			continue
		}
		byOwner := out[p.Spec.NodeName]
		if byOwner == nil {
			byOwner = map[types.UID]corev1.ResourceList{}
			out[p.Spec.NodeName] = byOwner
		}
		byOwner[owner.UID] = sum(byOwner[owner.UID], podRequests(p))
	}
	return out
}

func largestOf(nodes []corev1.Node, reserved map[string]map[types.UID]corev1.ResourceList) Largest {
	out := Largest{}
	for i := range nodes {
		n := &nodes[i]
		if !schedulable(n) {
			continue
		}
		var daemonSets corev1.ResourceList
		for _, requests := range reserved[n.Name] {
			daemonSets = sum(daemonSets, requests)
		}
		for name, free := range freeOf(n.Status.Allocatable, daemonSets) {
			if best, ok := out[name]; !ok || free.Cmp(best) > 0 {
				out[name] = free
			}
		}
	}
	return out
}

// freeOf is the CPU and memory of allocatable left once reserved is served. A
// resource with nothing left is left out: a node that holds no pod is no
// capacity, not a capacity of zero every request would be fitted to.
func freeOf(allocatable, reserved corev1.ResourceList) corev1.ResourceList {
	out := corev1.ResourceList{}
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		q, ok := allocatable[name]
		if !ok {
			continue
		}
		// A copy: the Node may be the informer cache's own.
		free := q.DeepCopy()
		free.Sub(reserved[name])
		if free.Sign() > 0 {
			out[name] = free
		}
	}
	return out
}

func schedulable(n *corev1.Node) bool {
	return !n.Spec.Unschedulable && ready(n)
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
