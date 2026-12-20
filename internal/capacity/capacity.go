// Package capacity reads how much a pod can request on the cluster's nodes,
// and which of them a pod can land on.
// It only reads: Nodes and Pods, and the PersistentVolumeClaims,
// PersistentVolumes and StorageClasses that tie a pod to some nodes.
// k8s-sustain never creates, cordons or drains a node.
package capacity

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"sync"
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

// Offer is what one node has left for a pod, both resources at once: its
// allocatable less the requests of its DaemonSet pods and mirror pods, less
// the margin. Both are above zero.
type Offer struct {
	CPU, Memory resource.Quantity
}

// Room is the offer as a Room of both resources.
func (o Offer) Room() Room {
	return Room{corev1.ResourceCPU: o.CPU, corev1.ResourceMemory: o.Memory}
}

// Candidates is the nodes a pod can land on (docs/adr/0018), as what they
// offer. The zero value is no candidate: no capacity is known, which is not
// a capacity of zero.
type Candidates struct {
	// Offers are the distinct offers of the candidates, without those another
	// offer equals or exceeds on both resources, the most CPU first.
	Offers []Offer
	// Nodes is how many nodes are candidates.
	Nodes int
}

const (
	// ttl is how long a read is served: node capacity moves with node
	// rotations and DaemonSet rollouts, not within a pass.
	ttl = time.Minute
	// readDeadline bounds one read, which Lists every Node and every Pod,
	// and the cluster's storage alongside.
	readDeadline = 30 * time.Second
	// ReadyFor is how long a node must have been Ready before a pod is fitted
	// to it: a node that lives a few minutes would raise Recommendations that
	// drop when it leaves (docs/adr/0018).
	ReadyFor = 10 * time.Minute
	// marginPercent is the part of what a node has left that no pod is fitted
	// into: what the kubelet reports as allocatable moves a little from one
	// node of a kind to the next.
	marginPercent = 1

	mebibyte = 1 << 20
)

// Reader reads the cluster's nodes, the DaemonSet and mirror pods on them
// and its storage, and serves what it read for a minute. A process keeps one, so every pass
// and every Simulation within the minute share one read, and concurrent
// callers one fetch. A failed read is not kept: the next caller reads again.
type Reader struct {
	nodes *cache.ReadThrough[struct{}, snapshot]
}

// snapshot is one read of the cluster.
type snapshot struct {
	nodes Nodes
	sizes Sizes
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

// Candidates is the nodes, as last read, a pod of every one of pods can land
// on at at: Nodes.Candidates on a read made again once it is older than a
// minute.
func (r *Reader) Candidates(ctx context.Context, at time.Time, pods []Placement) (Candidates, error) {
	snap, err := r.nodes.Get(ctx, struct{}{})
	if err != nil {
		return Candidates{}, err
	}
	return snap.nodes.Candidates(at, pods...), nil
}

// Sizes is the cluster's Sizes, from the read Candidates is served from.
func (r *Reader) Sizes(ctx context.Context) (Sizes, error) {
	snap, err := r.nodes.Get(ctx, struct{}{})
	return snap.sizes, err
}

func read(ctx context.Context, r client.Reader) (snapshot, error) {
	// Alongside the Nodes and the Pods and on a deadline of its own, so the
	// storage neither waits for them nor holds the read: through an informer,
	// a list that cannot sync, one the ClusterRole does not grant say, fails
	// only when its deadline expires. A read that fails before it needs the
	// storage gives it up and waits for it, leaving nothing running behind.
	storageCtx, cancel := context.WithTimeout(ctx, storageDeadline)
	stored := make(chan Storage, 1)
	go func() { stored <- readStorage(storageCtx, r) }()
	storage := sync.OnceValue(func() Storage { return <-stored })
	defer func() {
		cancel()
		storage()
	}()

	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		return snapshot{}, fmt.Errorf("listing nodes: %w", err)
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods); err != nil {
		return snapshot{}, fmt.Errorf("listing pods: %w", err)
	}
	reserved := reservedOn(pods.Items)
	return snapshot{
		nodes: nodesOf(nodes.Items, reserved, storageOf(storage())),
		sizes: sizesOf(nodes.Items, reserved),
	}, nil
}

// reservation is what a node holds for pods that run nowhere else.
type reservation struct {
	// daemonSets is what the node's DaemonSet pods request, by the DaemonSet
	// controlling them.
	daemonSets map[types.UID]corev1.ResourceList
	// mirrors is what the node's mirror pods request: a static pod holds its
	// requests on its node for the node's life.
	mirrors corev1.ResourceList
}

// except is what the node holds once the DaemonSets own are left out.
func (r reservation) except(own ...types.UID) corev1.ResourceList {
	out := r.mirrors
	for owner, requests := range r.daemonSets {
		if !slices.Contains(own, owner) {
			out = sum(out, requests)
		}
	}
	return out
}

// reservedOn is each node's reservation, by node name.
func reservedOn(pods []corev1.Pod) map[string]reservation {
	out := map[string]reservation{}
	for i := range pods {
		p := &pods[i]
		if p.Spec.NodeName == "" || !live(p) {
			continue
		}
		_, mirror := p.Annotations[corev1.MirrorPodAnnotationKey]
		owner := metav1.GetControllerOf(p)
		daemonSet := owner != nil && owner.Kind == "DaemonSet"
		if !mirror && !daemonSet {
			continue
		}
		held := out[p.Spec.NodeName]
		if mirror {
			held.mirrors = sum(held.mirrors, podRequests(p))
		} else {
			if held.daemonSets == nil {
				held.daemonSets = map[types.UID]corev1.ResourceList{}
			}
			held.daemonSets[owner.UID] = sum(held.daemonSets[owner.UID], podRequests(p))
		}
		out[p.Spec.NodeName] = held
	}
	return out
}

// freeOf is the CPU and memory of allocatable left once reserved is served,
// less the margin. A resource with nothing left is left out: a node that
// holds no pod is no capacity, not a capacity of zero every request would be
// fitted to.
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
		if free = lessMargin(name, free); free.Sign() > 0 {
			out[name] = free
		}
	}
	return out
}

// lessMargin is free less the margin, rounded down to what a request is
// written in: a whole millicore or MiB.
func lessMargin(name corev1.ResourceName, free resource.Quantity) resource.Quantity {
	const kept = 100 - marginPercent
	if name == corev1.ResourceCPU {
		return *resource.NewMilliQuantity(scale(free.MilliValue(), kept), resource.DecimalSI)
	}
	bytes := scale(free.Value(), kept)
	return *resource.NewQuantity(bytes-bytes%mebibyte, resource.BinarySI)
}

func scale(units, percent int64) int64 {
	n := new(big.Int).Mul(big.NewInt(units), big.NewInt(percent))
	return n.Div(n, big.NewInt(100)).Int64()
}

func schedulable(n *corev1.Node) bool {
	return !n.Spec.Unschedulable && ready(n)
}

func ready(n *corev1.Node) bool {
	_, ok := readySince(n)
	return ok
}

// readySince is when n last became Ready, false when it is not.
func readySince(n *corev1.Node) (time.Time, bool) {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.LastTransitionTime.Time, c.Status == corev1.ConditionTrue
		}
	}
	return time.Time{}, false
}

// live is false for a pod that ran to completion, which holds nothing on its
// node any more.
func live(p *corev1.Pod) bool {
	return p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed
}

// podRequests is what the scheduler counts p as requesting.
func podRequests(p *corev1.Pod) corev1.ResourceList {
	return specRequests(&p.Spec)
}

// specRequests is what the scheduler counts a pod of spec as requesting: its
// long-running containers together, sidecars included, or the most an init
// container needs while it runs beside the sidecars started before it,
// whichever is higher, plus the pod's overhead.
func specRequests(spec *corev1.PodSpec) corev1.ResourceList {
	var running, sidecars, peak corev1.ResourceList
	for _, c := range spec.Containers {
		running = sum(running, requested(c))
	}
	for _, c := range spec.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			sidecars = sum(sidecars, requested(c))
			continue
		}
		peak = highest(peak, sum(sidecars, requested(c)))
	}
	return sum(highest(sum(running, sidecars), peak), spec.Overhead)
}

// requested is the requests c runs with: those it declares, and its limit for
// a resource it declares no request of, which the apiserver gives a pod as
// its request and leaves out of a pod template.
func requested(c corev1.Container) corev1.ResourceList {
	out := c.Resources.Requests
	for name, limit := range c.Resources.Limits {
		if _, ok := out[name]; !ok {
			out = sum(out, corev1.ResourceList{name: limit})
		}
	}
	return out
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
