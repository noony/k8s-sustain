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
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func notReady(pod *corev1.Pod) *corev1.Pod {
	pod.Status.Conditions = nil
	return pod
}

// Every way a pass reaches an eviction, on a Deployment whose one pod is
// Ready: the eviction is withheld unless the Policy lets the last Ready pod
// go, the pod stays stale, and the pass is done, not failed (docs/adr/0013).
func TestApply_LastReadyPodOnEveryWayToAnEviction(t *testing.T) {
	running := cpuResources("100m", "400m")
	stale := func(pod *corev1.Pod) { pod.Spec.Containers[0].Resources = *running }
	staged := func(verdict func(*corev1.Pod)) func(*corev1.Pod) {
		return func(pod *corev1.Pod) {
			verdict(pod)
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Resources: running}}
		}
	}
	invalid := apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), "p", nil)
	for _, tc := range []struct {
		name         string
		inPlace      bool
		rejectResize bool
		arrange      func(*corev1.Pod)
	}{
		{name: "stale on a cluster without in-place resize", arrange: stale},
		{name: "a resize the API server rejects as invalid", inPlace: true, rejectResize: true, arrange: stale},
		{name: "an infeasible resize", inPlace: true, arrange: staged(func(pod *corev1.Pod) {
			pendingSince(pod, corev1.PodReasonInfeasible, stagedNow)
		})},
		{name: "an errored resize", inPlace: true, arrange: staged(func(pod *corev1.Pod) { errored(pod) })},
		{name: "an increase deferred past its deadline", inPlace: true, arrange: staged(func(pod *corev1.Pod) {
			pendingSince(pod, corev1.PodReasonDeferred, stagedNow.Add(-2*deferredTimeout))
		})},
	} {
		for _, evict := range []bool{false, true} {
			name := tc.name + ", kept"
			if evict {
				name = tc.name + ", evicted"
			}
			t.Run(name, func(t *testing.T) {
				m, pod, objs := stagedFixture(t, "Deployment")
				tc.arrange(pod)
				var acts podActions
				c := acts.client(t, objs...)
				if tc.rejectResize {
					c = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
						SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
							return invalid
						},
					})
				}
				p := New(c, tc.inPlace, WithClock(clocktesting.NewFakeClock(stagedNow)), WithResizeDeferredTimeout(deferredTimeout))

				out := p.Apply(context.Background(), m, Recommendation{AllNodes: stagedRecs}, ApplySettings{EvictLastReady: evict})

				if out.Kind != ResultDone {
					t.Fatalf("result = kind %v err %v, want done", out.Kind, out.Err)
				}
				wantEvicted, wantKept, wantStale := []string(nil), []string{"p"}, 1
				if evict {
					wantEvicted, wantKept, wantStale = []string{"p"}, nil, 0
				}
				if !slices.Equal(acts.evicted, wantEvicted) || !slices.Equal(out.Evicted, wantEvicted) {
					t.Errorf("evicted %v (result %v), want %v", acts.evicted, out.Evicted, wantEvicted)
				}
				if !slices.Equal(out.KeptLastReady, wantKept) {
					t.Errorf("kept as the last Ready pod = %v, want %v", out.KeptLastReady, wantKept)
				}
				if want := (PodCounts{Total: 1, Stale: wantStale}); out.Pods != want {
					t.Errorf("counts = %+v, want %+v", out.Pods, want)
				}
			})
		}
	}
}

// A pod that is not Ready serves nothing: it is evicted whatever the Policy
// says of the last Ready pod.
func TestApply_PodThatIsNotReadyIsAlwaysEvicted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		inPlace bool
		pod     func(*corev1.Pod) *corev1.Pod
	}{
		{name: "Running, not Ready", pod: notReady},
		{name: "Pending", pod: func(pod *corev1.Pod) *corev1.Pod {
			pod.Status.Phase = corev1.PodPending
			return notReady(pod)
		}},
		{name: "Pending on a cluster with in-place resize", inPlace: true, pod: func(pod *corev1.Pod) *corev1.Pod {
			pod.Status.Phase = corev1.PodPending
			return notReady(pod)
		}},
		{name: "crash-looping", pod: func(pod *corev1.Pod) *corev1.Pod { return crashLooping(notReady(pod)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, rs, pod := webDeployment(1)
			var acts podActions
			c := acts.client(t, m.Object, rs, tc.pod(pod("p", "50m")))

			out := New(c, tc.inPlace, testEvictionOpts()...).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})

			if want := []string{"p"}; out.Kind != ResultDone || !slices.Equal(acts.evicted, want) || len(out.KeptLastReady) != 0 {
				t.Errorf("result = kind %v err %v, evicted %v, kept %v; want done with %v evicted", out.Kind, out.Err, acts.evicted, out.KeptLastReady, want)
			}
		})
	}
}

// What makes "a" the last Ready pod of its member: only a live, Ready pod the
// member owns stands in for it, read when "a" is about to be evicted and not
// when the pass listed its pods. Every evicted pod is replaced by a Ready one.
func TestApply_WhatStandsInForTheLastReadyPod(t *testing.T) {
	bystander := cpuPod("b", "200m")
	bystander.OwnerReferences = nil
	for _, tc := range []struct {
		name        string
		peer        *corev1.Pod
		wantEvicted []string
		wantKept    []string
		wantPods    PodCounts
	}{
		{
			name: "another Ready pod", peer: cpuPod("b", "50m"),
			wantEvicted: []string{"a", "b"}, wantPods: PodCounts{Total: 2},
		},
		{
			name: "a Ready pod on its way out", peer: terminating(cpuPod("b", "200m")),
			wantKept: []string{"a"}, wantPods: PodCounts{Total: 1, Stale: 1},
		},
		{
			name: "a Ready pod of another workload under the same labels", peer: bystander,
			wantKept: []string{"a"}, wantPods: PodCounts{Total: 1, Stale: 1},
		},
		{
			name: "a pod on the Recommendation that is not Ready", peer: notReady(cpuPod("b", "200m")),
			wantKept: []string{"a"}, wantPods: PodCounts{Total: 2, Stale: 1},
		},
		{
			// "b" is evicted first, and its replacement is Ready by the time
			// the pass asks again for "a".
			name: "a stale pod that is not Ready", peer: notReady(cpuPod("b", "50m")),
			wantEvicted: []string{"b", "a"}, wantPods: PodCounts{Total: 2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var evicted []string
			c := clusterOf(t, testMember()).
				WithObjects(cpuPod("a", "50m"), tc.peer).
				WithInterceptorFuncs(replacingEvictions(&evicted, applyRecs)).
				Build()

			out := New(c, false, testEvictionOpts()...).Apply(context.Background(), testMember(), Recommendation{AllNodes: applyRecs}, ApplySettings{})

			if out.Kind != ResultDone {
				t.Fatalf("result = kind %v err %v, want done", out.Kind, out.Err)
			}
			if !slices.Equal(evicted, tc.wantEvicted) || !slices.Equal(out.Evicted, tc.wantEvicted) {
				t.Errorf("evicted %v (result %v), want %v", evicted, out.Evicted, tc.wantEvicted)
			}
			if !slices.Equal(out.KeptLastReady, tc.wantKept) {
				t.Errorf("kept as the last Ready pod = %v, want %v", out.KeptLastReady, tc.wantKept)
			}
			if out.Pods != tc.wantPods {
				t.Errorf("counts = %+v, want %+v", out.Pods, tc.wantPods)
			}
		})
	}
}

// Three pods, one of them Ready: it is kept while the two others are evicted
// in turn, and evicted in the same pass once their replacements are Ready.
// "c" turns Ready while the replacement of "b" is awaited: that wait holds on
// any pod of the member that is not Ready.
func TestApply_LastReadyPodIsEvictedOnceTheOthersAreReplaced(t *testing.T) {
	m, rs, pod := webDeployment(3)
	var evicted []string
	replacing := replacingEvictions(&evicted, applyRecs)
	c := clusterOf(t, m).
		WithObjects(rs, pod("a", "50m"), notReady(pod("b", "50m")), notReady(pod("c", "50m"))).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj, subObj client.Object, opts ...client.SubResourceCreateOption) error {
				if sub == "eviction" && obj.GetName() == "b" {
					var other corev1.Pod
					if err := inner.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: "c"}, &other); err != nil {
						return err
					}
					other.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
					if err := inner.Status().Update(ctx, &other); err != nil {
						return err
					}
				}
				return replacing.SubResourceCreate(ctx, inner, sub, obj, subObj, opts...)
			},
		}).
		Build()

	out := New(c, false, testEvictionOpts()...).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})

	if out.Kind != ResultDone {
		t.Fatalf("result = kind %v err %v, want done", out.Kind, out.Err)
	}
	if want := []string{"b", "c", "a"}; !slices.Equal(evicted, want) || !slices.Equal(out.Evicted, want) {
		t.Errorf("evicted %v (result %v), want %v", evicted, out.Evicted, want)
	}
	if len(out.KeptLastReady) != 0 {
		t.Errorf("kept %v as the last Ready pod after its eviction", out.KeptLastReady)
	}
	if want := (PodCounts{Total: 3}); out.Pods != want {
		t.Errorf("counts = %+v, want %+v", out.Pods, want)
	}
}

// A replacement that never turns Ready stands in for nothing: the pod kept as
// the last Ready one stays, and the pass fails on the replacement alone.
func TestApply_LastReadyPodStaysWhileTheReplacementIsNotReady(t *testing.T) {
	m, rs, pod := webDeployment(2)
	var evicted []string
	c := clusterOf(t, m).
		WithObjects(rs, pod("a", "50m"), notReady(pod("b", "50m"))).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub != "eviction" {
					return nil
				}
				evicted = append(evicted, obj.GetName())
				if err := inner.Delete(ctx, obj); err != nil {
					return err
				}
				replacement := pod(obj.GetName()+"-new", "200m")
				replacement.Status = corev1.PodStatus{Phase: corev1.PodPending}
				return inner.Create(ctx, replacement)
			},
		}).
		Build()

	out := New(c, false, shortWaitOpts()...).Apply(context.Background(), m, Recommendation{AllNodes: applyRecs}, ApplySettings{})

	if out.Kind != ResultFailed || !errors.Is(out.Err, errReplacementNotReady) {
		t.Fatalf("result = kind %v err %v, want failed on a replacement not Ready", out.Kind, out.Err)
	}
	if want := []string{"b"}; !slices.Equal(evicted, want) {
		t.Errorf("evicted %v, want %v", evicted, want)
	}
	if want := []string{"a"}; !slices.Equal(out.KeptLastReady, want) {
		t.Errorf("kept as the last Ready pod = %v, want %v", out.KeptLastReady, want)
	}
}

// A pod kept as the last Ready one is asked again as the wait for the others'
// replacements left it, not as the pass read it when it kept it: meanwhile
// the kubelet may have enacted the deferred resize it was to be evicted for,
// or the pod may be gone.
func TestApply_LastReadyPodIsAskedAgainAsTheWaitLeftIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		// during is what happens to "a", the pod kept, while the pass waits
		// for the replacement of "b".
		during      func(ctx context.Context, c client.Client, m Member, kept *corev1.Pod) error
		wantEvicted []string
		want        PodCounts
	}{
		{
			name: "the kubelet enacts its resize",
			during: func(ctx context.Context, c client.Client, _ Member, kept *corev1.Pod) error {
				kept.Status.Conditions = slices.DeleteFunc(kept.Status.Conditions, func(cond corev1.PodCondition) bool {
					return cond.Type == corev1.PodResizePending
				})
				kept.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Resources: cpuResources("200m", "400m")}}
				return c.Status().Update(ctx, kept)
			},
			wantEvicted: []string{"b"},
			want:        PodCounts{Total: 2},
		},
		{
			name:        "its resize is still deferred",
			during:      func(context.Context, client.Client, Member, *corev1.Pod) error { return nil },
			wantEvicted: []string{"b", "a"},
			want:        PodCounts{Total: 2},
		},
		{
			name: "a scale-down removes it",
			during: func(ctx context.Context, c client.Client, m Member, kept *corev1.Pod) error {
				var deploy appsv1.Deployment
				if err := c.Get(ctx, client.ObjectKeyFromObject(m.Object), &deploy); err != nil {
					return err
				}
				wanting(Member{Object: &deploy}, 1)
				return errors.Join(c.Update(ctx, &deploy), c.Delete(ctx, kept))
			},
			wantEvicted: []string{"b"},
			want:        PodCounts{Total: 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, rs, newPod := webDeployment(2)
			overdue := func(pod *corev1.Pod) *corev1.Pod {
				pendingSince(pod, corev1.PodReasonDeferred, stagedNow.Add(-2*deferredTimeout))
				pod.Spec.Containers[0].Resources = *cpuResources("200m", "400m")
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Resources: cpuResources("100m", "400m")}}
				return pod
			}
			var evicted []string
			replacing := replacingEvictions(&evicted, stagedRecs)
			c := clusterOf(t, m).
				WithObjects(rs, overdue(newPod("a", "200m")), overdue(notReady(newPod("b", "200m")))).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj, subObj client.Object, opts ...client.SubResourceCreateOption) error {
						if err := replacing.SubResourceCreate(ctx, inner, sub, obj, subObj, opts...); err != nil || len(evicted) != 1 {
							return err
						}
						var kept corev1.Pod
						if err := inner.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: "a"}, &kept); err != nil {
							return err
						}
						return tc.during(ctx, inner, m, &kept)
					},
				}).
				Build()
			p := New(c, true, WithClock(clocktesting.NewFakeClock(stagedNow)), WithResizeDeferredTimeout(deferredTimeout))

			out := p.Apply(context.Background(), m, Recommendation{AllNodes: stagedRecs}, ApplySettings{})

			if out.Kind != ResultDone {
				t.Fatalf("result = kind %v err %v, want done", out.Kind, out.Err)
			}
			if !slices.Equal(evicted, tc.wantEvicted) || !slices.Equal(out.Evicted, tc.wantEvicted) {
				t.Errorf("evicted %v (result %v), want %v", evicted, out.Evicted, tc.wantEvicted)
			}
			if len(out.KeptLastReady) != 0 {
				t.Errorf("kept %v as the last Ready pod, want none", out.KeptLastReady)
			}
			if out.Pods != tc.want {
				t.Errorf("counts = %+v, want %+v", out.Pods, tc.want)
			}
		})
	}
}

// The pods are listed again before an eviction. A pass that cannot list them
// does not know what the eviction would leave Ready: it evicts nothing and
// fails.
func TestApply_LastReadyPodUnknownEvictsNothing(t *testing.T) {
	unavailable := apierrors.NewServiceUnavailable("apiserver unavailable")
	podLists := 0
	var evicted []string
	c := clusterOf(t, testMember()).
		WithObjects(cpuPod("a", "50m"), cpuPod("b", "50m")).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceCreate: evictionInterceptor(&evicted).SubResourceCreate,
			List: func(ctx context.Context, inner client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.PodList); ok {
					if podLists++; podLists > 1 {
						return unavailable
					}
				}
				return inner.List(ctx, list, opts...)
			},
		}).
		Build()

	out := New(c, false, testEvictionOpts()...).Apply(context.Background(), testMember(), Recommendation{AllNodes: applyRecs}, ApplySettings{})

	if out.Kind != ResultFailed || out.Step != StepPatch || !errors.Is(out.Err, unavailable) {
		t.Errorf("result = kind %v step %q err %v, want failed at %q on the list", out.Kind, out.Step, out.Err, StepPatch)
	}
	if len(evicted) != 0 {
		t.Errorf("evicted %v without knowing which pods are Ready", evicted)
	}
}

// Letting the last Ready pod go reads no more pods than the pass listed.
func TestApply_EvictingTheLastReadyPodListsNoPodsForIt(t *testing.T) {
	podLists := 0
	var evicted []string
	c := clusterOf(t, testMember()).
		WithObjects(cpuPod("a", "50m")).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, obj client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evicted = append(evicted, obj.GetName())
				}
				return apierrors.NewTooManyRequests("a PodDisruptionBudget blocks the eviction", 0)
			},
			List: func(ctx context.Context, inner client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.PodList); ok {
					podLists++
				}
				return inner.List(ctx, list, opts...)
			},
		}).
		Build()

	out := New(c, false, WithReadyPollInterval(time.Millisecond)).Apply(context.Background(), testMember(), Recommendation{AllNodes: applyRecs}, ApplySettings{EvictLastReady: true})

	if want := []string{"a"}; out.Kind != ResultDone || !slices.Equal(evicted, want) {
		t.Fatalf("result = kind %v err %v, asked to evict %v; want done, %v asked", out.Kind, out.Err, evicted, want)
	}
	if podLists != 1 {
		t.Errorf("listed the member's pods %d times, want once", podLists)
	}
}
