package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/ledger"
	"github.com/noony/k8s-sustain/internal/recommender/recommendertest"
	"github.com/noony/k8s-sustain/internal/wlrcache"
	"github.com/noony/k8s-sustain/internal/workload"
)

func updateMode(m sustainv1alpha1.UpdateMode) *sustainv1alpha1.UpdateMode { return &m }

// The pod template is never patched, so it always differs from the
// recommendation: the event must follow what happened to pods, or it fires on
// every reconcile.
func TestReconcile_ResourcesUpdatedEventOnlyWhenPodsChanged(t *testing.T) {
	const ns = "updated-event"
	r := reconcilerWithInputs(t, usageFor(ns, "Deployment", "web"), true,
		ongoingDeployments("p"), establishedDeployment(ns, "web", "p"), runningPod(ns, "web-pod", "web"))
	rec := r.recorder.(*events.FakeRecorder)

	reconcileOnce(t, r, "p")
	evs := drainEvents(rec)
	want := "Normal ResourcesUpdated Resize Resized pods in place to the recommended resources for containers: app"
	if eventsWith(evs, "ResourcesUpdated") != 1 || !slices.Contains(evs, want) {
		t.Fatalf("want one ResourcesUpdated event %q after the pod was resized, got %v", want, evs)
	}

	reconcileOnce(t, r, "p")
	if evs := drainEvents(rec); eventsWith(evs, "ResourcesUpdated") != 0 {
		t.Fatalf("no pod changed on the second reconcile, got %v", evs)
	}
}

// The event recorder counts an event again, under its first note, when only
// the note differs from one it holds for the object: a pass that resizes one
// pod and evicts another emits one event per action, or the eviction would
// only raise the count of an event saying pods were resized. The eviction is
// reported even when the pass fails after it, on a replacement that never
// arrives.
func TestReconcile_ResizingAndEvictingAreTwoEvents(t *testing.T) {
	const (
		resized = "Normal ResourcesUpdated Resize Resized pods in place to the recommended resources for containers: app"
		evicted = "Normal ResourcesUpdated Evict Evicted pods to replace them with the recommended resources for containers: app"
	)
	for _, tc := range []struct {
		name         string
		replaced     bool
		wantWarnings int
	}{
		{name: "the replacement arrives", replaced: true},
		{name: "the replacement never arrives", wantWarnings: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const ns = "two-actions"
			web := establishedDeployment(ns, "web", "p")
			web.Spec.Replicas = ptr.To[int32](2)
			ready := []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			running := runningPod(ns, "web-a", "web")
			running.Status.Conditions = ready
			pending := runningPod(ns, "web-b", "web")
			pending.Status.Phase = corev1.PodPending
			scheme := testFullScheme(t)
			c := fakeClientBuilder(scheme, ongoingDeployments("p"), web, running, pending).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceCreate: func(ctx context.Context, c client.Client, sub string, obj, _ client.Object, _ ...client.SubResourceCreateOption) error {
						if sub != "eviction" {
							return nil
						}
						if err := c.Delete(ctx, obj); err != nil || !tc.replaced {
							return err
						}
						replacement := runningPod(ns, obj.GetName()+"-new", "web")
						replacement.Status.Conditions = ready
						return c.Create(ctx, replacement)
					},
				}).
				Build()
			r := reconcilerOn(c, scheme, usageFor(ns, "Deployment", "web"), true)
			r.patcher = workload.New(c, true, workload.WithReadyPollInterval(time.Millisecond), workload.WithReadyTimeout(20*time.Millisecond))

			reconcileOnce(t, r, "p")

			evs := drainEvents(r.recorder.(*events.FakeRecorder))
			if eventsWith(evs, "ResourcesUpdated") != 2 || !slices.Contains(evs, resized) || !slices.Contains(evs, evicted) {
				t.Errorf("events = %v, want one ResourcesUpdated per action:\n%s\n%s", evs, resized, evicted)
			}
			const warning = "Warning ReconciliationRetryScheduled Recycle Pod recycle failed: "
			warnings := 0
			for _, e := range evs {
				if strings.HasPrefix(e, warning) {
					warnings++
				}
			}
			if warnings != tc.wantWarnings || eventsWith(evs, "ReconciliationRetryScheduled") != tc.wantWarnings {
				t.Errorf("events = %v, want %d starting with %q", evs, tc.wantWarnings, warning)
			}
		})
	}
}

// Recommend-only, from the flag or the Policy's own field, stores the
// Recommendation but touches no pod, and drops the identity's pod counts:
// nothing drives its pods toward it.
func TestReconcile_RecommendOnlyStoresButTouchesNoPod(t *testing.T) {
	for _, tc := range []struct {
		name        string
		flag, field bool
	}{
		{"flag", true, false},
		{"policy", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const ns = "recommend-only"
			policy := ongoingDeployments("p")
			policy.Spec.RightSizing.RecommendOnly = tc.field
			r := reconcilerWithInputs(t, usageFor(ns, "Deployment", "web"), true,
				policy, establishedDeployment(ns, "web", "p"), runningPod(ns, "web-pod", "web"))
			r.RecommendOnly = tc.flag
			r.series.publish("p", publication{identities: []identitySeries{{
				key:    identityOf(ns, "Deployment", "web"),
				health: ledger.Health{Pods: workload.PodCounts{Total: 3, Stale: 3}, Measured: true},
			}}})

			reconcileOnce(t, r, "p")

			if cpu := podCPU(t, r, ns, "web-pod"); cpu != "10m" {
				t.Errorf("pod CPU = %s, want it untouched at 10m", cpu)
			}
			if cpu := getWLRFor(t, r, ns, "Deployment", "web").Status.Containers["app"].CPURequest; cpu == nil || cpu.String() != "100m" {
				t.Errorf("stored CPU = %v, want the 100m Recommendation", cpu)
			}
			if got := len(seriesForWorkload(t, "k8s_sustain_workload_stale_pods", ns, "Deployment", "web")); got != 0 {
				t.Error("recommend-only must delete the stale-pods series")
			}
		})
	}
}

// A standalone Job is re-created on every run, so its object is always seconds
// old however long the identity has been producing samples; its
// WorkloadRecommendation is what records when k8s-sustain first saw it. The two
// cases are identical seconds-old Jobs differing only in WLR age, so dating the
// identity by anything but the older of the two collapses them onto one outcome.
func TestReconcile_AgeGateDatesTheIdentityByItsWorkloadRecommendation(t *testing.T) {
	cases := []struct {
		name        string
		wlrCreated  time.Time
		wantOutcome sustainv1alpha1.RecommendationOutcome
	}{
		{"identity known for 3h clears the gate", time.Now().Add(-3 * time.Hour), sustainv1alpha1.OutcomeComputed},
		{"identity first seen 30s ago stays gated", time.Now().Add(-30 * time.Second), sustainv1alpha1.OutcomeTooYoung},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			policy := policyManaging("p", sustainv1alpha1.UpdateTypes{Job: updateMode(sustainv1alpha1.UpdateModeOngoing)})
			job := annotatedJob("default", "nightly-etl", "p")
			// This run's object: seconds old, every run.
			job.CreationTimestamp = metav1.NewTime(time.Now().Add(-5 * time.Second))
			wlr := &sustainv1alpha1.WorkloadRecommendation{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default", Name: wlrcache.Name("Job", "nightly-etl"),
					Labels:            map[string]string{sustainv1alpha1.WLRPolicyLabel: "p"},
					CreationTimestamp: metav1.NewTime(tc.wlrCreated),
				},
				Spec: sustainv1alpha1.WorkloadRecommendationSpec{
					WorkloadRef: sustainv1alpha1.WorkloadReference{Kind: "Job", Namespace: "default", Name: "nightly-etl"},
					Policy:      "p",
				},
			}
			r := reconcilerWithInputs(t, usageFor("default", "Job", "nightly-etl"), true, policy, job, wlr)

			reconcileOnce(t, r, "p")

			got := getWLRFor(t, r, "default", "Job", "nightly-etl")
			if got.Status.Outcome != tc.wantOutcome {
				t.Errorf("outcome = %q, want %q", got.Status.Outcome, tc.wantOutcome)
			}
		})
	}
}

// A pass with nothing to apply is a success: once a failed member's retry is
// due, an empty Prometheus answer clears its failure and no pod is touched.
func TestReconcile_NothingToApplyClearsAPastFailure(t *testing.T) {
	const ns = "cleared"
	web := identityOf(ns, "Deployment", "web")
	r := reconcilerWithInputs(t, recommendertest.NewStaticInputs().Fail(web, errors.New("prometheus down")), true,
		ongoingDeployments("p"), establishedDeployment(ns, "web", "p"), runningPod(ns, "web-pod", "web"))
	clk := clocktesting.NewFakePassiveClock(time.Now())
	r.ledger = ledger.New(clk)
	reconcileOnce(t, r, "p")
	if ready := readyCondition(t, r, "p"); ready.Status != metav1.ConditionFalse {
		t.Fatalf("Ready = %s after the failed fetch, want False", ready.Status)
	}

	r.Inputs = recommendertest.NewStaticInputs()
	clk.SetTime(clk.Now().Add(ledger.BaseRetryDelay))
	reconcileOnce(t, r, "p")

	if ready := readyCondition(t, r, "p"); ready.Message != "All 1 workloads have been processed." {
		t.Errorf("Ready = %s %q, want the failure cleared by the empty answer", ready.Status, ready.Message)
	}
	if got := seriesForWorkload(t, "k8s_sustain_workload_retry_state", ns, "Deployment", "web"); len(got) != 0 {
		t.Errorf("retry_state = %v, want none once the failure is cleared", got)
	}
	if cpu := podCPU(t, r, ns, "web-pod"); cpu != "10m" {
		t.Errorf("pod CPU = %s, want it untouched: there was nothing to apply", cpu)
	}
}

// A failed OnCreate count must not enter retry backoff: backoff leaves the
// identity unfetched and would freeze the WorkloadRecommendation the webhook
// reads.
func TestReconcile_OnCreateCountFailureIsNotAFailure(t *testing.T) {
	const ns = "oncreate-count"
	scheme := testFullScheme(t)
	policy := policyManaging("p", sustainv1alpha1.UpdateTypes{Deployment: updateMode(sustainv1alpha1.UpdateModeOnCreate)})
	c := fakeClientBuilder(scheme, policy, establishedDeployment(ns, "web", "p"), runningPodAt(ns, "web-pod", "web", "999m")).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				// The count lists the member's pods by its selector; the
				// snapshot, which must succeed for a pass to run, lists every
				// pod.
				selected := (&client.ListOptions{}).ApplyOptions(opts).LabelSelector != nil
				if _, ok := list.(*corev1.PodList); ok && selected {
					return apierrors.NewServiceUnavailable("apiserver unavailable")
				}
				return c.List(ctx, list, opts...)
			},
		}).
		Build()
	r := reconcilerOn(c, scheme, usageFor(ns, "Deployment", "web"), true)
	rec := r.recorder.(*events.FakeRecorder)

	reconcileOnce(t, r, "p")
	reconcileOnce(t, r, "p")

	if ready := readyCondition(t, r, "p"); ready.Message != "All 1 workloads have been processed." {
		t.Errorf("Ready = %s %q, want True: a failed OnCreate count neither fails nor blocks", ready.Status, ready.Message)
	}
	for _, e := range drainEvents(rec) {
		if strings.HasPrefix(e, corev1.EventTypeWarning) {
			t.Errorf("unexpected Warning event: %q", e)
		}
	}
}

// A failed apply Blocks the identity on the step Apply failed on.
func TestReconcile_FailedApplyBlocksOnItsStep(t *testing.T) {
	const ns = "failed-step"
	resources := corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("999m")}}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "batch-1", UID: "batch-1-uid"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{sustainv1alpha1.PolicyAnnotation: "p"}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: resources}}},
		}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns, Name: "batch-1-abc", UID: types.UID("batch-1-abc-uid"),
			Labels:          map[string]string{batchv1.JobNameLabel: "batch-1"},
			OwnerReferences: controllerRef("Job", "batch-1"),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: resources}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	scheme := testFullScheme(t)
	c := fakeClientBuilder(scheme, policyManaging("p", sustainv1alpha1.UpdateTypes{Job: updateMode(sustainv1alpha1.UpdateModeOngoing)}), job, pod).
		WithInterceptorFuncs(interceptor.Funcs{
			// Only the pod's resize fails: a failed WorkloadRecommendation write
			// would withhold the apply altogether.
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if _, isPod := obj.(*corev1.Pod); isPod {
					return apierrors.NewServiceUnavailable("apiserver unavailable")
				}
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	r := reconcilerOn(c, scheme, usageFor(ns, "Job", "batch-1"), true)

	reconcileOnce(t, r, "p")

	if ready := readyCondition(t, r, "p"); ready.Message != "1 of 1 workloads failed; Blocked workload identities: 1" {
		t.Errorf("Ready = %s %q, want the identity failed and Blocked", ready.Status, ready.Message)
	}
	state := seriesForWorkload(t, "k8s_sustain_workload_retry_state", ns, "Job", "batch-1")
	if len(state) != 1 || labelOf(state[0], "reason") != string(workload.StepResize) {
		t.Errorf("retry_state = %v, want Blocked on %s", state, workload.StepResize)
	}
}

// A pass comes back when the Policy's windows allow more than just before, if
// that is before the interval, whether or not it held a change.
func TestReconcile_RequeuesWhenAWindowOpens(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	windowAt := func(in time.Duration, allow sustainv1alpha1.MaintenanceAllow) sustainv1alpha1.MaintenanceWindow {
		return sustainv1alpha1.MaintenanceWindow{Start: now.Add(in).Format("15:04"), Duration: "1h", Allow: allow}
	}
	for _, tc := range []struct {
		name         string
		windows      []sustainv1alpha1.MaintenanceWindow
		want         time.Duration
		wantWithheld bool
	}{
		{"a window opens before the interval", []sustainv1alpha1.MaintenanceWindow{windowAt(10*time.Minute, "")}, 10 * time.Minute, true},
		{"a window opens after the interval", []sustainv1alpha1.MaintenanceWindow{windowAt(3*time.Hour, "")}, time.Hour, true},
		{"nothing was held", []sustainv1alpha1.MaintenanceWindow{windowAt(0, "IncreaseInPlace"), windowAt(10*time.Minute, "")}, 10 * time.Minute, false},
		{"one closes before the next opens", []sustainv1alpha1.MaintenanceWindow{{Start: now.Add(-50 * time.Minute).Format("15:04"), Duration: "55m"}, windowAt(10*time.Minute, "")}, 10 * time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := "window-" + strings.ReplaceAll(tc.name, " ", "-")
			policy := ongoingDeployments("p")
			policy.Spec.RightSizing.Update.Maintenance = &sustainv1alpha1.Maintenance{Windows: tc.windows}
			r := reconcilerWithInputs(t, usageFor(ns, "Deployment", "web"), true, policy, establishedDeployment(ns, "web", "p"), runningPod(ns, "web-pod", "web"))
			clk := clocktesting.NewFakeClock(now)
			r.Clock, r.patcher = clk, workload.New(r.Client, true, workload.WithClock(clk))

			res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "p"}})
			if err != nil {
				t.Fatal(err)
			}

			if res.RequeueAfter != tc.want {
				t.Errorf("requeue after %v, want %v", res.RequeueAfter, tc.want)
			}
			series := seriesForWorkload(t, "k8s_sustain_workload_withheld_pods", ns, "Deployment", "web")
			if held := len(series) == 1 && labelOf(series[0], "reason") == "maintenance"; held != tc.wantWithheld {
				t.Errorf("withheld series = %v, want one for maintenance: %v", series, tc.wantWithheld)
			}
			if ready := readyCondition(t, r, "p"); ready.Status != metav1.ConditionTrue {
				t.Errorf("Ready = %s %q, want True: a change that waits is no failure", ready.Status, ready.Message)
			}
		})
	}
}

// A pass that could not list its workloads applied nothing: it is run again
// while the window is open, or when one opens.
func TestReconcile_ListFailureDoesNotMissAWindow(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	for _, tc := range []struct {
		name string
		in   time.Duration
		want time.Duration
	}{
		{"open", 0, ledger.BaseRetryDelay},
		{"about to open", 10 * time.Minute, 10 * time.Minute},
		{"opening after the interval", 3 * time.Hour, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := ongoingDeployments("p")
			policy.Spec.RightSizing.Update.Maintenance = &sustainv1alpha1.Maintenance{
				Windows: []sustainv1alpha1.MaintenanceWindow{{Start: now.Add(tc.in).Format("15:04"), Duration: "30m"}},
			}
			scheme := testFullScheme(t)
			c := fakeClientBuilder(scheme, policy).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*appsv1.DeploymentList); ok {
						return apierrors.NewServiceUnavailable("apiserver unavailable")
					}
					return cl.List(ctx, list, opts...)
				},
			}).Build()
			r := reconcilerOn(c, scheme, recommendertest.NewStaticInputs(), true)
			r.Clock = clocktesting.NewFakeClock(now)

			res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "p"}})
			if err != nil {
				t.Fatal(err)
			}

			if got := readyCondition(t, r, "p").Reason; got != "ListFailed" {
				t.Fatalf("Ready reason = %q, want ListFailed", got)
			}
			if res.RequeueAfter != tc.want {
				t.Errorf("requeue after %v, want %v", res.RequeueAfter, tc.want)
			}
		})
	}
}

// Windows in a time zone nobody knows open never: no pod is changed, the
// Policy says so, and its Recommendations are still computed and stored.
func TestReconcile_UnknownMaintenanceTimeZone(t *testing.T) {
	const ns = "unknown-zone"
	policy := ongoingDeployments("p")
	policy.Spec.RightSizing.Update.Maintenance = &sustainv1alpha1.Maintenance{
		TimeZone: "Europe/Atlantis", Windows: []sustainv1alpha1.MaintenanceWindow{{Start: "00:00", Duration: "24h"}},
	}
	r := reconcilerWithInputs(t, usageFor(ns, "Deployment", "web"), true, policy, establishedDeployment(ns, "web", "p"), runningPod(ns, "web-pod", "web"))

	reconcileOnce(t, r, "p")

	if ready := readyCondition(t, r, "p"); ready.Status != metav1.ConditionFalse || ready.Reason != "InvalidTimeZone" || !strings.Contains(ready.Message, "Europe/Atlantis") {
		t.Errorf("Ready = %s %s %q, want False for InvalidTimeZone naming it", ready.Status, ready.Reason, ready.Message)
	}
	if got := podCPU(t, r, ns, "web-pod"); got != "10m" {
		t.Errorf("pod CPU = %s, want 10m untouched", got)
	}
	var wlrs sustainv1alpha1.WorkloadRecommendationList
	if err := r.List(context.Background(), &wlrs); err != nil {
		t.Fatal(err)
	}
	if len(wlrs.Items) != 1 || wlrs.Items[0].Status.Outcome != sustainv1alpha1.OutcomeComputed {
		t.Errorf("WorkloadRecommendations = %+v, want one, Computed", wlrs.Items)
	}
}

// What the namespace's quota has no room for is drift with a reason, not a
// failure, and its series goes once the quota is raised.
func TestReconcile_NoRoomInTheQuota(t *testing.T) {
	const ns = "no-room"
	limits := corev1.ResourceList{corev1.ResourceRequestsMemory: resource.MustParse("32Mi")}
	compute := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "compute"},
		Status:     corev1.ResourceQuotaStatus{Hard: limits, Used: corev1.ResourceList{corev1.ResourceRequestsMemory: resource.MustParse("32Mi")}},
	}
	r := reconcilerWithInputs(t, usageFor(ns, "Deployment", "web"), true,
		ongoingDeployments("p"), establishedDeployment(ns, "web", "p"), runningPod(ns, "web-pod", "web"), compute)
	withheld := func() map[string]float64 {
		out := map[string]float64{}
		for _, m := range seriesForWorkload(t, "k8s_sustain_workload_withheld_pods", ns, "Deployment", "web") {
			out[labelOf(m, "reason")] = m.GetGauge().GetValue()
		}
		return out
	}

	reconcileOnce(t, r, "p")

	if got := withheld(); len(got) != 1 || got["quota"] != 1 {
		t.Errorf("withheld pods = %v, want 1 for the quota", got)
	}
	if got := gaugeOf(t, "k8s_sustain_workload_stale_pods", ns, "Deployment", "web"); got != 1 {
		t.Errorf("stale pods = %v, want 1", got)
	}
	if step := blockedOn(t, ns, "Deployment", "web"); step != "" {
		t.Errorf("identity Blocked on %q, want it not Blocked", step)
	}
	if ready := readyCondition(t, r, "p"); ready.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %s %q, want True", ready.Status, ready.Message)
	}

	update(t, r, compute, func() { compute.Status.Hard[corev1.ResourceRequestsMemory] = resource.MustParse("1Gi") })
	reconcileOnce(t, r, "p")

	if got := withheld(); len(got) != 0 {
		t.Errorf("withheld pods = %v, want no series once the quota has room", got)
	}
}

// The eviction of a workload's last Ready pod is withheld, which is drift and
// not a failure: the identity is not Blocked, the Policy stays Ready, and
// nothing is emitted that would repeat every pass (docs/adr/0013). A Policy
// that lets the last Ready pod go asks for its eviction.
func TestReconcile_LastReadyPod(t *testing.T) {
	for _, tc := range []struct {
		name          string
		lastReadyPod  sustainv1alpha1.LastReadyPodPolicy
		wantEvictions int
	}{
		{name: "kept when the Policy says nothing"},
		{name: "kept", lastReadyPod: sustainv1alpha1.LastReadyPodKeep},
		{name: "evicted", lastReadyPod: sustainv1alpha1.LastReadyPodEvict, wantEvictions: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const ns = "last-ready"
			policy := ongoingDeployments("p")
			policy.Spec.RightSizing.Update.Eviction.LastReadyPod = tc.lastReadyPod
			pod := runningPod(ns, "web-pod", "web")
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			evictions := 0
			scheme := testFullScheme(t)
			c := fakeClientBuilder(scheme, policy, establishedDeployment(ns, "web", "p"), pod).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _, _ client.Object, _ ...client.SubResourceCreateOption) error {
						if sub == "eviction" {
							evictions++
						}
						return apierrors.NewTooManyRequests("a PodDisruptionBudget blocks the eviction", 0)
					},
				}).
				Build()
			r := reconcilerOn(c, scheme, usageFor(ns, "Deployment", "web"), false)

			reconcileOnce(t, r, "p")

			if evictions != tc.wantEvictions {
				t.Errorf("evictions asked = %d, want %d", evictions, tc.wantEvictions)
			}
			if got := gaugeOf(t, "k8s_sustain_workload_stale_pods", ns, "Deployment", "web"); got != 1 {
				t.Errorf("stale pods = %v, want 1: the pod still runs its old resources", got)
			}
			if step := blockedOn(t, ns, "Deployment", "web"); step != "" {
				t.Errorf("identity Blocked on %q, want it not Blocked", step)
			}
			if ready := readyCondition(t, r, "p"); ready.Status != metav1.ConditionTrue {
				t.Errorf("Ready = %s %q, want True", ready.Status, ready.Message)
			}
			evs := drainEvents(r.recorder.(*events.FakeRecorder))
			if len(evs) != 1 || eventsWith(evs, "ReconciliationSucceeded") != 1 {
				t.Errorf("events = %v, want the pass's ReconciliationSucceeded alone", evs)
			}
		})
	}
}
