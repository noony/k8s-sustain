package workload

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var (
	stagedNow  = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	stagedRecs = map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m"), CPULimit: qtyp("400m")}}
)

const deferredTimeout = 5 * time.Minute

func cpuResources(request, limit string) *corev1.ResourceRequirements {
	return &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(request)},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(limit)},
	}
}

// stagedFixture is a member of kind, the one pod "p" it owns, and the objects
// its cluster holds. The pod's spec carries stagedRecs.
func stagedFixture(t *testing.T, kind string) (Member, *corev1.Pod, []client.Object) {
	t.Helper()
	var (
		m    Member
		pod  *corev1.Pod
		objs []client.Object
	)
	switch kind {
	case "Deployment":
		deploy, rs, newPod := webDeployment(1)
		m, pod, objs = deploy, newPod("p", "200m"), []client.Object{deploy.Object, rs}
	case "Job":
		m, pod = jobMember(), jobCPUPod("p", "200m")
		objs = []client.Object{m.Object}
	case "Pod":
		pod = cpuPod("p", "200m")
		pod.OwnerReferences = nil
		m = Member{Kind: "Pod", Pods: []*corev1.Pod{pod}, Containers: appContainers}
	default:
		t.Fatalf("no staged fixture for kind %q", kind)
	}
	pod.Spec.Containers[0].Resources = *cpuResources("200m", "400m")
	return m, pod, append(objs, pod)
}

// pendingSince is pod with the kubelet's pending verdict on its staged resize
// (the PodResizePending condition, k8s ≥ 1.33), given at since.
func pendingSince(pod *corev1.Pod, reason string, since time.Time) *corev1.Pod {
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
		Type: corev1.PodResizePending, Status: corev1.ConditionTrue, Reason: reason, LastTransitionTime: metav1.NewTime(since),
	})
	return pod
}

// errored is pod with the kubelet's report (the PodResizeInProgress condition
// with reason Error, k8s ≥ 1.34) that actuating an accepted resize failed.
func errored(pod *corev1.Pod) *corev1.Pod {
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
		Type: corev1.PodResizeInProgress, Status: corev1.ConditionTrue, Reason: corev1.PodReasonError,
	})
	return pod
}

// What a pass does with a pod whose spec already carries the Recommendation
// while the kubelet has not enacted it, and whether the pod counts stale. The
// pod runs what the kubelet reports, not what its spec says: a request the
// kubelet will not or does not yet enact leaves it stale (docs/adr/0011), and
// only a kind that evicts ever loses the pod for it.
func TestApply_StagedResizeTheKubeletHasNotEnacted(t *testing.T) {
	increase, decrease, limitsAlone := cpuResources("100m", "400m"), cpuResources("300m", "400m"), cpuResources("200m", "200m")
	for _, tc := range []struct {
		name string
		// kind defaults to Deployment.
		kind string
		// verdict is the kubelet's, empty for a resize in progress.
		verdict string
		// deferredFor is how long ago a pending verdict was given.
		deferredFor time.Duration
		undated     bool
		// running is what the kubelet reports the container runs with, nil
		// when it reports nothing.
		running     *corev1.ResourceRequirements
		safeToEvict string
		wantEvicted bool
		wantStale   int
	}{
		{name: "an increase deferred for less than the timeout", verdict: corev1.PodReasonDeferred, deferredFor: 4 * time.Minute, running: increase, wantStale: 1},
		{name: "an increase deferred for exactly the timeout", verdict: corev1.PodReasonDeferred, deferredFor: deferredTimeout, running: increase, wantStale: 1},
		{name: "an increase deferred for longer than the timeout", verdict: corev1.PodReasonDeferred, deferredFor: 6 * time.Minute, running: increase, wantEvicted: true},
		{name: "an increase deferred for longer, on a Job", kind: "Job", verdict: corev1.PodReasonDeferred, deferredFor: 6 * time.Minute, running: increase, wantStale: 1},
		{name: "an increase deferred for longer, on a bare Pod", kind: "Pod", verdict: corev1.PodReasonDeferred, deferredFor: 6 * time.Minute, running: increase, wantStale: 1},
		{
			name: "an increase deferred for longer, the pod not safe to evict", verdict: corev1.PodReasonDeferred, deferredFor: 6 * time.Minute,
			running: increase, safeToEvict: "false", wantStale: 1,
		},
		{name: "a decrease deferred for hours", verdict: corev1.PodReasonDeferred, deferredFor: 3 * time.Hour, running: decrease, wantStale: 1},
		{name: "limits alone deferred for hours", verdict: corev1.PodReasonDeferred, deferredFor: 3 * time.Hour, running: limitsAlone},
		// Nothing proves the resize raises a request, so the deadline does
		// not run; nothing proves it leaves the requests alone either.
		{name: "a resize deferred for hours, nothing reported", verdict: corev1.PodReasonDeferred, deferredFor: 3 * time.Hour, wantStale: 1},
		{name: "an increase deferred, the verdict undated", verdict: corev1.PodReasonDeferred, undated: true, running: increase, wantStale: 1},
		{name: "an infeasible increase", verdict: corev1.PodReasonInfeasible, running: increase, wantEvicted: true},
		{name: "an infeasible resize, nothing reported", verdict: corev1.PodReasonInfeasible, wantEvicted: true},
		{name: "an infeasible increase, the pod not safe to evict", verdict: corev1.PodReasonInfeasible, running: increase, safeToEvict: "false", wantStale: 1},
		{name: "an infeasible increase on a Job", kind: "Job", verdict: corev1.PodReasonInfeasible, running: increase, wantStale: 1},
		{name: "infeasible limits alone", verdict: corev1.PodReasonInfeasible, running: limitsAlone},
		{name: "an errored increase", verdict: corev1.PodReasonError, running: increase, wantEvicted: true},
		{name: "an errored resize, nothing reported", verdict: corev1.PodReasonError, wantEvicted: true},
		{name: "an errored increase on a Job", kind: "Job", verdict: corev1.PodReasonError, running: increase, wantStale: 1},
		{name: "errored limits alone", verdict: corev1.PodReasonError, running: limitsAlone},
		{name: "an increase in progress, no verdict", running: increase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind := tc.kind
			if kind == "" {
				kind = "Deployment"
			}
			m, pod, objs := stagedFixture(t, kind)
			switch {
			case tc.verdict == corev1.PodReasonError:
				errored(pod)
			case tc.undated:
				pendingSince(pod, tc.verdict, time.Time{})
			case tc.verdict != "":
				pendingSince(pod, tc.verdict, stagedNow.Add(-tc.deferredFor))
			default:
				pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{Type: corev1.PodResizeInProgress, Status: corev1.ConditionTrue})
			}
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Resources: tc.running}}
			if tc.safeToEvict != "" {
				withSafeToEvictAnnotation(pod, tc.safeToEvict)
			}
			var acts podActions
			p := New(acts.client(t, objs...), true, WithClock(clocktesting.NewFakeClock(stagedNow)), WithResizeDeferredTimeout(deferredTimeout))

			out := p.Apply(context.Background(), m, Recommendation{AllNodes: stagedRecs}, ApplySettings{EvictLastReady: true})

			if out.Kind != ResultDone {
				t.Fatalf("result = kind %v err %v, want done", out.Kind, out.Err)
			}
			var wantEvicted []string
			if tc.wantEvicted {
				wantEvicted = []string{"p"}
			}
			if !slices.Equal(acts.evicted, wantEvicted) || !slices.Equal(out.Evicted, wantEvicted) {
				t.Errorf("evicted %v (result %v), want %v", acts.evicted, out.Evicted, wantEvicted)
			}
			if len(acts.resized) != 0 {
				t.Errorf("resized %v: the spec already carries the Recommendation", acts.resized)
			}
			if want := (PodCounts{Total: 1, Stale: tc.wantStale}); out.Pods != want {
				t.Errorf("counts = %+v, want %+v", out.Pods, want)
			}
		})
	}
}

// A dry run counts by the same plan as a pass that applies.
func TestApply_DryRun_CountsAStagedRequestTheKubeletHasNotEnacted(t *testing.T) {
	for _, tc := range []struct {
		name      string
		running   *corev1.ResourceRequirements
		wantStale int
	}{
		{"a deferred increase", cpuResources("100m", "400m"), 1},
		{"deferred limits alone", cpuResources("200m", "200m"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, pod, objs := stagedFixture(t, "Deployment")
			pendingSince(pod, corev1.PodReasonDeferred, stagedNow)
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Resources: tc.running}}
			var acts podActions

			out := New(acts.client(t, objs...), true).Apply(context.Background(), m, Recommendation{AllNodes: stagedRecs}, ApplySettings{DryRun: true})

			if want := (PodCounts{Total: 1, Stale: tc.wantStale}); out.Kind != ResultCountedOnly || out.Pods != want {
				t.Errorf("result = kind %v pods %+v, want counted only with %+v", out.Kind, out.Pods, want)
			}
		})
	}
}

// The kubelet's verdict counts whether or not the Recommendation has moved
// since the resize it was given on. A pod waiting on the kubelet for a request
// stays stale through a new resize, and one the pass has given up resizing is
// evicted, or left where its kind is never evicted, unless the Recommendation
// now asks less than the staged request: only that may fit where the staged
// resize did not. Otherwise a Recommendation moving by a millicore between
// passes would keep the pod from its deadline for ever.
func TestApply_ChangedRecommendationOnAStagedResize(t *testing.T) {
	increase, limitsAlone, enacted := cpuResources("100m", "400m"), cpuResources("200m", "200m"), cpuResources("200m", "400m")
	const overdue, young = 6 * time.Minute, 4 * time.Minute
	for _, tc := range []struct {
		name string
		// kind defaults to Deployment.
		kind string
		// verdict is the kubelet's on the staged 200m, empty for none.
		verdict     string
		deferredFor time.Duration
		running     *corev1.ResourceRequirements
		// request and limit are the Recommendation's; limit defaults to the
		// staged 400m.
		request, limit string
		wantEvicted    bool
		wantResized    bool
		wantStale      int
	}{
		{name: "deferred past the deadline, the Recommendation 1m higher", verdict: corev1.PodReasonDeferred, deferredFor: overdue, running: increase, request: "201m", wantEvicted: true},
		{
			name: "deferred past the deadline, the Recommendation 1m higher, on a Job", kind: "Job",
			verdict: corev1.PodReasonDeferred, deferredFor: overdue, running: increase, request: "201m", wantStale: 1,
		},
		{
			name:    "deferred past the deadline, the Recommendation below the staged request",
			verdict: corev1.PodReasonDeferred, deferredFor: overdue, running: increase, request: "150m", wantResized: true, wantStale: 1,
		},
		{
			name: "deferred past the deadline, the Recommendation below the staged request, on a Job", kind: "Job",
			verdict: corev1.PodReasonDeferred, deferredFor: overdue, running: increase, request: "150m", wantResized: true, wantStale: 1,
		},
		{
			name:    "deferred past the deadline, the Recommendation back at what the pod runs",
			verdict: corev1.PodReasonDeferred, deferredFor: overdue, running: increase, request: "100m", wantResized: true,
		},
		{
			name:    "deferred past the deadline, only the limit moved",
			verdict: corev1.PodReasonDeferred, deferredFor: overdue, running: increase, request: "200m", limit: "500m", wantEvicted: true,
		},
		{
			name:    "deferred for less than the deadline, the Recommendation 1m higher",
			verdict: corev1.PodReasonDeferred, deferredFor: young, running: increase, request: "201m", wantResized: true, wantStale: 1,
		},
		{name: "infeasible, the Recommendation 1m higher", verdict: corev1.PodReasonInfeasible, running: increase, request: "201m", wantEvicted: true},
		{name: "infeasible, the Recommendation 1m higher, on a Job", kind: "Job", verdict: corev1.PodReasonInfeasible, running: increase, request: "201m", wantStale: 1},
		{
			name:    "infeasible, the Recommendation below the staged request",
			verdict: corev1.PodReasonInfeasible, running: increase, request: "150m", wantResized: true, wantStale: 1,
		},
		{name: "errored, the Recommendation 1m higher", verdict: corev1.PodReasonError, running: increase, request: "201m", wantEvicted: true},
		// Nothing shows what the staged resize raised, so a lower request
		// may be one that fits.
		{name: "infeasible, nothing reported, the Recommendation 1m higher", verdict: corev1.PodReasonInfeasible, request: "201m", wantEvicted: true},
		{
			name:    "infeasible, nothing reported, the Recommendation below the staged request",
			verdict: corev1.PodReasonInfeasible, request: "150m", wantResized: true, wantStale: 1,
		},
		// The verdict is on limits alone: the pod runs the staged request,
		// and a resize of its request fixes it like any other pod.
		{name: "infeasible limits alone, the Recommendation's request higher", verdict: corev1.PodReasonInfeasible, running: limitsAlone, request: "250m", wantResized: true},
		{name: "no verdict, the Recommendation's request higher", running: enacted, request: "250m", wantResized: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind := tc.kind
			if kind == "" {
				kind = "Deployment"
			}
			m, pod, objs := stagedFixture(t, kind)
			switch tc.verdict {
			case "":
			case corev1.PodReasonError:
				errored(pod)
			default:
				pendingSince(pod, tc.verdict, stagedNow.Add(-tc.deferredFor))
			}
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Resources: tc.running}}
			limit := tc.limit
			if limit == "" {
				limit = "400m"
			}
			recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp(tc.request), CPULimit: qtyp(limit)}}
			var acts podActions
			p := New(acts.client(t, objs...), true, WithClock(clocktesting.NewFakeClock(stagedNow)), WithResizeDeferredTimeout(deferredTimeout))

			out := p.Apply(context.Background(), m, Recommendation{AllNodes: recs}, ApplySettings{EvictLastReady: true})

			if out.Kind != ResultDone {
				t.Fatalf("result = kind %v err %v, want done", out.Kind, out.Err)
			}
			var wantEvicted, wantResized []string
			if tc.wantEvicted {
				wantEvicted = []string{"p"}
			}
			if tc.wantResized {
				wantResized = []string{"p"}
			}
			if !slices.Equal(acts.evicted, wantEvicted) || !slices.Equal(acts.resized, wantResized) {
				t.Errorf("evicted %v resized %v, want evicted %v resized %v", acts.evicted, acts.resized, wantEvicted, wantResized)
			}
			if want := (PodCounts{Total: 1, Stale: tc.wantStale}); out.Pods != want {
				t.Errorf("counts = %+v, want %+v", out.Pods, want)
			}
		})
	}
}

// A staged resize that raises a request by less than the upsize threshold,
// measured from what the kubelet enacted, is no more a reason to evict a pod
// than the same increase was before it was submitted (docs/adr/0012):
// whatever the kubelet's verdict and however long it has stood, the pod is
// neither evicted nor stale, and the increase is counted as suppressed. At the
// threshold the verdict counts as for any request.
//
// The spec carries 200m: under tol5 a raise from 195m is below the threshold
// of 10m, and one from 190m is at it.
func TestApply_StagedSmallIncreaseNeverEvicts(t *testing.T) {
	small, atThreshold := cpuResources("195m", "400m"), cpuResources("190m", "400m")
	held := map[Suppression]int{{corev1.ResourceCPU, Increase}: 1}
	const overdue = 3 * time.Hour
	for _, tc := range []struct {
		name string
		// kind defaults to Deployment.
		kind    string
		verdict string
		running *corev1.ResourceRequirements
		// request is the Recommendation's, the staged 200m when empty.
		request string
		// tol defaults to tol5.
		tol            *Tolerance
		wantEvicted    bool
		wantResized    bool
		wantStale      int
		wantSuppressed map[Suppression]int
	}{
		{name: "infeasible", verdict: corev1.PodReasonInfeasible, running: small, wantSuppressed: held},
		{name: "errored", verdict: corev1.PodReasonError, running: small, wantSuppressed: held},
		{name: "deferred for hours", verdict: corev1.PodReasonDeferred, running: small, wantSuppressed: held},
		{name: "infeasible on a Job", kind: "Job", verdict: corev1.PodReasonInfeasible, running: small, wantSuppressed: held},
		{name: "infeasible, at the threshold", verdict: corev1.PodReasonInfeasible, running: atThreshold, wantEvicted: true},
		{name: "deferred for hours, at the threshold", verdict: corev1.PodReasonDeferred, running: atThreshold, wantEvicted: true},
		{name: "infeasible on a Job, at the threshold", kind: "Job", verdict: corev1.PodReasonInfeasible, running: atThreshold, wantStale: 1},
		{name: "infeasible, the upsize threshold at zero", verdict: corev1.PodReasonInfeasible, running: small, tol: &Tolerance{Downsize: bands5}, wantEvicted: true},
		// What the pod runs is not reported: nothing shows the raise is small.
		{name: "infeasible, nothing reported", verdict: corev1.PodReasonInfeasible, wantEvicted: true},
		{name: "infeasible, the Recommendation 3m higher", verdict: corev1.PodReasonInfeasible, running: small, request: "203m", wantResized: true},
		{name: "infeasible, the Recommendation past the threshold", verdict: corev1.PodReasonInfeasible, running: small, request: "250m", wantResized: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind := tc.kind
			if kind == "" {
				kind = "Deployment"
			}
			m, pod, objs := stagedFixture(t, kind)
			if tc.verdict == corev1.PodReasonError {
				errored(pod)
			} else {
				pendingSince(pod, tc.verdict, stagedNow.Add(-overdue))
			}
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Resources: tc.running}}
			recs := stagedRecs
			if tc.request != "" {
				recs = map[string]ContainerRecommendation{"app": {CPURequest: qtyp(tc.request), CPULimit: qtyp("400m")}}
			}
			tol := tol5
			if tc.tol != nil {
				tol = *tc.tol
			}
			var acts podActions
			p := New(acts.client(t, objs...), true, WithClock(clocktesting.NewFakeClock(stagedNow)), WithResizeDeferredTimeout(deferredTimeout))

			out := p.Apply(context.Background(), m, Recommendation{AllNodes: recs}, ApplySettings{Tolerance: tol, EvictLastReady: true})

			if out.Kind != ResultDone {
				t.Fatalf("result = kind %v err %v, want done", out.Kind, out.Err)
			}
			var wantEvicted, wantResized []string
			if tc.wantEvicted {
				wantEvicted = []string{"p"}
			}
			if tc.wantResized {
				wantResized = []string{"p"}
			}
			if !slices.Equal(acts.evicted, wantEvicted) || !slices.Equal(acts.resized, wantResized) {
				t.Errorf("evicted %v resized %v, want evicted %v resized %v", acts.evicted, acts.resized, wantEvicted, wantResized)
			}
			if want := (PodCounts{Total: 1, Stale: tc.wantStale}); out.Pods != want {
				t.Errorf("counts = %+v, want %+v", out.Pods, want)
			}
			if !maps.Equal(out.Suppressed, tc.wantSuppressed) {
				t.Errorf("suppressed = %v, want %v", out.Suppressed, tc.wantSuppressed)
			}
		})
	}
}

// A pod that crash-loops on the resources it ran before a resize the kubelet
// never enacted says nothing against the Recommendation its spec carries: it
// does not hold back the pass's evictions, its own included.
func TestApply_CrashLoopOnAnUnenactedResizeDoesNotHaltThePass(t *testing.T) {
	m, pod, objs := stagedFixture(t, "Deployment")
	pendingSince(crashLooping(pod), corev1.PodReasonInfeasible, stagedNow)
	pod.Status.ContainerStatuses[0].Resources = cpuResources("100m", "400m")
	var acts podActions
	p := New(acts.client(t, objs...), true, WithClock(clocktesting.NewFakeClock(stagedNow)))

	out := p.Apply(context.Background(), m, Recommendation{AllNodes: stagedRecs}, ApplySettings{EvictLastReady: true})

	if out.Kind != ResultDone {
		t.Fatalf("result = kind %v err %v, want done", out.Kind, out.Err)
	}
	if want := []string{"p"}; !slices.Equal(acts.evicted, want) {
		t.Errorf("evicted %v, want %v", acts.evicted, want)
	}
}

// What a pass does with the other of two pods whose request increase the
// kubelet deferred, once it has evicted one past the deadline and waited for
// its replacement. The wait lasts as long as the replacement takes, and the
// pod it leaves is not the pod listed before it: the eviction frees the room
// the kubelet was waiting for. The other pod is judged, and counted, as the
// wait left it.
func TestApply_PodIsJudgedAsTheWaitForAReplacementLeftIt(t *testing.T) {
	const overdue, young = 6 * time.Minute, 4 * time.Minute
	enacted := func(ctx context.Context, c client.Client, _ Member, other *corev1.Pod) error {
		other.Status.Conditions = slices.DeleteFunc(other.Status.Conditions, func(cond corev1.PodCondition) bool {
			return cond.Type == corev1.PodResizePending
		})
		other.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Resources: cpuResources("200m", "400m")}}
		return c.Status().Update(ctx, other)
	}
	for _, tc := range []struct {
		name string
		// deferredFor is how long "a", the first pod the pass judges, has
		// been deferred. "b" is past the deadline.
		deferredFor time.Duration
		// during is what happens to the other pod while the pass waits for
		// the replacement of the first it evicts.
		during      func(ctx context.Context, c client.Client, m Member, other *corev1.Pod) error
		wantEvicted []string
		want        PodCounts
	}{
		{
			name:        "the kubelet enacts the resize of the second pod",
			deferredFor: overdue,
			during:      enacted,
			wantEvicted: []string{"a"},
			want:        PodCounts{Total: 2},
		},
		{
			name:        "the resize of the second pod is still deferred",
			deferredFor: overdue,
			during:      func(context.Context, client.Client, Member, *corev1.Pod) error { return nil },
			wantEvicted: []string{"a", "b"},
			want:        PodCounts{Total: 2},
		},
		{
			name:        "the kubelet enacts the resize of a pod already judged stale",
			deferredFor: young,
			during:      enacted,
			wantEvicted: []string{"b"},
			want:        PodCounts{Total: 2},
		},
		{
			name:        "a scale-down removes the second pod",
			deferredFor: overdue,
			during: func(ctx context.Context, c client.Client, m Member, other *corev1.Pod) error {
				var deploy appsv1.Deployment
				if err := c.Get(ctx, client.ObjectKeyFromObject(m.Object), &deploy); err != nil {
					return err
				}
				wanting(Member{Object: &deploy}, 1)
				return errors.Join(c.Update(ctx, &deploy), c.Delete(ctx, other))
			},
			wantEvicted: []string{"a"},
			want:        PodCounts{Total: 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, rs, newPod := webDeployment(2)
			deferred := func(name string, d time.Duration) *corev1.Pod {
				pod := pendingSince(newPod(name, "200m"), corev1.PodReasonDeferred, stagedNow.Add(-d))
				pod.Spec.Containers[0].Resources = *cpuResources("200m", "400m")
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Resources: cpuResources("100m", "400m")}}
				return pod
			}
			clk := clocktesting.NewFakeClock(stagedNow)
			var evicted []string
			replacing := replacingEvictions(&evicted, stagedRecs)
			c := clusterOf(t, m).
				WithObjects(rs, deferred("a", tc.deferredFor), deferred("b", overdue)).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj, subObj client.Object, opts ...client.SubResourceCreateOption) error {
						if err := replacing.SubResourceCreate(ctx, inner, sub, obj, subObj, opts...); err != nil || len(evicted) != 1 {
							return err
						}
						clk.Step(30 * time.Second)
						name := "b"
						if obj.GetName() == "b" {
							name = "a"
						}
						var other corev1.Pod
						if err := inner.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: name}, &other); err != nil {
							return err
						}
						return tc.during(ctx, inner, m, &other)
					},
				}).
				Build()
			p := New(c, true, WithClock(clk), WithResizeDeferredTimeout(deferredTimeout))

			out := p.Apply(context.Background(), m, Recommendation{AllNodes: stagedRecs}, ApplySettings{})

			if out.Kind != ResultDone {
				t.Fatalf("result = kind %v err %v, want done", out.Kind, out.Err)
			}
			if !slices.Equal(evicted, tc.wantEvicted) || !slices.Equal(out.Evicted, tc.wantEvicted) {
				t.Errorf("evicted %v (result %v), want %v", evicted, out.Evicted, tc.wantEvicted)
			}
			if len(out.Resized) != 0 {
				t.Errorf("resized %v: every spec already carries the Recommendation", out.Resized)
			}
			if out.Pods != tc.want {
				t.Errorf("counts = %+v, want %+v", out.Pods, tc.want)
			}
		})
	}
}
