package controller

import (
	"context"
	"time"

	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/autoscaler"
	"github.com/noony/k8s-sustain/internal/inventory"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/wlrcache"
	"github.com/noony/k8s-sustain/internal/workload"
)

// recommendation is the recommendation pass's verdict on one identity, the
// zero value for one the pass left out of the fetch.
type recommendation struct {
	// outcome is what the pass records for the identity.
	outcome sustainv1alpha1.RecommendationOutcome
	// recs is the identity's Recommendation and traces how it was derived,
	// both set only for a Computed outcome.
	recs   map[string]workload.ContainerRecommendation
	traces map[string]sustainv1alpha1.ContainerTrace
	// withoutData is the resources the computation had no data for, which
	// keep what the WorkloadRecommendation holds; set with recs.
	withoutData map[string][]corev1.ResourceName
	// inputs is what the identity was computed from, nil unless fetched.
	inputs *recommender.WorkloadInputs
	// autoscalers is what targets each of the identity's members, read for
	// every identity the pass fetched.
	autoscalers autoscaler.Group
	// err is why the inputs are unavailable, set only for a FetchFailed
	// outcome.
	err error
	// variants is what the pass decided for the identity's variants, nil
	// unless the identity was computed.
	variants *wlrcache.Variants
	computed
}

// computed is what computing an identity found besides its Recommendation.
type computed struct {
	// autoscaler is the one the Recommendation was shaped against, nil
	// unless the identity was computed; mismatch is whether its members
	// disagree on theirs.
	autoscaler *autoscaler.Info
	mismatch   bool
	oomFloors  []oomFloor
}

// oomFloor is a container whose memory request the OOM floor determined.
type oomFloor struct {
	container string
	// reaction is how long after the live kill that drove the floor it
	// responded; live is false when no live kill did.
	reaction time.Duration
	live     bool
}

// decision is what the verdict records in the identity's
// WorkloadRecommendation.
func (rec recommendation) decision(departed bool) wlrcache.Decision {
	return wlrcache.Decision{
		Departed: departed, Outcome: rec.outcome,
		Recs: rec.recs, Traces: rec.traces, WithoutData: rec.withoutData,
		Variants: rec.variants,
	}
}

// recommend is the recommendation pass: one verdict per identity on the
// work-list, in its order. An identity whose live members are all in retry
// backoff is not fetched; every other identity is assembled in one batch
// (recommender.Assemble) and then computed, in parallel, before anything is
// written or applied.
func (r *PolicyReconciler) recommend(ctx context.Context, policy *sustainv1alpha1.Policy, work []passIdentity) []recommendation {
	out := make([]recommendation, len(work))
	var ids []*inventory.Identity
	var at []int
	for i, w := range work {
		if !w.fetched() {
			continue
		}
		ids = append(ids, w.id)
		at = append(at, i)
	}

	// One autoscaler snapshot per pass; it lists each namespace once, lazily.
	began := time.Now()
	assembled := recommender.Assemble(ctx, r.Inputs, autoscaler.NewNamespacedSnapshot(r.Client), r.Capacity, r.Bounds, r.Clock.Now, policy.Spec.RightSizing, ids)
	// What a pass costs Prometheus, whatever started it: a pass the surge
	// watcher triggers fetches every identity of its Policy too.
	log.FromContext(ctx).V(1).Info("recommendation inputs fetched",
		"policy", policy.Name, "identities", len(ids), "duration", time.Since(began).String())

	var g errgroup.Group
	g.SetLimit(r.WorkloadConcurrencyLimit)
	for k, a := range assembled {
		i := at[k]
		if a.Err != nil {
			out[i] = recommendation{outcome: sustainv1alpha1.OutcomeFetchFailed, autoscalers: a.Autoscaler, err: a.Err}
			continue
		}
		g.Go(func() error {
			out[i] = computeIdentity(ctx, ids[k], a)
			return nil
		})
	}
	_ = g.Wait()
	logUnsized(ctx, ids, assembled)
	return out
}

// logUnsized logs, once per pass, the DaemonSets sized per node size that
// have usage and no inputs for any size: the sign that the per-size recording
// rules record nothing, as when kube-state-metrics' kube_pod_info or
// kube_node_status_capacity is not scraped. Each keeps its Recommendation
// over all nodes, which every pod gets: recording the pass takes their values
// from the variants of the sizes the cluster has nodes of.
func logUnsized(ctx context.Context, ids []*inventory.Identity, assembled []recommender.Assembled) {
	var unsized []string
	for k, a := range assembled {
		if a.Err == nil && a.Variants != nil && len(a.Variants.BySize) == 0 && a.Request.Inputs().Resolved() {
			unsized = append(unsized, ids[k].Key.Namespace+"/"+ids[k].Key.OwnerName)
		}
	}
	if len(unsized) == 0 {
		return
	}
	log.FromContext(ctx).Info("no data per node size for these DaemonSets, whose pods all get their Recommendation over all nodes; "+
		"the per-size recording rules need kube_pod_info and kube_node_status_capacity from kube-state-metrics",
		"daemonSets", unsized)
}

// computeVariants computes each of an assembled identity's variants, once
// per node size, as computeIdentity computes its Request over all nodes. A
// size that is Too young holds no values, and one whose inputs justify no
// request at any age is left out, as a size without inputs is: wlrcache
// treats both as a size without data.
func computeVariants(a recommender.Assembled) *wlrcache.Variants {
	if a.Variants == nil {
		return &wlrcache.Variants{}
	}
	out := &wlrcache.Variants{
		PerNodeSize: true,
		Present:     a.Variants.Present,
		BySize:      make(map[string]wlrcache.Variant, len(a.Variants.BySize)),
	}
	for _, v := range a.Variants.BySize {
		res := recommender.Compute(v.Request)
		if len(res.Recs) == 0 {
			continue
		}
		variant := wlrcache.Variant{Since: v.Since}
		if res.Outcome == recommender.Recommended {
			variant.Recs, variant.Traces, variant.WithoutData = res.Recs, res.Traces, res.WithoutData
		}
		out.BySize[v.NodeSize] = variant
	}
	return out
}

// computeIdentity computes one assembled identity's verdict. It runs once per
// identity, never per member: members share one Prometheus series and one
// WorkloadRecommendation, so per-member computation produced competing
// answers.
func computeIdentity(ctx context.Context, id *inventory.Identity, a recommender.Assembled) recommendation {
	key := id.Key
	info := a.Autoscaler.Info
	res := recommendation{
		inputs:      a.Request.Inputs(),
		autoscalers: a.Autoscaler,
		variants:    computeVariants(a),
		computed:    computed{autoscaler: &info, mismatch: len(a.Autoscaler.Disagreeing) > 0},
	}
	if res.mismatch {
		log.FromContext(ctx).V(1).Info("owner-name group members disagree on autoscaler state; "+
			"the shared recommendation is shaped by the first member by name that HAS an autoscaler",
			"namespace", key.Namespace, "ownerKind", key.OwnerKind, "ownerName", key.OwnerName,
			"governingAutoscaler", info.Kind, "disagreeing", a.Autoscaler.Disagreeing)
	}
	out := recommender.Compute(a.Request)
	res.outcome = out.Outcome.Recorded()
	switch out.Outcome {
	case recommender.TooYoung:
		log.FromContext(ctx).Info("skipping recommendation: workload too young",
			"kind", key.OwnerKind, "name", key.OwnerName, "namespace", key.Namespace,
			"age", recommender.AgeForLog(id.Since, a.Request.Now()), "minAge", recommender.MinWorkloadAge)
	case recommender.Recommended:
		res.recs = out.Recs
		res.traces = out.Traces
		res.withoutData = out.WithoutData
		res.oomFloors = oomFloorsOf(out.Traces, a.Request.Now())
	}
	return res
}

// oomFloorsOf reads, from the OOM floor stage of each container's trace,
// the containers whose memory request the floor determined as of now.
func oomFloorsOf(traces map[string]sustainv1alpha1.ContainerTrace, now time.Time) []oomFloor {
	var out []oomFloor
	for container, tr := range traces {
		floor, ok := recommender.TracedOOMFloor(tr)
		if !ok || !floor.Determined {
			continue
		}
		f := oomFloor{container: container}
		if !floor.LiveKillAt.IsZero() {
			f.reaction, f.live = now.Sub(floor.LiveKillAt), true
		}
		out = append(out, f)
	}
	return out
}
