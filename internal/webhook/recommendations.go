package webhook

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/log"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/capacity"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/wlrcache"
	"github.com/noony/k8s-sustain/internal/workload"
)

// storedRecommendation reads the WorkloadRecommendation the controller keeps
// for id, nil when there is none. It is the webhook's only recommendation
// source: it never queries Prometheus itself.
func (h *Handler) storedRecommendation(ctx context.Context, id promclient.WorkloadIdentity) (*sustainv1alpha1.WorkloadRecommendation, error) {
	key := wlrcache.Key(id)
	var wlr sustainv1alpha1.WorkloadRecommendation
	err := h.Client.Get(ctx, key, &wlr)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading WorkloadRecommendation %s: %w", key, err)
	}
	return &wlr, nil
}

// variantFor is the node size whose variant of rec pod is served under
// policy, empty when it is served the Recommendation over all nodes: rec
// holds no variant, the pod names no single node (workload.NodeOf), the Node
// informer does not hold that node or cannot be read, the node reports no
// capacity, or rec holds no variant of its size. A pod on a large node served
// a small node's variant would be under-sized, so every doubt ends on the
// Recommendation over all nodes. The node is read from the informer cache,
// never from the apiserver.
//
// A Policy sizing DaemonSets over all nodes serves no variant either: the
// stored ones outlive the setting until its next pass removes them, and the
// setting is what an operator reaches for when a variant under-sizes pods.
func (h *Handler) variantFor(ctx context.Context, pod *corev1.Pod, policy *sustainv1alpha1.Policy, rec workload.Recommendation) string {
	if len(rec.Variants) == 0 || policy.Spec.RightSizing.DaemonSetSizing == sustainv1alpha1.DaemonSetSizingAllNodes {
		return ""
	}
	node, ok := workload.NodeOf(pod)
	if !ok {
		return ""
	}
	size, sized, err := capacity.ReadNodeSize(ctx, h.Client, node)
	if err != nil {
		log.FromContext(ctx).V(1).Info("node size unreadable, serving the Recommendation over all nodes", "node", node, "err", err.Error())
		return ""
	}
	if _, held := rec.Variants[size]; !sized || !held {
		return ""
	}
	return size
}

// recommendationSource is the RecommendationSourceTotal label of a verdict.
func recommendationSource(v wlrcache.Verdict) string {
	switch v {
	case wlrcache.Absent:
		return RecSourceMissing
	case wlrcache.Undecided:
		return RecSourceUndecided
	case wlrcache.NoData:
		return RecSourceNoData
	case wlrcache.Withheld:
		return RecSourceOtherPolicy
	case wlrcache.Stale:
		return RecSourceStale
	case wlrcache.Retained:
		return RecSourceRetained
	default:
		return RecSourceHit
	}
}
