package dashboard

import (
	"context"
	"slices"
	"time"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/capacity"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/workload"
)

// nodeSizeVariant is a DaemonSet's variant for one node size, as the detail
// page shows the stored one and the Simulator the one it computed.
type nodeSizeVariant struct {
	NodeSize string `json:"nodeSize"`
	// Nodes is how many nodes of the size the cluster has now, whatever
	// their condition; absent when the nodes could not be read.
	Nodes *int `json:"nodes,omitempty"`
	// Since is when the identity began to have data for the size, unset
	// while it has none.
	Since string `json:"since,omitempty"`
	// Trusted is false for a size with no values of its own yet, whose pods
	// get the Recommendation over all nodes. Containers and Trace are set
	// only when it is true.
	Trusted    bool                                      `json:"trusted"`
	Containers map[string]simulationContainerResult      `json:"containers,omitempty"`
	Trace      map[string]sustainv1alpha1.ContainerTrace `json:"trace,omitempty"`
	// Retained is storedRecommendation.Retained for a stored variant; a
	// Simulation retains nothing.
	Retained map[string]retainedResources `json:"retained,omitempty"`
}

// nodesOfSize reads how many nodes the cluster has of each size, through the
// reader a Simulation is fitted from. It answers nil for every size when the
// nodes cannot be read: the variants are shown without their node count.
func (s *Server) nodesOfSize(ctx context.Context) func(size string) *int {
	sizes, err := s.Capacity.Sizes(ctx)
	if err != nil {
		s.Logger.Error(err, "reading the nodes' sizes failed; the variants are shown without their node count")
		return func(string) *int { return nil }
	}
	return func(size string) *int {
		n := sizes.Nodes(size)
		return &n
	}
}

// storedVariants is the variants wlr holds, smallest node size first; nil for
// an identity that holds none, which is every identity but a DaemonSet sized
// per node size.
func (s *Server) storedVariants(ctx context.Context, wlr *sustainv1alpha1.WorkloadRecommendation) []nodeSizeVariant {
	if len(wlr.Status.Variants) == 0 {
		return nil
	}
	nodes := s.nodesOfSize(ctx)
	out := make([]nodeSizeVariant, 0, len(wlr.Status.Variants))
	for size, v := range wlr.Status.Variants {
		variant := nodeSizeVariant{NodeSize: size, Nodes: nodes(size), Since: rfc3339(v.Since.Time), Trusted: v.Trusted()}
		if variant.Trusted {
			variant.Containers = make(map[string]simulationContainerResult, len(v.Containers))
			for name, rec := range v.Containers {
				variant.Containers[name] = renderedRecommendation(workload.ContainerRecommendation(rec))
			}
			variant.Trace = v.Trace
			variant.Retained = retainedIn(v.Trace)
		}
		out = append(out, variant)
	}
	sortBySize(out)
	return out
}

// simulatedVariants computes each variant Assemble made of a DaemonSet, as
// the controller's pass does, smallest node size first; nil for an identity
// Assemble made none of. A size the computation recommends nothing for, Too
// young or without data, is not trusted.
func (s *Server) simulatedVariants(ctx context.Context, variants *recommender.Variants) []nodeSizeVariant {
	if variants == nil || len(variants.BySize) == 0 {
		return nil
	}
	nodes := s.nodesOfSize(ctx)
	out := make([]nodeSizeVariant, 0, len(variants.BySize))
	for _, v := range variants.BySize {
		variant := nodeSizeVariant{NodeSize: v.NodeSize, Nodes: nodes(v.NodeSize), Since: rfc3339(v.Since)}
		if res := recommender.Compute(v.Request); res.Outcome == recommender.Recommended {
			variant.Trusted = true
			variant.Containers = simulationContainers(res, v.Request.Inputs())
			variant.Trace = res.Traces
		}
		out = append(out, variant)
	}
	sortBySize(out)
	return out
}

func sortBySize(variants []nodeSizeVariant) {
	slices.SortFunc(variants, func(a, b nodeSizeVariant) int { return capacity.CompareSizes(a.NodeSize, b.NodeSize) })
}

// rfc3339 renders t for the API, empty for no time.
func rfc3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// renderedRecommendation renders one container's Recommendation for the API.
func renderedRecommendation(rec workload.ContainerRecommendation) simulationContainerResult {
	out := simulationContainerResult{CPULimitRemoved: rec.RemoveCPULimit, MemoryLimitRemoved: rec.RemoveMemoryLimit}
	if rec.CPURequest != nil {
		out.CPURequest = rec.CPURequest.String()
	}
	if rec.MemoryRequest != nil {
		out.MemoryRequest = rec.MemoryRequest.String()
	}
	if rec.CPULimit != nil {
		out.CPULimit = rec.CPULimit.String()
	}
	if rec.MemoryLimit != nil {
		out.MemoryLimit = rec.MemoryLimit.String()
	}
	return out
}
