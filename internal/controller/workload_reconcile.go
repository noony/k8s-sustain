package controller

import (
	"context"
	"strings"

	"github.com/go-logr/logr"
	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/autoscaler"
	"github.com/noony/k8s-sustain/internal/ledger"
	"github.com/noony/k8s-sustain/internal/wlrcache"
	"github.com/noony/k8s-sustain/internal/workload"
)

// applyResult is what one pass did with one live member, the apply step's
// only output: the result the ledger settles, and the decreases the downsize
// threshold held back on its pods.
type applyResult struct {
	ledger.Result
	member *workloadTarget
	// suppressed counts, per resource and direction, the member's pods on
	// which a threshold of the Policy withheld a change.
	suppressed map[workload.Suppression]int
}

// applied is res, what the pass did with member t, keyed for the ledger.
func applied(t *workloadTarget, res ledger.Result) applyResult {
	res.Member = t.key()
	return applyResult{Result: res, member: t}
}

// apply applies every identity's verdict to its live members not in backoff,
// one task per member so a large owner-name group spreads across the slots,
// and returns, per identity, exactly one result per live member, backed-off
// ones included. It keeps no retry or health state: the ledger settles the
// results from the pass's report.
//
// An identity whose decision could not be stored is not applied: the
// replacements of the pods it would evict read the stored Recommendation at
// admission, and would start on template resources. Its members fail on the
// store step instead.
//
// What is applied is what the pass stored, read from the object the record
// returned and never from the verdict: the webhook injects from that object,
// a DaemonSet's variants included, some of which the pass may have kept from
// an earlier one, and a pod judged against anything else would be evicted
// into the value it already runs.
func (r *PolicyReconciler) apply(
	ctx context.Context,
	policy *sustainv1alpha1.Policy,
	work []passIdentity,
	recs []recommendation,
	stored []recorded,
) [][]applyResult {
	logger := log.FromContext(ctx)
	out := make([][]applyResult, len(work))
	var g errgroup.Group
	g.SetLimit(r.WorkloadConcurrencyLimit)
	for i, w := range work {
		out[i] = make([]applyResult, len(w.backedOff)+len(w.run))
		for j, t := range w.backedOff {
			logger.V(1).Info("skipping workload in retry backoff", "target", t.key().String())
			out[i][j] = applied(t, ledger.Result{Kind: ledger.Skipped})
		}
		run := out[i][len(w.backedOff):]
		if stored[i].err != nil && len(w.run) > 0 {
			id := w.id.Key
			logger.Info("not applying: the identity's recommendation could not be stored for the webhook",
				"kind", id.OwnerKind, "name", id.OwnerName, "namespace", id.Namespace,
				"members", len(w.run), "err", stored[i].err.Error())
			for j, t := range w.run {
				run[j] = applied(t, ledger.Result{Kind: ledger.Failed, Step: workload.StepStore, Err: stored[i].err})
			}
			continue
		}
		// Only what this pass computed is applied: a Recommendation the
		// object keeps from an earlier pass is served, never enforced.
		var target workload.Recommendation
		if recs[i].outcome == sustainv1alpha1.OutcomeComputed {
			target = wlrcache.Held(stored[i].wlr, policy.Name)
		}
		for j, t := range w.run {
			g.Go(func() error {
				run[j] = r.reconcileWorkload(ctx, policy, t, recs[i], target)
				return nil
			})
		}
	}
	_ = g.Wait()
	return out
}

// reconcileWorkload applies an identity's recommendation to a single workload
// target and emits its events. It does not compute anything and does not
// write the WorkloadRecommendation — the recommendation pass and its record
// did both, once for the identity, before any member reached this function.
//
// rec is the identity's verdict and target the Recommendation the pass stored
// for it, which covers the union of the identity's members' containers:
// workload.Apply narrows it to the member's, and resolves it for each pod of
// a DaemonSet by its node's size. The verdict's fetch failure is reported as
// each member's failed prometheus step, because retry state is kept per real
// workload object.
func (r *PolicyReconciler) reconcileWorkload(
	ctx context.Context,
	policy *sustainv1alpha1.Policy,
	t *workloadTarget,
	rec recommendation,
	target workload.Recommendation,
) applyResult {
	// Early bail-out if the parent reconcile context has already been cancelled
	// (typically a manager shutdown mid-batch). Without this, queued workers
	// still start pod reads and writes that will each fail through their own
	// timeout path, slowing graceful shutdown.
	if ctx.Err() != nil {
		return applied(t, ledger.Result{Kind: ledger.Skipped})
	}

	logger := log.FromContext(ctx).WithValues("kind", t.Kind, "name", t.Name, "namespace", t.Namespace)
	ctx = log.IntoContext(ctx, logger)

	if info, ok := rec.autoscalers.Members[t.Name]; ok && info.Kind != autoscaler.KindNone {
		r.recorder.Eventf(t.Object, nil, corev1.EventTypeNormal, "AutoscalerDetected", "AutoscalerDetected",
			"%s %s detected targeting %s/%s", info.Kind, info.Name, t.Kind, t.Name)
	}

	if rec.err != nil {
		return applied(t, ledger.Result{Kind: ledger.Failed, Step: workload.StepPrometheus, Err: rec.err})
	}

	res := r.patcher.Apply(ctx, t.Member, target, workload.ApplySettingsFor(policy, t.Kind, r.RecommendOnly))
	r.reportChanges(logger, t, res)
	// No event for a withheld change: it stays withheld until something else
	// changes, and the event would repeat every pass (docs/adr/0013).
	if kept := res.Withheld[workload.WithheldLastReady]; len(kept) > 0 {
		logger.Info("eviction withheld: it would leave the workload with no Ready pod",
			"pods", kept,
			"override", "spec.rightSizing.update.eviction.lastReadyPod: Evict")
	}
	if kept := res.Withheld[workload.WithheldQuota]; len(kept) > 0 {
		logger.Info("change withheld: the namespace's quota has no room for it", "pods", kept)
	}
	if kept := res.Withheld[workload.WithheldMaintenance]; len(kept) > 0 {
		logger.Info("change withheld: no maintenance window of the Policy allows it now", "pods", kept)
	}
	return resultOf(t, res)
}

// The recorder counts an event again, under its first note, when only the
// note differs from one it holds: the two ways a pod is changed are told apart
// by their action.
const (
	actionResize = "Resize"
	actionEvict  = "Evict"
)

// reportChanges emits one ResourcesUpdated event per way the pass changed
// pods of member t, a pass that failed afterwards included: what it did to
// those pods is done. A note holds nothing that differs from one pass to the
// next but the containers; the pods are in the log.
func (r *PolicyReconciler) reportChanges(logger logr.Logger, t *workloadTarget, res workload.Result) {
	if len(res.Resized) > 0 {
		r.recorder.Eventf(t.Object, nil, corev1.EventTypeNormal, "ResourcesUpdated", actionResize,
			"Resized pods in place to the recommended resources for containers: %s", strings.Join(res.ResizedContainers, ", "))
	}
	if len(res.Evicted) > 0 {
		r.recorder.Eventf(t.Object, nil, corev1.EventTypeNormal, "ResourcesUpdated", actionEvict,
			"Evicted pods to replace them with the recommended resources for containers: %s", strings.Join(res.EvictedContainers, ", "))
	}
	if res.Changed() > 0 {
		logger.Info("workload resources updated",
			"resized", res.Resized, "resizedContainers", res.ResizedContainers,
			"evicted", res.Evicted, "evictedContainers", res.EvictedContainers)
	}
}

// resultOf is the ledger's view of what Apply did with member t.
func resultOf(t *workloadTarget, res workload.Result) applyResult {
	settled := ledger.Result{Kind: ledger.Done, Pods: res.Pods}
	for why, pods := range res.Withheld {
		if settled.Withheld == nil {
			settled.Withheld = make(map[workload.Withholding]int, len(res.Withheld))
		}
		settled.Withheld[why] = len(pods)
	}
	switch {
	case res.Kind == workload.ResultFailed:
		settled = ledger.Result{Kind: ledger.Failed, Step: res.Step, Err: res.Err}
	case res.Kind == workload.ResultIdle:
		settled = ledger.Result{Kind: ledger.Idle}
	case !res.Counted:
		settled = ledger.Result{Kind: ledger.Uncounted}
	}
	out := applied(t, settled)
	out.suppressed = res.Suppressed
	return out
}
