package workload

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// wanting is m wanting n pods.
func wanting(m Member, n int32) Member {
	switch o := m.Object.(type) {
	case *appsv1.DaemonSet:
		o.Status.DesiredNumberScheduled = n
	case *appsv1.Deployment:
		o.Spec.Replicas = &n
	case *appsv1.StatefulSet:
		o.Spec.Replicas = &n
	}
	return m
}

// webDeployment is a Deployment wanting replicas pods, the ReplicaSet its
// pods belong to, and a builder of those pods.
func webDeployment(replicas int32) (Member, *appsv1.ReplicaSet, func(name, cpu string) *corev1.Pod) {
	m := wanting(deploymentMember("web", "dep-uid"), replicas)
	rs := replicaSetOwnedBy("web-abc", "web", "dep-uid")
	return m, rs, func(name, cpu string) *corev1.Pod {
		return replicaSetOwnedPod(name, "web-abc", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)})
	}
}

func crashLooping(pod *corev1.Pod) *corev1.Pod {
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  "app",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
	}}
	return pod
}

// unschedulable is pod Pending, the scheduler having found it no node for d.
func unschedulable(pod *corev1.Pod, d time.Duration) *corev1.Pod {
	pod.Status.Phase = corev1.PodPending
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable,
		LastTransitionTime: metav1.NewTime(time.Now().Add(-d)),
	}}
	return pod
}

// notReadyFor is pod Running, its Ready condition False for d.
func notReadyFor(pod *corev1.Pod, d time.Duration) *corev1.Pod {
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(time.Now().Add(-d)),
	}}
	return pod
}

// createdAgo is pod created d ago.
func createdAgo(pod *corev1.Pod, d time.Duration) *corev1.Pod {
	pod.CreationTimestamp = metav1.NewTime(time.Now().Add(-d))
	return pod
}

// nodeReady is the node named name whose Ready condition is status.
func nodeReady(name string, status corev1.ConditionStatus) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}},
	}
}

// cordoned is node closed to new pods.
func cordoned(node *corev1.Node) *corev1.Node {
	node.Spec.Unschedulable = true
	return node
}

// failingNodeReads is funcs whose reads of a Node fail.
func failingNodeReads(funcs interceptor.Funcs) interceptor.Funcs {
	funcs.Get = func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.Node); ok {
			return errors.New("cache not synced")
		}
		return inner.Get(ctx, key, obj, opts...)
	}
	return funcs
}

// arriving is evictionInterceptor for a member whose replacements arrive as
// shape makes them: every evicted pod is replaced by "<name>-new", carrying
// recs and created at the instant clk reads, then handed to shape.
func arriving(evictedNames *[]string, recs map[string]ContainerRecommendation, clk clock.PassiveClock, shape func(*corev1.Pod)) interceptor.Funcs {
	return interceptor.Funcs{
		SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
			if sub != "eviction" {
				return nil
			}
			*evictedNames = append(*evictedNames, obj.GetName())
			return replaceEvicted(ctx, inner, obj, obj.GetName()+"-new", obj.GetUID()+"-new", recs, func(pod *corev1.Pod) {
				pod.CreationTimestamp = metav1.NewTime(clk.Now())
				shape(pod)
			})
		},
	}
}

// pending is pod created and not started yet: pulling its image, or creating
// its containers.
func pending(pod *corev1.Pod) { pod.Status = corev1.PodStatus{Phase: corev1.PodPending} }

// turnReady makes the pod under name Running and Ready.
func turnReady(t *testing.T, c client.Client, name string) {
	t.Helper()
	var pod corev1.Pod
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, &pod); err != nil {
		t.Fatal(err)
	}
	pod.Status = corev1.PodStatus{
		Phase:      corev1.PodRunning,
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
	}
	if err := c.Status().Update(context.Background(), &pod); err != nil {
		t.Fatal(err)
	}
}

// hourOpts lets a replacement an hour to arrive, for passes that wait for
// none: what they measure against it is how long a pod has been unschedulable.
func hourOpts() []Option {
	return []Option{WithReadyPollInterval(5 * time.Millisecond), WithReadyTimeout(time.Hour)}
}

// leapingClock is a fake clock whose waits elapse at once.
type leapingClock struct{ *clocktesting.FakeClock }

func (c leapingClock) After(d time.Duration) <-chan time.Time {
	c.Step(d)
	fired := make(chan time.Time, 1)
	fired <- c.Now()
	return fired
}

// shortWaitOpts is for passes whose wait for a replacement times out: on a
// leaping clock the timeout costs no real time.
func shortWaitOpts() []Option {
	return []Option{WithClock(leapingClock{clocktesting.NewFakeClock(time.Now())})}
}

// The wait for a replacement runs on the Patcher's clock: it gives up once
// the timeout has elapsed there, however little time has really passed.
func TestApply_WaitForAReplacementRunsOnTheClock(t *testing.T) {
	m, rs, pod := webDeployment(2)
	var evicted []string
	c := clusterOf(t, m).
		WithObjects(rs, pod("a", "50m"), pod("b", "50m")).
		WithInterceptorFuncs(evictionInterceptor(&evicted)).
		Build()
	start := time.Now()
	clk := leapingClock{clocktesting.NewFakeClock(start)}
	p := New(c, false, WithClock(clk), WithReadyTimeout(10*time.Minute), WithReadyPollInterval(time.Minute))

	out := p.Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})

	if out.Kind != ResultFailed || !errors.Is(out.Err, errReplacementNotCreated) {
		t.Fatalf("result = kind %v err %v, want failed on a replacement not created", out.Kind, out.Err)
	}
	if waited := clk.Since(start); waited <= 10*time.Minute || waited > 12*time.Minute {
		t.Errorf("the wait lasted %s on the clock, want just past the 10m timeout", waited)
	}
}

// The defect this pins: the apiserver rejects every replacement the webhook
// gave the recommendation (a quota, a LimitRange, an admission policy), so the
// evicted pod is gone and no pod is pending. Taking that for quiescence, one
// pass evicted every pod of the workload. The member still wants three pods:
// the pass stops at the first, and the next ones evict nothing while it is
// short.
func TestApply_ReplacementNeverCreatedCostsOnePod(t *testing.T) {
	m, rs, pod := webDeployment(3)
	var evicted []string
	c := clusterOf(t, m).
		WithObjects(rs, pod("a", "50m"), pod("b", "50m"), pod("c", "50m")).
		WithInterceptorFuncs(evictionInterceptor(&evicted)).
		Build()
	p := New(c, false, shortWaitOpts()...)

	out := p.Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})
	if out.Kind != ResultFailed || out.Step != StepPatch || !errors.Is(out.Err, errReplacementNotCreated) {
		t.Fatalf("pass 1 = kind %v step %q err %v, want failed at %q on a replacement not created", out.Kind, out.Step, out.Err, StepPatch)
	}
	if want := []string{"a"}; !slices.Equal(evicted, want) || !slices.Equal(out.Evicted, want) {
		t.Fatalf("pass 1 evicted %v (result %v), want exactly %v", evicted, out.Evicted, want)
	}

	out = p.Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})
	if out.Kind != ResultFailed || out.Step != StepPatch || !errors.Is(out.Err, errShortOfPods) {
		t.Fatalf("pass 2 = kind %v step %q err %v, want failed at %q on a member short of pods", out.Kind, out.Step, out.Err, StepPatch)
	}
	if want := []string{"a"}; !slices.Equal(evicted, want) || out.Changed() != 0 {
		t.Errorf("pass 2 evicted %v (changed %d), want nothing more than %v", evicted, out.Changed(), want)
	}
}

// Each kind that evicts reads what its member wants from its own field, a
// DaemonSet from status.desiredNumberScheduled: a kind read as wanting
// nothing would take a replacement that never comes for a scale-down.
func TestApply_EveryEvictingKindWaitsForItsReplacement(t *testing.T) {
	for _, kind := range SupportedKinds {
		if InPlaceOnly(kind) {
			continue
		}
		t.Run(kind, func(t *testing.T) {
			fx := kindFixtures()[kind]
			var evicted []string
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(fx.objs...).
				WithInterceptorFuncs(evictionInterceptor(&evicted)).Build()

			out := New(c, false, shortWaitOpts()...).Apply(context.Background(), fx.member, Recommendation{AllNodes: applyRecs}, ApplySettings{EvictLastReady: true})
			if out.Kind != ResultFailed || out.Step != StepPatch || !errors.Is(out.Err, errReplacementNotCreated) {
				t.Fatalf("result = kind %v step %q err %v, want failed at %q on a replacement not created", out.Kind, out.Step, out.Err, StepPatch)
			}
			if want := []string{"owned"}; !slices.Equal(evicted, want) {
				t.Errorf("evicted %v, want %v", evicted, want)
			}
		})
	}
}

func TestApply_DaemonSetWantsItsDesiredNumberScheduled(t *testing.T) {
	m := wanting(testMember(), 3)
	var evicted []string
	c := clusterOf(t, m).
		WithObjects(cpuPod("a", "50m"), cpuPod("b", "50m"), cpuPod("c", "50m")).
		WithInterceptorFuncs(evictionInterceptor(&evicted)).
		Build()

	out := New(c, false, shortWaitOpts()...).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})
	if !errors.Is(out.Err, errReplacementNotCreated) {
		t.Fatalf("err = %v, want a replacement not created", out.Err)
	}
	if want := []string{"a"}; !slices.Equal(evicted, want) {
		t.Errorf("evicted %v, want %v", evicted, want)
	}
}

// An autoscaler that scales the member down while a replacement is awaited
// lowers what the member wants: the wait must not stall on a pod nothing will
// create.
func TestApply_ScaleDownDuringTheWaitDoesNotStallTheLoop(t *testing.T) {
	m, rs, pod := webDeployment(2)
	var evicted []string
	replacing := replacingEvictions(&evicted, applyRecs)
	c := clusterOf(t, m).
		WithObjects(rs, pod("a", "50m"), pod("b", "50m")).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj, subObj client.Object, opts ...client.SubResourceCreateOption) error {
				if sub != "eviction" || obj.GetName() != "a" {
					return replacing.SubResourceCreate(ctx, inner, sub, obj, subObj, opts...)
				}
				evicted = append(evicted, obj.GetName())
				var deploy appsv1.Deployment
				if err := inner.Get(ctx, client.ObjectKeyFromObject(m.Object), &deploy); err != nil {
					return err
				}
				wanting(Member{Object: &deploy}, 1)
				if err := inner.Update(ctx, &deploy); err != nil {
					return err
				}
				return inner.Delete(ctx, obj)
			},
		}).
		Build()

	out := New(c, false, testEvictionOpts()...).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{EvictLastReady: true})
	if out.Kind != ResultDone {
		t.Fatalf("result = kind %v err %v, want done", out.Kind, out.Err)
	}
	if want := []string{"a", "b"}; !slices.Equal(evicted, want) {
		t.Errorf("evicted %v, want %v: the scale-down stalled the loop", evicted, want)
	}
}

// A replacement that arrives and never turns Ready, whatever keeps it from
// it, costs the workload one pod: the pass that evicted waits for it and
// fails, and the passes after it evict nothing while it is not Ready, with
// the last Ready pod kept or not. Once it is Ready the rest follows.
func TestApply_ReplacementNeverReadyCostsOnePod(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stuck func(*corev1.Pod)
	}{
		{"pulling its image", pending},
		{"Running with no Ready condition", func(pod *corev1.Pod) { pod.Status.Conditions = nil }},
		{"failing its readiness probe", func(pod *corev1.Pod) {
			pod.Status.Conditions = []corev1.PodCondition{{
				Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: pod.CreationTimestamp,
			}}
		}},
	} {
		for _, evictLastReady := range []bool{false, true} {
			name := tc.name + ", last Ready pod kept"
			if evictLastReady {
				name = tc.name + ", last Ready pod evicted"
			}
			t.Run(name, func(t *testing.T) {
				m, rs, pod := webDeployment(3)
				clk := leapingClock{clocktesting.NewFakeClock(time.Now())}
				healthy := false
				var evicted []string
				c := clusterOf(t, m).
					WithObjects(rs, pod("a", "50m"), pod("b", "50m"), pod("c", "50m")).
					WithInterceptorFuncs(arriving(&evicted, applyRecs, clk, func(pod *corev1.Pod) {
						if !healthy {
							tc.stuck(pod)
						}
					})).
					Build()
				p := New(c, false, WithClock(clk))
				apply := func() Result {
					return p.Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{EvictLastReady: evictLastReady})
				}

				out := apply()
				if out.Kind != ResultFailed || out.Step != StepPatch || !errors.Is(out.Err, errReplacementNotReady) {
					t.Fatalf("pass 1 = kind %v step %q err %v, want failed at %q on a replacement not Ready", out.Kind, out.Step, out.Err, StepPatch)
				}
				if want := []string{"a"}; !slices.Equal(evicted, want) || !slices.Equal(out.Evicted, want) {
					t.Fatalf("pass 1 evicted %v (result %v), want exactly %v", evicted, out.Evicted, want)
				}

				for pass := 2; pass <= 3; pass++ {
					out = apply()
					if out.Kind != ResultFailed || out.Step != StepPatch || !errors.Is(out.Err, errNotReady) {
						t.Fatalf("pass %d = kind %v step %q err %v, evicted %v; want failed at %q on a pod carrying the recommendation not Ready", pass, out.Kind, out.Step, out.Err, evicted, StepPatch)
					}
					if want := []string{"a"}; !slices.Equal(evicted, want) || out.Changed() != 0 {
						t.Fatalf("pass %d evicted %v (changed %d), want nothing more than %v", pass, evicted, out.Changed(), want)
					}
				}

				healthy = true
				turnReady(t, c, "a-new")
				out = apply()
				if want := (PodCounts{Total: 3}); out.Kind != ResultDone || out.Pods != want {
					t.Fatalf("pass 4 = kind %v err %v pods %+v, want done with %+v", out.Kind, out.Err, out.Pods, want)
				}
				if want := []string{"a", "b", "c"}; !slices.Equal(evicted, want) {
					t.Errorf("evicted %v once the replacement is Ready, want %v", evicted, want)
				}
			})
		}
	}
}

// A StatefulSet's replacement takes the name of the pod it replaces and is
// told from it by UID: one that is not Ready holds the wait, although a pod
// under that name was already not Ready before the eviction.
func TestApply_StatefulSetReplacementUnderTheSameNameMustTurnReady(t *testing.T) {
	m := wanting(statefulSetMember(), 3)
	stale := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}
	var evicted []string
	c := clusterOf(t, m).
		WithObjects(statefulSetPod("web-0", stale), notReady(statefulSetPod("web-1", stale)), notReady(statefulSetPod("web-2", stale))).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub != "eviction" {
					return nil
				}
				evicted = append(evicted, obj.GetName())
				return replaceEvicted(ctx, inner, obj, obj.GetName(), obj.GetUID()+"-new", applyRecs, pending)
			},
		}).
		Build()

	out := New(c, false, shortWaitOpts()...).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})

	if out.Kind != ResultFailed || !errors.Is(out.Err, errReplacementNotReady) {
		t.Fatalf("result = kind %v err %v, want failed on a replacement not Ready", out.Kind, out.Err)
	}
	if want := []string{"web-2"}; !slices.Equal(evicted, want) {
		t.Errorf("evicted %v, want %v", evicted, want)
	}
}

// An eviction the apiserver accepts while the pod stays (a finalizer, a
// kubelet that does not drain) halts the pass as well.
func TestApply_EvictedPodThatRemainsHaltsTheLoop(t *testing.T) {
	m := wanting(testMember(), 2)
	var evicted []string
	c := clusterOf(t, m).
		WithObjects(cpuPod("a", "50m"), cpuPod("b", "50m")).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, obj client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evicted = append(evicted, obj.GetName())
				}
				return nil
			},
		}).
		Build()

	out := New(c, false, shortWaitOpts()...).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})
	if !errors.Is(out.Err, errEvictedPodRemains) {
		t.Fatalf("err = %v, want an evicted pod that remains", out.Err)
	}
	if want := []string{"a"}; !slices.Equal(evicted, want) {
		t.Errorf("evicted %v, want %v", evicted, want)
	}
}

// A pod that enters CrashLoopBackOff while a replacement is awaited halts the
// loop: otherwise a bad recommendation cascades through every pod of the
// workload before the next reconcile can revise it.
func TestApply_CrashLoopDuringTheWaitHaltsTheLoop(t *testing.T) {
	m := wanting(testMember(), 2)
	var evicted []string
	c := clusterOf(t, m).
		WithObjects(cpuPod("a", "50m"), cpuPod("b", "50m")).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub != "eviction" {
					return nil
				}
				evicted = append(evicted, obj.GetName())
				if err := inner.Delete(ctx, obj); err != nil {
					return err
				}
				return inner.Create(ctx, crashLooping(cpuPod(obj.GetName()+"-new", "200m")))
			},
		}).
		Build()
	p := New(c, false, testEvictionOpts()...)

	out := p.Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})
	if out.Kind != ResultFailed || !errors.Is(out.Err, errCrashLoopBackOff) {
		t.Fatalf("pass 1 = kind %v err %v, want the crash-loop halt", out.Kind, out.Err)
	}
	if want := []string{"a"}; !slices.Equal(evicted, want) {
		t.Fatalf("pass 1 evicted %v, want %v", evicted, want)
	}

	// The wait only sees a crash loop that starts during the pass that
	// evicted: without the gate, pass 2 would evict "b" before noticing the
	// same replacement.
	out = p.Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})
	if out.Kind != ResultFailed || !errors.Is(out.Err, errCrashLoopBackOff) {
		t.Fatalf("pass 2 = kind %v err %v, want the crash-loop halt reported again", out.Kind, out.Err)
	}
	if want := []string{"a"}; !slices.Equal(evicted, want) || out.Changed() != 0 {
		t.Errorf("pass 2 evicted %v (changed %d) while a-new crash-loops on the recommendation", evicted, out.Changed())
	}
}

// What the gate judges before a pass's loop, on a member wanting two pods
// with one stale pod, "a", left to evict, under a Policy that lets the last
// Ready pod go: the gate alone holds "a" back.
func TestApply_EvictsNothingWhileReplacementsAreUnhealthy(t *testing.T) {
	for _, tc := range []struct {
		name string
		// peer is the member's other pod, or nil for a member short of one.
		peer *corev1.Pod
		// node is the node the cluster holds, when it holds one.
		node *corev1.Node
		// nodeReadsFail makes every read of a Node fail.
		nodeReadsFail bool
		// tol is the Policy's tolerance, none when unset.
		tol         Tolerance
		wantErr     error
		wantEvicted []string
		wantPods    PodCounts
	}{
		{
			name: "a healthy pod on the recommendation", peer: cpuPod("b", "200m"),
			wantEvicted: []string{"a"}, wantPods: PodCounts{Total: 2},
		},
		{
			name: "a crash-looping pod on the recommendation", peer: crashLooping(cpuPod("b", "200m")),
			wantErr: errCrashLoopBackOff,
		},
		{
			// It is not stale, so it is evidence against the recommendation
			// like a pod that carries it to the millicore.
			name: "a crash-looping pod within the upsize threshold of the recommendation", peer: crashLooping(cpuPod("b", "195m")), tol: tol5,
			wantErr: errCrashLoopBackOff,
		},
		{
			// A node autoscaler may still be provisioning for it.
			name: "a pod on the recommendation unschedulable for less than the timeout", peer: unschedulable(cpuPod("b", "200m"), time.Minute),
			wantPods: PodCounts{Total: 2, Stale: 1},
		},
		{
			name: "a pod on the recommendation unschedulable for longer than the timeout", peer: unschedulable(cpuPod("b", "200m"), 2*time.Hour),
			wantErr: errUnschedulable,
		},
		{
			// It may only be starting.
			name: "a pod on the recommendation not Ready for less than the timeout", peer: notReadyFor(cpuPod("b", "200m"), time.Minute),
			wantPods: PodCounts{Total: 2, Stale: 1},
		},
		{
			name: "a pod on the recommendation not Ready for longer than the timeout", peer: notReadyFor(cpuPod("b", "200m"), 2*time.Hour),
			wantErr: errNotReady,
		},
		{
			name: "an old pod on the recommendation that has just stopped being Ready", peer: createdAgo(notReadyFor(cpuPod("b", "200m"), time.Minute), 2*time.Hour),
			wantPods: PodCounts{Total: 2, Stale: 1},
		},
		{
			name: "a pod on the recommendation with no Ready condition, created less than the timeout ago", peer: createdAgo(notReady(cpuPod("b", "200m")), time.Minute),
			wantPods: PodCounts{Total: 2, Stale: 1},
		},
		{
			name: "a pod on the recommendation with no Ready condition, created longer ago than the timeout", peer: createdAgo(notReady(cpuPod("b", "200m")), 2*time.Hour),
			wantErr: errNotReady,
		},
		{
			// Nothing says for how long: it is taken for longer than the timeout.
			name: "a pod on the recommendation that is not Ready and carries no date", peer: notReady(cpuPod("b", "200m")),
			wantErr: errNotReady,
		},
		{
			name:    "a member short of a pod, none terminating",
			wantErr: errShortOfPods,
		},
		{
			name: "a pod on the recommendation long not Ready on a Ready node", peer: on("n", notReadyFor(cpuPod("b", "200m"), 2*time.Hour)),
			node:    nodeReady("n", corev1.ConditionTrue),
			wantErr: errNotReady,
		},
		{
			// A cordoned node still runs its pods.
			name: "a pod on the recommendation long not Ready on a cordoned node", peer: on("n", notReadyFor(cpuPod("b", "200m"), 2*time.Hour)),
			node:    cordoned(nodeReady("n", corev1.ConditionTrue)),
			wantErr: errNotReady,
		},
		{
			name: "a crash-looping pod on the recommendation on a Ready node", peer: on("n", crashLooping(cpuPod("b", "200m"))),
			node:    nodeReady("n", corev1.ConditionTrue),
			wantErr: errCrashLoopBackOff,
		},
		{
			// The node keeps the pod from being Ready, not the recommendation.
			name: "a pod on the recommendation long not Ready on a node that is not Ready", peer: on("n", notReadyFor(cpuPod("b", "200m"), 2*time.Hour)),
			node:        nodeReady("n", corev1.ConditionFalse),
			wantEvicted: []string{"a"}, wantPods: PodCounts{Total: 2},
		},
		{
			name: "a pod on the recommendation just not Ready on a node the control plane no longer hears", peer: on("n", notReadyFor(cpuPod("b", "200m"), time.Minute)),
			node:        nodeReady("n", corev1.ConditionUnknown),
			wantEvicted: []string{"a"}, wantPods: PodCounts{Total: 2},
		},
		{
			name: "a pod on the recommendation long not Ready on a node that no longer exists", peer: on("gone", notReadyFor(cpuPod("b", "200m"), 2*time.Hour)),
			wantEvicted: []string{"a"}, wantPods: PodCounts{Total: 2},
		},
		{
			// What the kubelet last reported before the node broke.
			name: "a crash-looping pod on the recommendation on a node that is not Ready", peer: on("n", crashLooping(notReady(cpuPod("b", "200m")))),
			node:        nodeReady("n", corev1.ConditionFalse),
			wantEvicted: []string{"a"}, wantPods: PodCounts{Total: 2},
		},
		{
			// A node that cannot be read is not known to be broken.
			name: "a pod on the recommendation long not Ready on a node that cannot be read", peer: on("n", notReadyFor(cpuPod("b", "200m"), 2*time.Hour)),
			node: nodeReady("n", corev1.ConditionFalse), nodeReadsFail: true,
			wantErr: errNotReady,
		},
		{
			name: "a crash-looping pod on the recommendation on a node that cannot be read", peer: on("n", crashLooping(cpuPod("b", "200m"))),
			node: nodeReady("n", corev1.ConditionFalse), nodeReadsFail: true,
			wantErr: errCrashLoopBackOff,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := wanting(testMember(), 2)
			var evicted []string
			funcs := replacingEvictions(&evicted, applyRecs)
			if tc.nodeReadsFail {
				funcs = failingNodeReads(funcs)
			}
			b := clusterOf(t, m).WithObjects(cpuPod("a", "50m")).WithInterceptorFuncs(funcs)
			if tc.peer != nil {
				b = b.WithObjects(tc.peer)
			}
			if tc.node != nil {
				b = b.WithObjects(tc.node)
			}

			out := New(b.Build(), false, hourOpts()...).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{Tolerance: tc.tol, EvictLastReady: true})

			if !slices.Equal(evicted, tc.wantEvicted) {
				t.Errorf("evicted %v, want %v", evicted, tc.wantEvicted)
			}
			if tc.wantErr != nil {
				if out.Kind != ResultFailed || out.Step != StepPatch || !errors.Is(out.Err, tc.wantErr) {
					t.Errorf("result = kind %v step %q err %v, want failed at %q on %q", out.Kind, out.Step, out.Err, StepPatch, tc.wantErr)
				}
				return
			}
			if out.Kind != ResultDone || !out.Counted || out.Pods != tc.wantPods {
				t.Errorf("result = kind %v err %v pods %+v, want done with %+v", out.Kind, out.Err, out.Pods, tc.wantPods)
			}
		})
	}
}

// One broken node must not freeze a DaemonSet's rollout: the pod on it,
// whatever it runs and shows, neither closes the gate nor holds the wait for
// the others' replacements, and it is not evicted itself, since no kubelet is
// there to end it. A stale one stays stale until its node is back or gone.
func TestApply_DaemonSetPodOnABrokenNodeDoesNotFreezeTheRollout(t *testing.T) {
	for _, tc := range []struct {
		name     string
		onBroken *corev1.Pod
		// node is the broken node, nil for one that no longer exists.
		node     *corev1.Node
		wantPods PodCounts
	}{
		{
			name: "stale, on a node that is not Ready", onBroken: notReadyFor(cpuPod("a", "50m"), 2*time.Hour),
			node: nodeReady("node-a", corev1.ConditionFalse), wantPods: PodCounts{Total: 4, Stale: 1},
		},
		{
			name: "stale, on a node that no longer exists", onBroken: notReadyFor(cpuPod("a", "50m"), 2*time.Hour),
			wantPods: PodCounts{Total: 4, Stale: 1},
		},
		{
			name: "on the recommendation and not Ready", onBroken: notReadyFor(cpuPod("a", "200m"), 2*time.Hour),
			node: nodeReady("node-a", corev1.ConditionUnknown), wantPods: PodCounts{Total: 4},
		},
		{
			name: "on the recommendation and crash-looping", onBroken: crashLooping(notReady(cpuPod("a", "200m"))),
			node: nodeReady("node-a", corev1.ConditionFalse), wantPods: PodCounts{Total: 4},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := wanting(testMember(), 4)
			var evicted []string
			b := clusterOf(t, m).
				WithObjects(on("node-a", tc.onBroken)).
				WithInterceptorFuncs(replacingEvictions(&evicted, applyRecs))
			if tc.node != nil {
				b = b.WithObjects(tc.node)
			}
			for _, name := range []string{"b", "c", "d"} {
				b = b.WithObjects(on("node-"+name, cpuPod(name, "50m")), nodeReady("node-"+name, corev1.ConditionTrue))
			}

			out := New(b.Build(), false, hourOpts()...).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})

			if out.Kind != ResultDone || !out.Counted || out.Pods != tc.wantPods {
				t.Errorf("result = kind %v err %v pods %+v, want done with %+v", out.Kind, out.Err, out.Pods, tc.wantPods)
			}
			if want := []string{"b", "c", "d"}; !slices.Equal(evicted, want) {
				t.Errorf("evicted %v, want %v", evicted, want)
			}
		})
	}
}

// A replacement that lands on a node which then breaks is not waited for: it
// says nothing of the recommendation, and the pass goes on to the next pod.
// On a node that is Ready it holds the wait as any replacement does.
func TestApply_ReplacementOnABrokenNodeDoesNotHoldTheWait(t *testing.T) {
	for _, tc := range []struct {
		name        string
		node        corev1.ConditionStatus
		arrives     func(*corev1.Pod)
		wantErr     error
		wantEvicted []string
	}{
		{name: "never Ready, its node not Ready", node: corev1.ConditionFalse, arrives: pending, wantEvicted: []string{"a", "b"}},
		{name: "crash-looping, its node not Ready", node: corev1.ConditionFalse, arrives: func(pod *corev1.Pod) { crashLooping(notReady(pod)) }, wantEvicted: []string{"a", "b"}},
		{name: "never Ready, its node Ready", node: corev1.ConditionTrue, arrives: pending, wantErr: errReplacementNotReady, wantEvicted: []string{"a"}},
		{name: "crash-looping, its node Ready", node: corev1.ConditionTrue, arrives: func(pod *corev1.Pod) { crashLooping(notReady(pod)) }, wantErr: errCrashLoopBackOff, wantEvicted: []string{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, rs, pod := webDeployment(2)
			clk := leapingClock{clocktesting.NewFakeClock(time.Now())}
			var evicted []string
			c := clusterOf(t, m).
				WithObjects(rs, pod("a", "50m"), pod("b", "50m"), nodeReady("n", tc.node)).
				WithInterceptorFuncs(arriving(&evicted, applyRecs, clk, func(pod *corev1.Pod) {
					if pod.Name == "a-new" {
						tc.arrives(on("n", pod))
					}
				})).
				Build()

			out := New(c, false, WithClock(clk)).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{EvictLastReady: true})

			switch {
			case tc.wantErr == nil && out.Kind != ResultDone:
				t.Errorf("result = kind %v err %v, want done", out.Kind, out.Err)
			case tc.wantErr != nil && (out.Kind != ResultFailed || !errors.Is(out.Err, tc.wantErr)):
				t.Errorf("result = kind %v err %v, want failed on %q", out.Kind, out.Err, tc.wantErr)
			}
			if !slices.Equal(evicted, tc.wantEvicted) {
				t.Errorf("evicted %v, want %v", evicted, tc.wantEvicted)
			}
		})
	}
}

// terminating is pod on its way out: deleted, not yet gone.
func terminating(pod *corev1.Pod) *corev1.Pod {
	pod.DeletionTimestamp = ptr.To(metav1.Now())
	pod.Finalizers = []string{"k8s-sustain.io/test"}
	return pod
}

// A member short of a pod while one of its own is terminating is being
// rolled, restarted or drained: its controller replaces that pod, so the pass
// holds its evictions without failing. A terminating pod that merely shares
// the member's labels says nothing about the member.
func TestApply_ShortMemberWithATerminatingPod(t *testing.T) {
	bystander := terminating(cpuPod("c", "50m"))
	bystander.OwnerReferences = nil
	for _, tc := range []struct {
		name    string
		leaving *corev1.Pod
		wantErr error
	}{
		{name: "one of its own pods terminating", leaving: terminating(cpuPod("c", "50m"))},
		{name: "a bystander terminating", leaving: bystander, wantErr: errShortOfPods},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := wanting(testMember(), 3)
			var evicted []string
			c := clusterOf(t, m).
				WithObjects(cpuPod("a", "50m"), cpuPod("b", "50m"), tc.leaving).
				WithInterceptorFuncs(replacingEvictions(&evicted, applyRecs)).
				Build()

			out := New(c, false, hourOpts()...).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})

			if len(evicted) != 0 {
				t.Errorf("evicted %v from a member short of a pod", evicted)
			}
			if tc.wantErr != nil {
				if out.Kind != ResultFailed || out.Step != StepPatch || !errors.Is(out.Err, tc.wantErr) {
					t.Errorf("result = kind %v step %q err %v, want failed at %q on %q", out.Kind, out.Step, out.Err, StepPatch, tc.wantErr)
				}
				return
			}
			if want := (PodCounts{Total: 2, Stale: 2}); out.Kind != ResultDone || !out.Counted || out.Pods != want {
				t.Errorf("result = kind %v err %v pods %+v, want done with %+v", out.Kind, out.Err, out.Pods, want)
			}
		})
	}
}

// Only a pod already carrying the recommendation is evidence against it. A
// stale pod that cannot be scheduled is evicted like any other: the new
// numbers may be its fix.
func TestApply_StaleUnschedulablePodIsStillEvicted(t *testing.T) {
	m := wanting(testMember(), 2)
	var evicted []string
	c := clusterOf(t, m).
		WithObjects(unschedulable(cpuPod("a", "50m"), 2*time.Hour), cpuPod("b", "50m")).
		WithInterceptorFuncs(replacingEvictions(&evicted, applyRecs)).
		Build()

	out := New(c, false, hourOpts()...).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})
	if out.Kind != ResultDone {
		t.Fatalf("result = kind %v err %v, want done", out.Kind, out.Err)
	}
	if want := []string{"a", "b"}; !slices.Equal(evicted, want) {
		t.Errorf("evicted %v, want %v", evicted, want)
	}
}

// "z" was crash-looping on its stale resources before the pass: it says
// nothing of the recommendation, so the wait for the replacement of another
// pod neither aborts on it nor is held by it, and it is evicted in its turn.
// What its own replacement and the others' become is judged as for any pod.
func TestApply_CrashLoopingStalePodDoesNotAbortTheWait(t *testing.T) {
	for _, tc := range []struct {
		name string
		// arrives makes a replacement anything but Ready.
		arrives func(*corev1.Pod)
		// wantErr is what each of two passes fails on, nil for done.
		wantErr     [2]error
		wantEvicted []string
	}{
		{
			name: "every replacement is Ready", arrives: func(*corev1.Pod) {},
			wantEvicted: []string{"a", "b", "c", "z"},
		},
		{
			// The second pass has no pod left to evict.
			name: "its own replacement crash-loops too",
			arrives: func(pod *corev1.Pod) {
				if pod.Name == "z-new" {
					crashLooping(notReady(pod))
				}
			},
			wantErr:     [2]error{errCrashLoopBackOff, nil},
			wantEvicted: []string{"a", "b", "c", "z"},
		},
		{
			name: "the replacement of another pod never turns Ready", arrives: pending,
			wantErr:     [2]error{errReplacementNotReady, errNotReady},
			wantEvicted: []string{"a"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, rs, pod := webDeployment(4)
			start := time.Now()
			clk := leapingClock{clocktesting.NewFakeClock(start)}
			var evicted []string
			c := clusterOf(t, m).
				WithObjects(rs, pod("a", "50m"), pod("b", "50m"), pod("c", "50m"), crashLooping(notReady(pod("z", "50m")))).
				WithInterceptorFuncs(arriving(&evicted, applyRecs, clk, tc.arrives)).
				Build()
			p := New(c, false, WithClock(clk), WithReadyTimeout(10*time.Minute), WithReadyPollInterval(time.Minute))

			for pass, wantErr := range tc.wantErr {
				out := p.Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})
				switch {
				case wantErr == nil && out.Kind != ResultDone:
					t.Fatalf("pass %d = kind %v err %v, want done", pass+1, out.Kind, out.Err)
				case wantErr != nil && (out.Kind != ResultFailed || !errors.Is(out.Err, wantErr)):
					t.Fatalf("pass %d = kind %v err %v, want failed on %q", pass+1, out.Kind, out.Err, wantErr)
				}
				if !slices.Equal(evicted, tc.wantEvicted) {
					t.Fatalf("after pass %d evicted %v, want %v", pass+1, evicted, tc.wantEvicted)
				}
			}
			if errors.Is(tc.wantErr[0], errReplacementNotReady) && clk.Since(start) <= 10*time.Minute {
				t.Errorf("the wait lasted %s on the clock, want the whole 10m timeout", clk.Since(start))
			}
		})
	}
}

// The gate holds back evictions and nothing else: a pass with no pod left to
// evict is not failed for what it cannot make worse.
func TestApply_UnhealthyReplacementsWithNothingToEvict(t *testing.T) {
	for _, tc := range []struct {
		name string
		pods []*corev1.Pod
	}{
		{"a crash-looping pod on the recommendation", []*corev1.Pod{crashLooping(cpuPod("a", "200m")), cpuPod("b", "200m")}},
		{"a pod on the recommendation long unschedulable", []*corev1.Pod{unschedulable(cpuPod("a", "200m"), 2*time.Hour), cpuPod("b", "200m")}},
		{"a pod on the recommendation long not Ready", []*corev1.Pod{notReadyFor(cpuPod("a", "200m"), 2*time.Hour), cpuPod("b", "200m")}},
		{"a member short of a pod", []*corev1.Pod{cpuPod("a", "200m")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := wanting(testMember(), 2)
			var evicted []string
			b := clusterOf(t, m).WithInterceptorFuncs(evictionInterceptor(&evicted))
			for _, pod := range tc.pods {
				b = b.WithObjects(pod)
			}

			out := New(b.Build(), false, hourOpts()...).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})
			if out.Kind != ResultDone || len(evicted) != 0 || out.Pods != (PodCounts{Total: len(tc.pods)}) {
				t.Errorf("result = kind %v err %v pods %+v, evicted %v; want done, nothing evicted, every pod counted fresh",
					out.Kind, out.Err, out.Pods, evicted)
			}
		})
	}
}

// In place, the gate holds back the eviction a rejected resize falls back to,
// and only that: a resize creates no replacement, so the pods after the
// refused eviction are still resized.
func TestApply_InPlace_GateHoldsBackFallbackEvictionsNotResizes(t *testing.T) {
	m := wanting(testMember(), 3)
	var acts podActions
	c := interceptor.NewClient(acts.client(t, m.Object,
		crashLooping(cpuPod("a", "200m")), cpuPod("b", "50m"), cpuPod("c", "50m"),
	).(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, inner client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if sub == "resize" && obj.GetName() == "b" {
				return apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), obj.GetName(), nil)
			}
			return inner.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})

	out := New(c, true, testEvictionOpts()...).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})
	if out.Kind != ResultFailed || !errors.Is(out.Err, errCrashLoopBackOff) {
		t.Fatalf("result = kind %v err %v, want the crash-loop halt", out.Kind, out.Err)
	}
	if len(acts.evicted) != 0 {
		t.Errorf("evicted %v while a pod on the recommendation crash-loops", acts.evicted)
	}
	if want := []string{"c"}; !slices.Equal(acts.resized, want) || !slices.Equal(out.Resized, want) {
		t.Errorf("resized %v (result %v), want %v", acts.resized, out.Resized, want)
	}
}
