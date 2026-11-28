package workload

import (
	"context"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

			out := p.Apply(context.Background(), m, stagedRecs, ApplySettings{})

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

			out := New(acts.client(t, objs...), true).Apply(context.Background(), m, stagedRecs, ApplySettings{DryRun: true})

			if want := (PodCounts{Total: 1, Stale: tc.wantStale}); out.Kind != ResultCountedOnly || out.Pods != want {
				t.Errorf("result = kind %v pods %+v, want counted only with %+v", out.Kind, out.Pods, want)
			}
		})
	}
}

// A verdict speaks of the resize it was given on. A Recommendation that has
// changed since is submitted, the kubelet judges it afresh, and the pod counts
// as fixed for the pass that resized it: the verdict it still carries is the
// old one.
func TestApply_ChangedRecommendationIsSubmittedPastAnOldVerdict(t *testing.T) {
	for _, kind := range []string{"Deployment", "Job"} {
		for _, verdict := range []string{corev1.PodReasonDeferred, corev1.PodReasonInfeasible, corev1.PodReasonError} {
			t.Run(kind+"/"+verdict, func(t *testing.T) {
				m, pod, objs := stagedFixture(t, kind)
				if verdict == corev1.PodReasonError {
					errored(pod)
				} else {
					pendingSince(pod, verdict, stagedNow.Add(-time.Hour))
				}
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Resources: cpuResources("100m", "400m")}}
				var acts podActions
				p := New(acts.client(t, objs...), true, WithClock(clocktesting.NewFakeClock(stagedNow)), WithResizeDeferredTimeout(deferredTimeout))
				recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("150m"), CPULimit: qtyp("400m")}}

				out := p.Apply(context.Background(), m, recs, ApplySettings{})

				if out.Kind != ResultDone {
					t.Fatalf("result = kind %v err %v, want done", out.Kind, out.Err)
				}
				if want := []string{"p"}; !slices.Equal(acts.resized, want) || len(acts.evicted) != 0 {
					t.Errorf("resized %v evicted %v, want resized %v and nothing evicted", acts.resized, acts.evicted, want)
				}
				if want := (PodCounts{Total: 1}); out.Pods != want {
					t.Errorf("counts = %+v, want %+v", out.Pods, want)
				}
			})
		}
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

	out := p.Apply(context.Background(), m, stagedRecs, ApplySettings{})

	if out.Kind != ResultDone {
		t.Fatalf("result = kind %v err %v, want done", out.Kind, out.Err)
	}
	if want := []string{"p"}; !slices.Equal(acts.evicted, want) {
		t.Errorf("evicted %v, want %v", acts.evicted, want)
	}
}
