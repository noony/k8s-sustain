package recommender

import (
	"context"
	"maps"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/capacity"
	"github.com/noony/k8s-sustain/internal/inventory"
)

// Variants is how a DaemonSet identity is sized per node size
// (docs/adr/0016): beside its Request over all nodes, one Request per node
// size it has inputs for.
type Variants struct {
	// BySize holds the identity's variants, sorted by node size.
	BySize []Variant
	// Present lists, sorted, the node sizes the cluster has a node of now.
	// Empty when the nodes could not be read.
	Present []string
}

// Variant is a DaemonSet identity's Request for one node size: the Request
// over all nodes on the inputs of the pods on nodes of that size alone, dated
// by when the identity first had them, and fitted to that size's nodes.
type Variant struct {
	NodeSize string
	// Since is when the identity first had inputs for the size: what its
	// WorkloadRecommendation stores for the variant, or the instant the
	// Request computes as of for a size it stores none of yet. The age gate
	// measures it, so a size is Too young for MinWorkloadAge after its first
	// inputs unless a signal excuses it.
	Since   time.Time
	Request Request
}

// sizedPerNode reports whether spec sizes id per node size: a DaemonSet,
// whose pods each stay on one node for life, unless spec sizes DaemonSets
// over all nodes.
func sizedPerNode(spec sustainv1alpha1.RightSizingSpec, id *inventory.Identity) bool {
	return id.Key.OwnerKind == daemonSetKind && spec.DaemonSetSizing != sustainv1alpha1.DaemonSetSizingAllNodes
}

// readSizes reads the cluster's nodes by size when spec sizes one of ids per
// node size, and is the zero Sizes otherwise. It returns before the fetch
// starts, which counts the sizes present. A failed read is logged once and
// answers no size: the identities still get the variants their inputs hold,
// unfitted.
func readSizes(ctx context.Context, nodes Capacity, spec sustainv1alpha1.RightSizingSpec, ids []*inventory.Identity) capacity.Sizes {
	if !slices.ContainsFunc(ids, func(id *inventory.Identity) bool { return sizedPerNode(spec, id) }) {
		return capacity.Sizes{}
	}
	sizes, err := nodes.Sizes(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "reading the nodes' sizes failed; the variants of DaemonSets are not fitted to their node size")
		return capacity.Sizes{}
	}
	return sizes
}

// variantsOf is id's variants under spec: allNodes, its Request over all
// nodes, on each size's inputs in turn. A variant sizes the containers
// allNodes sizes, or for an identity the inventory has not seen those its own
// inputs report, and is fitted to the nodes of its size less what the other
// DaemonSets request there, where spec fits requests at all.
func variantsOf(spec sustainv1alpha1.RightSizingSpec, id *inventory.Identity, allNodes Request, bySize map[string]*WorkloadInputs, sizes capacity.Sizes) *Variants {
	out := &Variants{Present: sizes.Present()}
	own := make([]types.UID, len(id.Members))
	for i, m := range id.Members {
		own[i] = m.Object.GetUID()
	}
	for _, size := range slices.Sorted(maps.Keys(bySize)) {
		req := allNodes
		req.inputs = bySize[size]
		req.since = firstSeen(id, size, allNodes.now)
		req.containers, req.limitsUndefined = defaulted(req.bounds, sizedContainers(spec, id, req.inputs))
		req.fit = nil
		if spec.NodeFit != sustainv1alpha1.NodeFitDisabled {
			req.fit = fitTo(spec, id, sizes.Capacity(size, own...), req.bounds)
		}
		out.BySize = append(out.BySize, Variant{NodeSize: size, Since: req.since, Request: req})
	}
	return out
}

// firstSeen is when id first had inputs for size: the time its stored variant
// of that size records, or now for a size it stores none of.
func firstSeen(id *inventory.Identity, size string, now time.Time) time.Time {
	if id.Recommendation != nil {
		if v, ok := id.Recommendation.Status.Variants[size]; ok && !v.Since.IsZero() {
			return v.Since.Time
		}
	}
	return now
}
