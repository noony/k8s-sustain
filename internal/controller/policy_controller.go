package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/governance"
	"github.com/noony/k8s-sustain/internal/inventory"
	"github.com/noony/k8s-sustain/internal/ledger"
	"github.com/noony/k8s-sustain/internal/maintenance"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/wlrcache"
	"github.com/noony/k8s-sustain/internal/workload"
)

// PolicyReconciler reconciles a Policy object.
type PolicyReconciler struct {
	client.Client
	Scheme            *runtime.Scheme
	ReconcileInterval time.Duration
	InPlaceUpdates    bool
	RecommendOnly     bool
	// Policies is shared by every pass, so a Policy's selector is compiled
	// once per version of it. It holds the namespaces no Policy governs.
	Policies *governance.PolicyLister
	// WorkloadConcurrencyLimit caps how many workloads one Reconcile processes
	// in parallel.
	WorkloadConcurrencyLimit int
	// PolicyConcurrencyLimit caps how many Policy objects reconcile in parallel.
	PolicyConcurrencyLimit int

	// Inputs fetches the recommendation inputs of a Policy's identities,
	// live OOM kills included when it is decorated by recommender.WithLiveOOMs.
	Inputs recommender.InputsFetcher
	// Capacity reads what the nodes a pod can land on hold, which a Policy's
	// Recommendations are fitted to. Required: one capacity.Reader for the
	// process, so every pass within its lifetime shares one read.
	Capacity recommender.Capacity
	// Bounds reads what a namespace's LimitRanges ask of its containers,
	// which a Policy's Recommendations are kept within. Required.
	Bounds recommender.Bounds
	// Clock dates a pass: its snapshot, the instant its recommendations are
	// computed and its inputs fetched as of, and its records. The patcher's
	// waits and ages run on it too. Required.
	Clock clock.Clock

	// RecycleReplacementTimeout caps how long the patcher waits for a replacement
	// pod to become Ready; it must cover node-autoscaling latency. Zero uses the
	// patcher default.
	RecycleReplacementTimeout time.Duration

	// ResizeDeferredTimeout is how long the kubelet may defer a request
	// increase before the pod is evicted. Zero uses the patcher default.
	ResizeDeferredTimeout time.Duration

	// RecommendationRetention is how long a Departed or Conflicted identity's
	// Recommendation is served and its WorkloadRecommendation kept, past its
	// last computation. The config rejects zero or less.
	RecommendationRetention time.Duration

	// OrphanReapInterval is how often orphaned WorkloadRecommendations are
	// reaped. Zero falls back to 10 minutes.
	OrphanReapInterval time.Duration

	// Triggers carries a Policy to reconcile without waiting for the
	// interval: one whose pod the OOM watcher saw killed (ObserveOOM) or one
	// the surge watcher found a risen container of (Trigger). Nil disables
	// both.
	Triggers chan event.GenericEvent

	recorder events.EventRecorder
	patcher  *workload.Patcher
	ledger   *ledger.Ledger

	series publisher
}

// ObserveOOM counts an OOM kill of container in a pod of id that policy
// governs, among the identity's other series, and triggers a pass of policy.
// That pass is also what forgets a policy deleted by the time the kill is
// counted, so the trigger waits for room instead of being dropped.
func (r *PolicyReconciler) ObserveOOM(ctx context.Context, policy string, id promclient.WorkloadIdentity, container string) {
	r.series.observedOOM(policy, id, container)
	r.send(policy, ctx.Done())
}

// Trigger asks for a pass of policy ahead of the interval and reports whether
// it was asked. It never waits: with no room on the channel the trigger is
// dropped, for a caller that asks again.
func (r *PolicyReconciler) Trigger(policy string) bool {
	return r.send(policy, noWait)
}

// noWait is closed: a wait on it is over before it starts.
var noWait = func() <-chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

// send is the one place a Policy is put on Triggers, and reports whether it
// was. With no room on the channel it waits for some until wait closes.
func (r *PolicyReconciler) send(policy string, wait <-chan struct{}) bool {
	if r.Triggers == nil {
		return false
	}
	ev := event.GenericEvent{Object: &sustainv1alpha1.Policy{ObjectMeta: metav1.ObjectMeta{Name: policy}}}
	// Tried on its own first: a select picks at random among ready cases, so
	// a wait already over would drop a trigger the channel has room for.
	select {
	case r.Triggers <- ev:
		return true
	default:
	}
	select {
	case r.Triggers <- ev:
		return true
	case <-wait:
		return false
	}
}

// triggered maps what Triggers carries to the reconcile of the Policy it
// names.
func triggered(_ context.Context, obj client.Object) []reconcile.Request {
	if obj == nil || obj.GetName() == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: obj.GetName()}}}
}

// SetupWithManager registers the PolicyReconciler with the given manager.
func (r *PolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.patcher = workload.New(r.Client, r.InPlaceUpdates,
		workload.WithClock(r.Clock),
		workload.WithReadyTimeout(r.RecycleReplacementTimeout),
		workload.WithResizeDeferredTimeout(r.ResizeDeferredTimeout))
	r.recorder = mgr.GetEventRecorder("k8s-sustain")
	r.ledger = ledger.New(clock.RealClock{})
	r.applyTuningDefaults()
	if err := mgr.Add(&orphanReaper{client: r.Client, interval: r.OrphanReapInterval}); err != nil {
		return err
	}
	b := ctrl.NewControllerManagedBy(mgr).
		For(&sustainv1alpha1.Policy{}, builder.WithPredicates(policyEvents)).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.PolicyConcurrencyLimit})
	if r.Triggers != nil {
		b = b.WatchesRawSource(source.Channel(r.Triggers, handler.EnqueueRequestsFromMapFunc(triggered)))
	}
	return b.Complete(r)
}

// policyEvents passes the Policy events that call for a pass: creation,
// deletion and a new generation. The controller's own status and finalizer
// writes keep the generation and start none, so its status write cannot
// re-run a pass at once over the members it just backed off. Setting the
// deletion timestamp of an object holding finalizers bumps its generation,
// so cleanup still runs at once.
var policyEvents predicate.Predicate = predicate.GenerationChangedPredicate{}

// applyTuningDefaults fills in zero tuning knobs. The literals duplicate the
// CLI defaults rather than importing the config layer;
// TestSetupDefaultsAgreeWithConfigDefaults pins them together.
func (r *PolicyReconciler) applyTuningDefaults() {
	if r.WorkloadConcurrencyLimit <= 0 {
		r.WorkloadConcurrencyLimit = 5
	}
	if r.PolicyConcurrencyLimit <= 0 {
		r.PolicyConcurrencyLimit = 10
	}
}

// Reconcile is the main reconciliation loop for Policy objects.
func (r *PolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("policy", req.Name)

	if r.Inputs == nil {
		return ctrl.Result{}, fmt.Errorf("recommendation inputs fetcher not configured")
	}
	if r.Capacity == nil {
		return ctrl.Result{}, fmt.Errorf("node capacity reader not configured")
	}
	if r.Bounds == nil {
		return ctrl.Result{}, fmt.Errorf("LimitRange reader not configured")
	}
	if r.Clock == nil {
		return ctrl.Result{}, fmt.Errorf("clock not configured")
	}

	policy := &sustainv1alpha1.Policy{}
	if err := r.Get(ctx, req.NamespacedName, policy); err != nil {
		if apierrors.IsNotFound(err) {
			// A Policy whose finalizer was removed by hand never reaches the
			// deletion branch, and a kill counted after it was forgotten
			// brings it back into the publisher.
			r.forget(req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	logger.V(1).Info("policy fetched", "generation", policy.Generation, "resourceVersion", policy.ResourceVersion)

	// Cache cleanup runs before the finalizer is dropped so a transient failure
	// leaves the policy in place.
	const finalizerName = "k8s.sustain.io/cleanup"
	if !policy.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(policy, finalizerName) {
			if err := deleteRecommendations(logger, "release", func() (int, error) {
				return wlrcache.Release(ctx, r.Client, policy.Name)
			}); err != nil {
				return ctrl.Result{}, err
			}
			// Ordered after cleanup so a retried deletion re-emits nothing.
			r.forget(policy.Name)
			r.recorder.Eventf(policy, nil, corev1.EventTypeNormal, "Cleanup", "Cleanup", "Policy deleted, removing finalizer.")
			controllerutil.RemoveFinalizer(policy, finalizerName)
			if err := r.Update(ctx, policy); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	if !controllerutil.ContainsFinalizer(policy, finalizerName) {
		controllerutil.AddFinalizer(policy, finalizerName)
		if err := r.Update(ctx, policy); err != nil {
			return ctrl.Result{}, err
		}
	}

	start := time.Now()
	logger.Info("starting reconcile cycle")
	windows, windowsErr := maintenance.Of(policy.Spec.RightSizing.Update.Maintenance)

	snap, listErr := inventory.TakeForPolicy(ctx, r.Client, policy, inventory.Basis{Policies: r.Policies, Clock: r.Clock})
	if listErr != nil {
		logger.Error(listErr, "failed to list workloads")
		_ = r.failCondition(ctx, policy, "ListFailed", listErr)
		r.recorder.Eventf(policy, nil, corev1.EventTypeWarning, "ListFailed", "ListFailed", "%s", listErr.Error())
		r.series.reconciled(policy.Name, "error", time.Since(start))
		requeue := r.ledger.RequeueAfterListFailure(policy.Name, r.ReconcileInterval)
		now := r.Clock.Now()
		// An open window may be closed by the next regular pass.
		if windows.Restricted() && windows.At(now) != maintenance.Nothing {
			requeue = min(requeue, ledger.BaseRetryDelay)
		}
		return ctrl.Result{RequeueAfter: r.byNextOpening(windows, now, requeue)}, nil
	}

	report := r.runPass(ctx, policy, snap)
	verdict := r.ledger.Settle(policy.Name, report.results())
	r.warn(ctx, report, verdict.Events)
	failed, blocked := report.failed(verdict), verdict.Blocked()
	r.series.publish(policy.Name, report.publication(verdict))

	_ = deleteRecommendations(logger, "sweep", func() (int, error) {
		return wlrcache.Sweep(ctx, r.Client, policy.Name, standingIn(snap), snap.TakenAt, r.lifetimes())
	})

	processed := report.processed()
	logger.Info("reconcile cycle complete",
		"identities", len(report),
		"processed", processed,
		"failed", failed,
		"blocked", blocked,
		"concurrency", r.WorkloadConcurrencyLimit)

	cond := passCondition(processed, failed, blocked, windowsErr)
	cond.ObservedGeneration = policy.Generation
	_ = r.setCondition(ctx, policy, cond)
	eventType, result := corev1.EventTypeNormal, "success"
	if cond.Status != metav1.ConditionTrue {
		eventType, result = corev1.EventTypeWarning, "error"
	}
	r.recorder.Eventf(policy, nil, eventType, cond.Reason, cond.Reason, "%s", cond.Message)
	r.series.reconciled(policy.Name, result, time.Since(start))

	requeue := r.ledger.RequeueAfter(policy.Name, r.ReconcileInterval)
	return ctrl.Result{RequeueAfter: r.byNextOpening(windows, snap.TakenAt, requeue)}, nil
}

// byNextOpening is requeue, or how long until the first time after since, the
// start of the pass, that the maintenance windows allow more than just before,
// if that is sooner. It does not ask whether the pass held a change: a failed
// one cannot tell. An opening during the pass counts as one about to come: the
// pass may have held changes before it.
func (r *PolicyReconciler) byNextOpening(windows maintenance.Schedule, since time.Time, requeue time.Duration) time.Duration {
	at, ok := windows.NextWider(since)
	if !ok {
		return requeue
	}
	// Zero would mean no requeue at all.
	return min(requeue, max(at.Sub(r.Clock.Now()), time.Second))
}

func (r *PolicyReconciler) forget(policy string) {
	r.series.forget(policy)
	r.ledger.Forget(policy)
}

// warn logs every member of report that failed and emits on it the Warning
// the ledger's verdict calls for.
func (r *PolicyReconciler) warn(ctx context.Context, report passReport, events map[ledger.MemberKey]ledger.Event) {
	logger := log.FromContext(ctx)
	for _, rep := range report {
		for _, res := range rep.members {
			if res.Kind != ledger.Failed {
				continue
			}
			t := res.member
			ev, warned := events[t.key()]
			kv := []any{"kind", t.Kind, "name", t.Name, "namespace", t.Namespace, "step", res.Step}
			if warned && ev.Attempt > 0 {
				kv = append(kv, "attempt", ev.Attempt, "retryAt", ev.RetryAt.Format(time.RFC3339))
			}
			logger.Error(res.Err, "applying the recommendation failed", kv...)
			if warned {
				r.recorder.Eventf(t.Object, nil, corev1.EventTypeWarning, ev.Reason, ev.Action, "%s", ev.Message)
			}
		}
	}
}

// passCondition is the Ready condition a pass leaves: True only when no
// identity failed this pass and none is Blocked, which also covers the
// members the pass skipped in backoff. Its counts are of identities, as every
// count of workloads is. Maintenance windows that cannot be read come first:
// they keep every running pod of the Policy as it is.
func passCondition(processed, failed, blocked int, windowsErr error) metav1.Condition {
	if windowsErr != nil {
		return metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionFalse,
			Reason:  "InvalidTimeZone",
			Message: fmt.Sprintf("No running pod is changed: %v.", windowsErr),
		}
	}
	if failed == 0 && blocked == 0 {
		return metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionTrue,
			Reason:  "ReconciliationSucceeded",
			Message: fmt.Sprintf("All %d workloads have been processed.", processed),
		}
	}
	var parts []string
	if failed > 0 {
		parts = append(parts, fmt.Sprintf("%d of %d workloads failed", failed, processed))
	}
	if blocked > 0 {
		parts = append(parts, fmt.Sprintf("Blocked workload identities: %d", blocked))
	}
	return metav1.Condition{
		Type:    "Ready",
		Status:  metav1.ConditionFalse,
		Reason:  "PartialFailure",
		Message: strings.Join(parts, "; "),
	}
}
