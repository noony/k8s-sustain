package workload

import (
	"maps"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Recommendation is what an identity's pods should run, by container: one
// value over all nodes and, for a DaemonSet sized per node size, one variant
// per node size it is trusted on (docs/adr/0016). The zero value recommends
// nothing.
type Recommendation struct {
	// AllNodes is what a pod runs unless a variant covers its node.
	AllNodes map[string]ContainerRecommendation
	// Variants holds each trusted variant by node size. Only a DaemonSet has
	// any.
	Variants map[string]map[string]ContainerRecommendation
}

// ForNodeSize is the Recommendation of a pod on a node of size: that size's
// variant, completed with the value over all nodes for each container and
// each resource the variant does not size, or the value over all nodes when
// the size has no variant. An empty size is a node whose size is not known.
// It is the one place a pod's Recommendation is picked, for the webhook and
// the Patcher alike.
//
// A variant is never served without the value over all nodes: whatever
// withholds the one withholds the other.
func (r Recommendation) ForNodeSize(size string) map[string]ContainerRecommendation {
	variant := r.Variants[size]
	if len(variant) == 0 || len(r.AllNodes) == 0 {
		return r.AllNodes
	}
	out := maps.Clone(r.AllNodes)
	for name, rec := range variant {
		out[name] = rec.completedWith(r.AllNodes[name])
	}
	return out
}

// completedWith is c with each resource it holds no value for taken from
// fallback. A resource moves whole, request and limit together: a variant's
// request under a limit computed for another request could exceed it. A
// variant can hold one resource alone: a size known only by a live OOM kill
// has memory and no CPU.
func (c ContainerRecommendation) completedWith(fallback ContainerRecommendation) ContainerRecommendation {
	if c.CPURequest == nil && c.CPULimit == nil && !c.RemoveCPULimit {
		c.CPURequest, c.CPULimit, c.RemoveCPULimit = fallback.CPURequest, fallback.CPULimit, fallback.RemoveCPULimit
	}
	if c.MemoryRequest == nil && c.MemoryLimit == nil && !c.RemoveMemoryLimit {
		c.MemoryRequest, c.MemoryLimit, c.RemoveMemoryLimit = fallback.MemoryRequest, fallback.MemoryLimit, fallback.RemoveMemoryLimit
	}
	return c
}

// narrowed is r for the containers declared alone.
func (r Recommendation) narrowed(containers, initContainers []corev1.Container) Recommendation {
	out := Recommendation{AllNodes: Inject(containers, initContainers, false, r.AllNodes).Recs}
	for size, variant := range r.Variants {
		recs := Inject(containers, initContainers, false, variant).Recs
		if len(recs) == 0 {
			continue
		}
		if out.Variants == nil {
			out.Variants = make(map[string]map[string]ContainerRecommendation, len(r.Variants))
		}
		out.Variants[size] = recs
	}
	return out
}

// NodeOf names the node pod runs on or is bound for: its spec.nodeName, or
// else the one node every term of its required node affinity names in a
// matchFields on metadata.name, which is how the DaemonSet controller pins
// each pod it creates before the scheduler binds it. It is false for a pod
// that names no node, or that may land on more than one.
func NodeOf(pod *corev1.Pod) (string, bool) {
	if pod.Spec.NodeName != "" {
		return pod.Spec.NodeName, true
	}
	affinity := pod.Spec.Affinity
	if affinity == nil || affinity.NodeAffinity == nil || affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return "", false
	}
	node := ""
	// Terms are alternatives: one that names another node, or none, leaves
	// the pod free to land elsewhere.
	for _, term := range affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		name, ok := nodeNamedBy(term)
		if !ok || (node != "" && name != node) {
			return "", false
		}
		node = name
	}
	return node, node != ""
}

func nodeNamedBy(term corev1.NodeSelectorTerm) (string, bool) {
	node := ""
	for _, req := range term.MatchFields {
		if req.Key != metav1.ObjectNameField {
			continue
		}
		if req.Operator != corev1.NodeSelectorOpIn || len(req.Values) != 1 || (node != "" && req.Values[0] != node) {
			return "", false
		}
		node = req.Values[0]
	}
	return node, node != ""
}
