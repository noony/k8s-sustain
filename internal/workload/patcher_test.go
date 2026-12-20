package workload

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// testEvictionOpts returns Patcher options that keep tests fast: tight poll
// interval and short timeout so waitForReplacement either returns at the next
// poll (replacement up) or surfaces an obvious test bug rather than hanging.
func testEvictionOpts() []Option {
	return []Option{
		WithReadyPollInterval(5 * time.Millisecond),
		WithReadyTimeout(500 * time.Millisecond),
	}
}

// evictionInterceptor returns an interceptor.Funcs that mimics apiserver
// behavior: when an Eviction subresource is created, the pod is deleted from
// the fake client's live store via the inner client. evictedNames receives
// the name of every evicted pod in order.
func evictionInterceptor(evictedNames *[]string) interceptor.Funcs {
	return interceptor.Funcs{
		SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
			if sub != "eviction" {
				return nil
			}
			*evictedNames = append(*evictedNames, obj.GetName())
			return inner.Delete(ctx, obj)
		},
	}
}

// replaceEvicted deletes an evicted pod and creates its replacement under
// name and uid, Ready and carrying recs: what the member's controller and the
// webhook do between them for a healthy member.
func replaceEvicted(ctx context.Context, c client.Client, evicted client.Object, name string, uid types.UID, recs map[string]ContainerRecommendation) error {
	var live corev1.Pod
	if err := c.Get(ctx, client.ObjectKeyFromObject(evicted), &live); err != nil {
		return err
	}
	if err := c.Delete(ctx, &live); err != nil {
		return err
	}
	replacement := live.DeepCopy()
	replacement.ResourceVersion = ""
	replacement.Name, replacement.UID = name, uid
	applyRecsToPodSpec(&replacement.Spec, recs)
	replacement.Status = corev1.PodStatus{
		Phase:      corev1.PodRunning,
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
	}
	return c.Create(ctx, replacement)
}

// replacingEvictions is evictionInterceptor for a healthy member: every
// evicted pod is replaced at once, as replaceEvicted does, by "<name>-new".
func replacingEvictions(evictedNames *[]string, recs map[string]ContainerRecommendation) interceptor.Funcs {
	return interceptor.Funcs{
		SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
			if sub != "eviction" {
				return nil
			}
			*evictedNames = append(*evictedNames, obj.GetName())
			return replaceEvicted(ctx, inner, obj, obj.GetName()+"-new", obj.GetUID()+"-new", recs)
		},
	}
}

func qtyp(s string) *resource.Quantity { q := resource.MustParse(s); return &q }

// A pod counts stale when a request differs from the Recommendation by more
// than the Policy tolerates, in a regular or a sidecar container. A classic init
// container has already exited, and a change to limits alone waits for the
// pod's replacement: neither is drift.
func TestApply_StaleCount(t *testing.T) {
	cpu := func(request, limit string) corev1.ResourceRequirements {
		r := corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(request)}}
		if limit != "" {
			r.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(limit)}
		}
		return r
	}
	sidecar := ptr.To(corev1.ContainerRestartPolicyAlways)
	for _, tc := range []struct {
		name      string
		app       corev1.ResourceRequirements
		init      []corev1.Container
		recs      map[string]ContainerRecommendation
		wantStale int
	}{
		{name: "a changed request", app: cpu("100m", ""), recs: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}, wantStale: 1},
		{name: "a matching request", app: cpu("200m", ""), recs: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}},
		{
			name: "a sidecar's changed request", app: cpu("200m", ""),
			init: []corev1.Container{{Name: "sidecar", RestartPolicy: sidecar, Resources: cpu("50m", "")}},
			recs: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}, "sidecar": {CPURequest: qtyp("100m")}}, wantStale: 1,
		},
		{
			name: "a classic init container's changed request", app: cpu("200m", ""),
			init: []corev1.Container{{Name: "migrate", Resources: cpu("50m", "")}},
			recs: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}, "migrate": {CPURequest: qtyp("100m")}},
		},
		{name: "a changed limit alone", app: cpu("100m", "200m"), recs: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("100m"), CPULimit: qtyp("400m")}}},
		{name: "a removed limit alone", app: cpu("100m", "500m"), recs: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("100m"), RemoveCPULimit: true}}},
		{name: "a request the tolerance withholds", app: cpu("200m", ""), recs: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("195m")}}},
		{
			name: "a limit raised with its rising request", app: cpu("100m", "200m"),
			recs: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("300m"), CPULimit: qtyp("300m")}}, wantStale: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := runningPod("p", nil)
			pod.Spec.Containers[0].Resources = tc.app
			pod.Spec.InitContainers = tc.init
			c, _ := countsTestClient(t, pod)
			out := New(c, true).Apply(context.Background(), declaring(testMember(), pod), tc.recs, ApplySettings{DryRun: true, Tolerance: tol5})
			if out.Pods != (PodCounts{Total: 1, Stale: tc.wantStale}) {
				t.Errorf("counts = %+v, want {1 %d}", out.Pods, tc.wantStale)
			}
		})
	}
}

func testSelector() *metav1.LabelSelector {
	return &metav1.LabelSelector{MatchLabels: map[string]string{"app": "test"}}
}

// testMember is the DaemonSet every runningPod belongs to. DaemonSet pods carry
// a direct controller ownerRef, so ownership needs no ReplicaSet read. Its
// status reports no node to run on, so it wants no pod: a pass never finds it
// short of one and waits for no replacement to be created. Tests of what a
// pass does about replacements give it a count with wanting.
func testMember() Member {
	return Member{Kind: "DaemonSet", Object: &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test", UID: "test-uid"},
		Spec:       appsv1.DaemonSetSpec{Selector: testSelector()},
	}, Containers: appContainers}
}

// clusterOf starts a fake cluster holding m's object, which a pass that may
// evict reads again for the pods m wants.
func clusterOf(t *testing.T, m Member) *fake.ClientBuilder {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(m.Object)
}

// declaring is m declaring the containers pod runs.
func declaring(m Member, pod *corev1.Pod) Member {
	m.Containers, m.InitContainers = pod.Spec.Containers, pod.Spec.InitContainers
	return m
}

// runningPod is a small builder for pods of testMember. The pod is Running and
// has PodReady=True so the eviction loop's post-eviction wait sees the workload
// as quiescent — overriding the Conditions in a specific test lets it simulate
// a Pending replacement or a NotReady peer.
func runningPod(name string, requests corev1.ResourceList) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      name,
			UID:       types.UID("uid-" + name),
			Labels:    map[string]string{"app": "test"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "DaemonSet", Name: "test", UID: "test-uid", Controller: ptr.To(true),
			}},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:      "app",
				Resources: corev1.ResourceRequirements{Requests: requests},
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}},
		},
	}
}

func jobMember() Member {
	return Member{Kind: "Job", Object: &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "batch", UID: "batch-uid"},
	}, Containers: appContainers}
}

// jobPod is a runningPod of the Job jobMember names instead of testMember.
func jobPod(name string, requests corev1.ResourceList) *corev1.Pod {
	p := runningPod(name, requests)
	p.Labels[batchv1.JobNameLabel] = "batch"
	p.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "batch/v1", Kind: "Job", Name: "batch", UID: "batch-uid", Controller: ptr.To(true),
	}}
	return p
}

// On a non-in-place cluster stale pods are evicted; pods already at target are
// left alone.
func TestApply_Eviction_HappyPath(t *testing.T) {
	stale := runningPod("stale", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})
	fresh := runningPod("fresh", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")})

	var evicted []string
	c := clusterOf(t, testMember()).
		WithObjects(stale, fresh).
		WithInterceptorFuncs(evictionInterceptor(&evicted)).
		Build()

	p := New(c, false /* not in-place */, testEvictionOpts()...)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(evicted) != 1 || evicted[0] != "stale" {
		t.Errorf("expected only 'stale' evicted, got %v", evicted)
	}
}

// The returned count drives the caller's ResourcesUpdated event: it must only
// count pods actually resized or evicted, never pods already at target.
func TestApply_ReturnsChangedCount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		inPlace bool
	}{
		{"eviction", false},
		{"inPlace", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stale := runningPod("stale", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})
			fresh := runningPod("fresh", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")})

			var evicted []string
			c := clusterOf(t, testMember()).
				WithObjects(stale, fresh).
				WithInterceptorFuncs(evictionInterceptor(&evicted)).
				Build()

			p := New(c, tc.inPlace, testEvictionOpts()...)
			recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

			out := p.Apply(context.Background(), testMember(), recs, ApplySettings{})
			if out.Err != nil {
				t.Fatalf("Apply: %v", out.Err)
			}
			if out.Changed() != 1 {
				t.Errorf("changed count = %d, want 1 (only the stale pod)", out.Changed())
			}
		})
	}
}

// Terminating and terminal pods are skipped, but Pending ones stay eligible: a
// pod stuck Pending on an oversized request is exactly what the webhook should
// re-inject a smaller recommendation for.
func TestApply_SkipsTerminatingAndTerminal(t *testing.T) {
	terminating := runningPod("terminating", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	finalizers := []string{"x"}
	terminating.Finalizers = finalizers

	succeeded := runningPod("succeeded", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})
	succeeded.Status.Phase = corev1.PodSucceeded

	failed := runningPod("failed", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})
	failed.Status.Phase = corev1.PodFailed

	pending := runningPod("pending", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})
	pending.Status.Phase = corev1.PodPending

	var evicted []string
	c := clusterOf(t, testMember()).
		WithObjects(terminating, succeeded, failed, pending).
		WithInterceptorFuncs(evictionInterceptor(&evicted)).
		Build()

	p := New(c, false, testEvictionOpts()...)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(evicted) != 1 || evicted[0] != "pending" {
		t.Errorf("expected only the Pending pod to be evicted, got %v", evicted)
	}
}

// A 429 from the Eviction API (PDB blocking) is a no-op, not an error, so the
// next reconcile retries.
func TestApply_Eviction_PDBBlocked_ReturnsNil(t *testing.T) {
	stale := runningPod("stale", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})

	c := clusterOf(t, testMember()).
		WithObjects(stale).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					return apierrors.NewTooManyRequests("PDB blocks eviction", 0)
				}
				return nil
			},
		}).
		Build()

	p := New(c, false)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Errorf("expected nil on PDB block, got %v", err)
	}
}

func TestApply_Eviction_NotFound_ReturnsNil(t *testing.T) {
	stale := runningPod("stale", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})

	c := clusterOf(t, testMember()).
		WithObjects(stale).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					return apierrors.NewNotFound(corev1.Resource("pods"), "stale")
				}
				return nil
			},
		}).
		Build()

	p := New(c, false)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Errorf("expected nil on NotFound, got %v", err)
	}
}

func TestApply_InPlace_HappyPath(t *testing.T) {
	stale := runningPod("stale", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})

	var resizeCalled, evictionCalled bool
	c := clusterOf(t, testMember()).
		WithObjects(stale).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resizeCalled = true
					return nil
				}
				return nil
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evictionCalled = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true /* in-place */)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !resizeCalled {
		t.Error("expected /resize subresource patch to be called")
	}
	if evictionCalled {
		t.Error("did not expect eviction in happy path")
	}
}

// withResizePendingCondition stamps the PodResizePending condition (k8s ≥
// 1.33) on a pod.
func withResizePendingCondition(pod *corev1.Pod, reason string) *corev1.Pod {
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
		Type:   corev1.PodResizePending,
		Status: corev1.ConditionTrue,
		Reason: reason,
	})
	return pod
}

// withResizeErrorCondition stamps the PodResizeInProgress condition with
// reason Error — the kubelet's report (≥ 1.34) that actuating an accepted
// resize failed.
func withResizeErrorCondition(pod *corev1.Pod) *corev1.Pod {
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
		Type:   corev1.PodResizeInProgress,
		Status: corev1.ConditionTrue,
		Reason: corev1.PodReasonError,
	})
	return pod
}

// An Infeasible verdict on a spec that already carries the target means the
// apiserver accepted the resize but it cannot land on the node. The pod is
// evicted even though the spec looks fresh — the spec lies about what is
// actually allocated.
func TestApply_InPlace_InfeasibleConditionFallsBackToEviction(t *testing.T) {
	stale := withResizePendingCondition(
		runningPod("stale", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")}),
		corev1.PodReasonInfeasible,
	)

	var resizeCalled bool
	var evicted []string
	c := clusterOf(t, testMember()).
		WithObjects(stale).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resizeCalled = true
				}
				return nil
			},
			SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evicted = append(evicted, obj.GetName())
					return inner.Delete(ctx, obj)
				}
				return nil
			},
		}).
		Build()

	p := New(c, true, testEvictionOpts()...)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if resizeCalled {
		t.Error("did not expect /resize when PodResizePending=Infeasible and spec is at target")
	}
	if len(evicted) != 1 || evicted[0] != "stale" {
		t.Errorf("expected eviction of 'stale', got %v", evicted)
	}
}

// The kubelet does not retry an errored resize on its own, so without this
// eviction the pod runs on its old allocation forever while the spec claims the
// target.
func TestApply_InPlace_ErroredResizeFallsBackToEviction(t *testing.T) {
	stale := withResizeErrorCondition(
		runningPod("stale", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")}),
	)

	var resizeCalled bool
	var evicted []string
	c := clusterOf(t, testMember()).
		WithObjects(stale).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resizeCalled = true
				}
				return nil
			},
			SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evicted = append(evicted, obj.GetName())
					return inner.Delete(ctx, obj)
				}
				return nil
			},
		}).
		Build()

	p := New(c, true, testEvictionOpts()...)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if resizeCalled {
		t.Error("did not expect /resize when the staged resize already errored")
	}
	if len(evicted) != 1 || evicted[0] != "stale" {
		t.Errorf("expected eviction of 'stale', got %v", evicted)
	}
}

// An Infeasible verdict for an OLD target must not block a NEW recommendation:
// the kubelet re-evaluates a resubmitted resize, and a lower request may fit.
func TestApply_InPlace_InfeasibleWithNewTargetRetriesResize(t *testing.T) {
	// Spec carries 400m (the old, infeasible target); the new recommendation
	// is 200m, which the node may well be able to satisfy.
	stale := withResizePendingCondition(
		runningPod("stale", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("400m")}),
		corev1.PodReasonInfeasible,
	)

	var resizeCalled, evictionCalled bool
	c := clusterOf(t, testMember()).
		WithObjects(stale).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resizeCalled = true
				}
				return nil
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evictionCalled = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true, testEvictionOpts()...)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !resizeCalled {
		t.Error("expected /resize with the NEW target despite stale Infeasible verdict")
	}
	if evictionCalled {
		t.Error("did not expect eviction when a new, untried target exists")
	}
}

// NotFound from /resize means the pod went away between List and patch: no
// direct pod patch, no eviction, no error.
func TestApply_InPlace_ResizeNotFoundSkips(t *testing.T) {
	stale := runningPod("stale", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})

	var resizeCalled, podPatchCalled, evictionCalled bool
	c := clusterOf(t, testMember()).
		WithObjects(stale).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resizeCalled = true
					return apierrors.NewNotFound(corev1.Resource("pods"), "stale")
				}
				return nil
			},
			Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
				podPatchCalled = true
				return nil
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evictionCalled = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !resizeCalled {
		t.Error("expected /resize attempt")
	}
	if podPatchCalled {
		t.Error("did not expect a direct pod patch — that fallback was removed with pre-1.33 support")
	}
	if evictionCalled {
		t.Error("did not expect eviction when the pod is gone")
	}
}

// If /resize exists, InPlacePodVerticalScaling is on by definition, so Invalid
// means THIS resize is invalid for THIS pod (QoS class change, memory-limit
// decrease under a NotRequired policy). The pod is evicted, but in-place mode
// must stay enabled: every other pod still gets its own /resize try.
func TestApply_InPlace_ResizeInvalidFallsBackToEviction(t *testing.T) {
	stale1 := runningPod("stale1", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})
	stale2 := runningPod("stale2", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})

	var resizeCalls int
	var evicted []string
	c := clusterOf(t, testMember()).
		WithObjects(stale1, stale2).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resizeCalls++
					return apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), "stale", nil)
				}
				return nil
			},
			Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
				// A direct pod patch must never be attempted; resizes go
				// through the /resize subresource only.
				return apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), "stale", nil)
			},
			SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evicted = append(evicted, obj.GetName())
					return inner.Delete(ctx, obj)
				}
				return nil
			},
		}).
		Build()

	p := New(c, true, testEvictionOpts()...)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(evicted) != 2 {
		t.Errorf("expected both pods to be evicted after IsInvalid; got %v", evicted)
	}
	// Invalid on /resize is a per-pod verdict: the second pod must get its
	// own /resize attempt rather than being demoted to eviction up front.
	if resizeCalls != 2 {
		t.Errorf("expected 2 /resize calls (per-pod Invalid must not disable in-place), got %d", resizeCalls)
	}
	if !p.InPlace() {
		t.Error("per-pod Invalid on /resize must NOT flip p.inPlace off")
	}
}

// A sidecar resize failure (older cluster, gate disabled for sidecars) must not
// fail the reconcile: regular containers are still patched in place.
func TestApply_InPlace_SidecarResizeRejected_BestEffort(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	stale := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "stale-with-sidecar",
			Labels:    map[string]string{"app": "test"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "DaemonSet", Name: "test", UID: "test-uid", Controller: ptr.To(true),
			}},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "app",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")},
				},
			}},
			InitContainers: []corev1.Container{{
				Name:          "sidecar",
				RestartPolicy: &always,
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m")},
				},
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	var regularResizeOK, sidecarResizeAttempted, evicted bool
	var firstPatchBody string
	resizeCalls := 0
	c := clusterOf(t, testMember()).
		WithObjects(stale).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub != "resize" {
					return nil
				}
				resizeCalls++
				switch resizeCalls {
				case 1:
					// First call = regular containers. Succeed, and capture the
					// patch body so the test can assert the sidecar changes did
					// not leak into it (they must stay in the second, isolated
					// call — otherwise a cluster rejecting sidecar resize would
					// 422 the regular-container patch too).
					regularResizeOK = true
					if data, err := patch.Data(obj); err == nil {
						firstPatchBody = string(data)
					}
					return nil
				default:
					// Second call = sidecars. Older clusters reject this.
					sidecarResizeAttempted = true
					return apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), stale.Name, nil)
				}
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evicted = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true)
	recs := map[string]ContainerRecommendation{
		"app":     {CPURequest: qtyp("200m")},
		"sidecar": {CPURequest: qtyp("100m")},
	}

	res := p.Apply(context.Background(), declaring(testMember(), stale), recs, ApplySettings{})
	if res.Err != nil {
		t.Fatalf("sidecar rejection should be best-effort, got: %v", res.Err)
	}
	if !slices.Equal(res.Containers, []string{"app"}) {
		t.Errorf("changed containers = %v, want only the regular container the resize changed", res.Containers)
	}
	if !regularResizeOK {
		t.Error("regular-container /resize should have succeeded")
	}
	if !sidecarResizeAttempted {
		t.Error("sidecar /resize should have been attempted")
	}
	if evicted {
		t.Error("sidecar rejection should NOT cascade to eviction of the whole pod")
	}
	if firstPatchBody == "" || strings.Contains(firstPatchBody, "initContainers") {
		t.Errorf("regular-container /resize patch must not carry initContainer changes, got body: %q", firstPatchBody)
	}
}

// A deferred resize on a spec already at target is left alone: the kubelet
// applies it when conditions allow.
func TestApply_InPlace_DeferredIsNoOp(t *testing.T) {
	// Spec already at the recommended 200m: the resize was accepted but the
	// kubelet is waiting for room to apply it.
	stale := withResizePendingCondition(
		runningPod("stale", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")}),
		corev1.PodReasonDeferred,
	)

	var resizeCalled, evictionCalled bool
	c := clusterOf(t, testMember()).
		WithObjects(stale).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resizeCalled = true
				}
				return nil
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evictionCalled = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if resizeCalled || evictionCalled {
		t.Errorf("expected no-op when resize Deferred (resize=%v, eviction=%v)", resizeCalled, evictionCalled)
	}
}

// A Deferred verdict for an OLD target must not block a NEW recommendation: the
// kubelet re-evaluates the deferred resize against the new values.
func TestApply_InPlace_DeferredWithNewTargetPatches(t *testing.T) {
	stale := withResizePendingCondition(
		runningPod("stale", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("400m")}),
		corev1.PodReasonDeferred,
	)

	var resizeCalled, evictionCalled bool
	c := clusterOf(t, testMember()).
		WithObjects(stale).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resizeCalled = true
				}
				return nil
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evictionCalled = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !resizeCalled {
		t.Error("expected /resize with the NEW target despite Deferred verdict on the old one")
	}
	if evictionCalled {
		t.Error("did not expect eviction for a Deferred resize")
	}
}

// Inject writes only what changes, so a pod already at target must submit no
// patch at all rather than an empty one every cycle.
func TestApply_InPlace_AlreadyAtTarget_NoPatch(t *testing.T) {
	fresh := runningPod("fresh", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")})

	var resizeCalled, podPatchCalled, evictionCalled bool
	c := clusterOf(t, testMember()).
		WithObjects(fresh).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resizeCalled = true
				}
				return nil
			},
			Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
				podPatchCalled = true
				return nil
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evictionCalled = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if resizeCalled || podPatchCalled || evictionCalled {
		t.Errorf("expected zero patches for pod already at target (resize=%v, patch=%v, eviction=%v)",
			resizeCalled, podPatchCalled, evictionCalled)
	}
}

// A pod deleted between List and patch is a no-op: NotFound must not surface as
// a reconcile error, trigger an eviction, or disable in-place mode.
func TestApply_InPlace_PodGoneDuringResize_NoError(t *testing.T) {
	stale := runningPod("stale", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})

	var evictionCalled bool
	c := clusterOf(t, testMember()).
		WithObjects(stale).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					return apierrors.NewNotFound(corev1.Resource("pods"), "stale")
				}
				return nil
			},
			Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
				return apierrors.NewNotFound(corev1.Resource("pods"), "stale")
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evictionCalled = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("expected NotFound on a vanished pod to be a no-op, got: %v", err)
	}
	if evictionCalled {
		t.Error("did not expect eviction for a pod that no longer exists")
	}
	if !p.InPlace() {
		t.Error("NotFound must not disable in-place mode")
	}
}

func TestApply_InPlaceOnly_HappyPath(t *testing.T) {
	stale := jobPod("stale", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})

	var resizeCalled, evictionCalled bool
	c := clusterOf(t, jobMember()).
		WithObjects(stale).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resizeCalled = true
				}
				return nil
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evictionCalled = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	out := p.Apply(context.Background(), jobMember(), recs, ApplySettings{})
	if out.Err != nil {
		t.Fatalf("Apply: %v", out.Err)
	}
	if !resizeCalled {
		t.Error("expected /resize subresource patch to be called")
	}
	if evictionCalled {
		t.Error("a Job pod must never be evicted")
	}
	if out.Changed() != 1 {
		t.Errorf("resized count = %d, want 1", out.Changed())
	}
}

// The returned count must reflect resizes the API server accepted, or the
// caller reports a ResourcesUpdated event for a resize that never happened.
func TestApply_InPlaceOnly_ReturnsAppliedCount(t *testing.T) {
	ok := jobPod("ok", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})
	rejected := jobPod("rejected", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})

	c := clusterOf(t, jobMember()).
		WithObjects(ok, rejected).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" && obj.GetName() == "rejected" {
					return apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), "rejected", nil)
				}
				return nil
			},
		}).
		Build()

	p := New(c, true)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	out := p.Apply(context.Background(), jobMember(), recs, ApplySettings{})
	if out.Err != nil {
		t.Fatalf("Apply: %v", out.Err)
	}
	if out.Changed() != 1 {
		t.Errorf("resized count = %d, want 1 (the Invalid-rejected pod must not be counted)", out.Changed())
	}
}

// A Job pod whose resize errored during actuation is left alone — never
// evicted, never counted. The next run inherits the resources via the webhook.
func TestApply_InPlaceOnly_ErroredResizeSkipsNoEviction(t *testing.T) {
	pod := withResizeErrorCondition(
		jobPod("errored", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")}),
	)

	var evictionCalled, resizeCalled bool
	c := clusterOf(t, jobMember()).
		WithObjects(pod).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resizeCalled = true
				}
				return nil
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evictionCalled = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	out := p.Apply(context.Background(), jobMember(), recs, ApplySettings{})
	if out.Err != nil {
		t.Fatalf("Apply: %v", out.Err)
	}
	if resizeCalled || evictionCalled || out.Changed() != 0 {
		t.Errorf("expected errored Job pod left alone (resize=%v, eviction=%v, resized=%d)", resizeCalled, evictionCalled, out.Changed())
	}
}

// With inPlace=false there is no eviction fallback: Job pods must finish on
// their existing resources, and the next run inherits new ones via the webhook.
func TestApply_InPlaceOnly_NoOpWhenInPlaceDisabled(t *testing.T) {
	stale := jobPod("stale", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})

	var anyCall bool
	c := clusterOf(t, jobMember()).
		WithObjects(stale).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				anyCall = true
				return nil
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				anyCall = true
				return nil
			},
			Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
				anyCall = true
				return nil
			},
		}).
		Build()

	p := New(c, false /* inPlace disabled */)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	out := p.Apply(context.Background(), jobMember(), recs, ApplySettings{})
	if out.Err != nil {
		t.Fatalf("Apply: %v", out.Err)
	}
	if anyCall || out.Changed() != 0 {
		t.Errorf("a Job pod must be left alone (no API calls, count 0) when inPlace is disabled; resized=%d", out.Changed())
	}
}

func TestApply_InPlaceOnly_SkipsTerminatingAndNonRunning(t *testing.T) {
	deletionTime := metav1.Now()
	terminating := jobPod("terminating", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})
	terminating.DeletionTimestamp = &deletionTime
	terminating.Finalizers = []string{"k8s-sustain.io/test"}

	pending := jobPod("pending", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})
	pending.Status.Phase = corev1.PodPending

	var resizeCalled bool
	c := clusterOf(t, jobMember()).
		WithObjects(terminating, pending).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resizeCalled = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	out := p.Apply(context.Background(), jobMember(), recs, ApplySettings{})
	if out.Err != nil {
		t.Fatalf("Apply: %v", out.Err)
	}
	if resizeCalled || out.Changed() != 0 {
		t.Errorf("expected no /resize call and count 0 for terminating or non-Running pods; resized=%d", out.Changed())
	}
}

// Job pods are never evicted, so an Infeasible resize on a spec already at
// target is left alone; the next run inherits the resources via the webhook.
func TestApply_InPlaceOnly_InfeasibleSkipsNoEviction(t *testing.T) {
	pod := withResizePendingCondition(
		jobPod("infeasible", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")}),
		corev1.PodReasonInfeasible,
	)

	var evictionCalled, resizeCalled bool
	c := clusterOf(t, jobMember()).
		WithObjects(pod).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resizeCalled = true
				}
				return nil
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evictionCalled = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	out := p.Apply(context.Background(), jobMember(), recs, ApplySettings{})
	if out.Err != nil {
		t.Fatalf("Apply: %v", out.Err)
	}
	if resizeCalled || out.Changed() != 0 {
		t.Errorf("did not expect /resize (or a non-zero count) for Infeasible status; resized=%d", out.Changed())
	}
	if evictionCalled {
		t.Error("a Job pod must never be evicted, even on Infeasible")
	}
}

// An Infeasible verdict on an old target must not stop a NEW recommendation
// from being submitted — the kubelet re-evaluates the new values.
func TestApply_InPlaceOnly_InfeasibleWithNewTargetRetries(t *testing.T) {
	pod := withResizePendingCondition(
		jobPod("infeasible", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("400m")}),
		corev1.PodReasonInfeasible,
	)

	var evictionCalled, resizeCalled bool
	c := clusterOf(t, jobMember()).
		WithObjects(pod).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resizeCalled = true
				}
				return nil
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evictionCalled = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	out := p.Apply(context.Background(), jobMember(), recs, ApplySettings{})
	if out.Err != nil {
		t.Fatalf("Apply: %v", out.Err)
	}
	if !resizeCalled || out.Changed() != 1 {
		t.Errorf("expected /resize with the NEW target despite stale Infeasible verdict; resized=%d", out.Changed())
	}
	if evictionCalled {
		t.Error("a Job pod must never be evicted")
	}
}

// An Invalid response is a per-pod verdict: skip that pod without evicting it,
// and without disabling in-place mode for the others.
func TestApply_InPlaceOnly_PerPodInvalidSkipsWithoutDisabling(t *testing.T) {
	pod := jobPod("rejected", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})

	var evictionCalled bool
	c := clusterOf(t, jobMember()).
		WithObjects(pod).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					return apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), pod.Name, nil)
				}
				return nil
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evictionCalled = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	out := p.Apply(context.Background(), jobMember(), recs, ApplySettings{})
	if out.Err != nil {
		t.Fatalf("Apply: %v", out.Err)
	}
	if evictionCalled {
		t.Error("a Job pod must never be evicted, even on per-pod Invalid")
	}
	if out.Changed() != 0 {
		t.Errorf("Invalid-rejected pod must not be counted as resized; resized=%d", out.Changed())
	}
	if !p.InPlace() {
		t.Error("per-pod Invalid on /resize must NOT disable in-place mode")
	}
}

// NotFound from /resize (pod gone between List and patch) skips without
// eviction, is not counted as resized, and attempts no direct pod patch.
func TestApply_InPlaceOnly_PodGoneSkips(t *testing.T) {
	pod := jobPod("gone", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})

	var podPatchCalled, evictionCalled bool
	c := clusterOf(t, jobMember()).
		WithObjects(pod).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					return apierrors.NewNotFound(corev1.Resource("pods"), pod.Name)
				}
				return nil
			},
			Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
				podPatchCalled = true
				return nil
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evictionCalled = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	out := p.Apply(context.Background(), jobMember(), recs, ApplySettings{})
	if out.Err != nil {
		t.Fatalf("Apply: %v", out.Err)
	}
	if evictionCalled || podPatchCalled || out.Changed() != 0 {
		t.Errorf("expected gone pod to be skipped (patch=%v, eviction=%v, resized=%d)", podPatchCalled, evictionCalled, out.Changed())
	}
}

// statefulSetPod is a builder for StatefulSet-owned pods (e.g. web-0, web-1).
// The OwnerReference points to a StatefulSet so the recycle loop recognizes
// the slice as StatefulSet-owned and sorts by ordinal.
func statefulSetPod(name string, requests corev1.ResourceList) *corev1.Pod {
	p := runningPod(name, requests)
	p.UID = types.UID("uid-" + name)
	controller := true
	p.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "apps/v1",
		Kind:       "StatefulSet",
		Name:       "web",
		UID:        "sts-uid",
		Controller: &controller,
	}}
	return p
}

func statefulSetMember() Member {
	return Member{Kind: "StatefulSet", Object: &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web", UID: "sts-uid"},
		Spec:       appsv1.StatefulSetSpec{Selector: testSelector()},
	}, Containers: appContainers}
}

// statefulSetEvictionInterceptor mimics the StatefulSet controller: when a
// pod is evicted it is deleted, then immediately recreated with the SAME name
// but a NEW UID (and freshly applied recommendations), modelling what kubelet
// + the StatefulSet controller actually do in production. Without this the
// fake apiserver lets the evicted name disappear, masking bug 1 where the
// recycle loop only spots replacements by name.
func statefulSetEvictionInterceptor(evictedNames *[]string, recs map[string]ContainerRecommendation, uidCounter *int) interceptor.Funcs {
	var mu sync.Mutex
	return interceptor.Funcs{
		SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
			if sub != "eviction" {
				return nil
			}
			mu.Lock()
			*evictedNames = append(*evictedNames, obj.GetName())
			mu.Unlock()

			mu.Lock()
			*uidCounter++
			uid := types.UID("uid-recycled-" + obj.GetName() + "-" + string(rune('0'+*uidCounter)))
			mu.Unlock()
			return replaceEvicted(ctx, inner, obj, obj.GetName(), uid, recs)
		},
	}
}

// StatefulSet pods evict in descending ordinal order, and the post-eviction
// wait must recognise a replacement that reuses the evicted name under a new
// UID — keyed on name, the wait would never see it and every recycle would
// finish only via the readyTimeout fallback.
func TestApply_StatefulSetEvictsByDescendingOrdinal(t *testing.T) {
	stale := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}
	pods := []*corev1.Pod{
		statefulSetPod("web-0", stale),
		statefulSetPod("web-1", stale),
		statefulSetPod("web-2", stale),
	}
	objs := make([]client.Object, len(pods))
	for i, p := range pods {
		objs[i] = p
	}

	var evicted []string
	uidCounter := 0
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}
	target := wanting(statefulSetMember(), 3)
	c := clusterOf(t, target).
		WithObjects(objs...).
		WithInterceptorFuncs(statefulSetEvictionInterceptor(&evicted, recs, &uidCounter)).
		Build()

	p := New(c, false, testEvictionOpts()...)

	// Each waitForReplacement call must return promptly because the replacement
	// is already Ready at observation time. A regression would take
	// readyTimeout * 3, which the deadline below catches early.
	start := time.Now()
	if err := p.Apply(context.Background(), target, recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Errorf("Apply took %s; replacements should be detected immediately (bug 1 regression?)", elapsed)
	}

	want := []string{"web-2", "web-1", "web-0"}
	if len(evicted) != len(want) {
		t.Fatalf("expected %d evictions, got %d (%v)", len(want), len(evicted), evicted)
	}
	for i := range want {
		if evicted[i] != want[i] {
			t.Errorf("eviction order: got %v, want %v", evicted, want)
			break
		}
	}
}

// Ordinal order must hold as long as ANY pod carries the StatefulSet ownerRef:
// inspecting only pods[0] degrades to alphabetical (web-0, web-1, web-10,
// web-2) whenever that pod's ownerRef is transiently missing.
func TestSortPodsForRecycle_DetectsStatefulSetFromAnyPod(t *testing.T) {
	stale := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}
	// pods[0] has NO ownerRef. pods[1..3] carry the StatefulSet ownerRef.
	// The expected order is descending ordinal among the four pods.
	orphan := runningPod("web-2", stale)
	orphan.OwnerReferences = nil
	owned1 := statefulSetPod("web-0", stale)
	owned10 := statefulSetPod("web-10", stale)
	owned1b := statefulSetPod("web-1", stale)

	pods := []*corev1.Pod{orphan, owned1, owned10, owned1b}
	sortPodsForRecycle(pods)

	wantOrder := []string{"web-10", "web-2", "web-1", "web-0"}
	for i, w := range wantOrder {
		if pods[i].Name != w {
			gotNames := make([]string, len(pods))
			for j, p := range pods {
				gotNames[j] = p.Name
			}
			t.Fatalf("sort order: got %v, want %v", gotNames, wantOrder)
		}
	}
}

// An eviction that happens inside the in-place path's Invalid fallback must
// still go through the outer loop's post-eviction wait.
func TestApply_InPlaceInvalidFallback_WaitsForReplacement(t *testing.T) {
	stale1 := runningPod("a", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})
	stale1.UID = types.UID("uid-a")

	var evicted []string
	listCallsAfterEviction := 0
	var firstEvictAt time.Time
	var firstListAfterEvictAt time.Time

	c := clusterOf(t, testMember()).
		WithObjects(stale1).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					return apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), "a", nil)
				}
				return nil
			},
			Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
				return apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), "a", nil)
			},
			SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub != "eviction" {
					return nil
				}
				evicted = append(evicted, obj.GetName())
				firstEvictAt = time.Now()
				return inner.Delete(ctx, obj)
			},
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if len(evicted) > 0 {
					listCallsAfterEviction++
					if firstListAfterEvictAt.IsZero() {
						firstListAfterEvictAt = time.Now()
					}
				}
				return c.List(ctx, list, opts...)
			},
		}).
		Build()

	p := New(c, true /* in-place */, testEvictionOpts()...)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}

	if len(evicted) != 1 || evicted[0] != "a" {
		t.Fatalf("expected pod 'a' evicted exactly once via in-place fallback, got %v", evicted)
	}
	// After the inline eviction in applyInPlaceResize, the outer loop must
	// run a post-eviction List to wait for quiescence. Without the fix the
	// initial list (used to enumerate pods) was the last list and there
	// would be no post-eviction list at all.
	if listCallsAfterEviction == 0 {
		t.Errorf("expected at least one List after eviction (waitForReplacement should run), got 0")
	}
	if !firstEvictAt.IsZero() && !firstListAfterEvictAt.IsZero() && firstListAfterEvictAt.Before(firstEvictAt) {
		t.Errorf("post-eviction list timing looks off: list=%s eviction=%s", firstListAfterEvictAt, firstEvictAt)
	}
	if !p.InPlace() {
		t.Error("per-pod Invalid on /resize must NOT flip p.inPlace off")
	}
}

// Non-StatefulSet pods evict alphabetically. The order matters less than the
// determinism, for operators reading logs and for tests.
func TestApply_DefaultOrderIsAlphabetical(t *testing.T) {
	stale := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}
	pods := []*corev1.Pod{
		runningPod("c", stale),
		runningPod("a", stale),
		runningPod("b", stale),
	}
	objs := make([]client.Object, len(pods))
	for i, p := range pods {
		objs[i] = p
	}

	var evicted []string
	c := clusterOf(t, testMember()).
		WithObjects(objs...).
		WithInterceptorFuncs(evictionInterceptor(&evicted)).
		Build()

	p := New(c, false, testEvictionOpts()...)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	want := []string{"a", "b", "c"}
	if len(evicted) != len(want) {
		t.Fatalf("expected %d evictions, got %d (%v)", len(want), len(evicted), evicted)
	}
	for i := range want {
		if evicted[i] != want[i] {
			t.Errorf("eviction order: got %v, want %v", evicted, want)
			break
		}
	}
}

// replicaSetOwnedPod is a builder for Deployment/Rollout-style pods: the
// controller ownerRef points at an intermediate ReplicaSet, whose own
// controller ownerRef identifies the top-level workload.
func replicaSetOwnedPod(name, rsName string, requests corev1.ResourceList) *corev1.Pod {
	p := runningPod(name, requests)
	p.UID = types.UID("uid-" + name)
	controller := true
	p.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "apps/v1",
		Kind:       "ReplicaSet",
		Name:       rsName,
		UID:        types.UID("uid-" + rsName),
		Controller: &controller,
	}}
	return p
}

func deploymentMember(name string, uid types.UID) Member {
	return Member{Kind: "Deployment", Object: &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: uid},
		Spec:       appsv1.DeploymentSpec{Selector: testSelector()},
	}, Containers: appContainers}
}

// replicaSetOwnedBy is a builder for ReplicaSets controlled by a Deployment
// with the given name and UID.
func replicaSetOwnedBy(name, deployName string, deployUID types.UID) *appsv1.ReplicaSet {
	controller := true
	return &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      name,
			UID:       types.UID("uid-" + name),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "Deployment",
				Name:       deployName,
				UID:        deployUID,
				Controller: &controller,
			}},
		},
	}
}

// The opt-in contract is per-workload, so a bare debug pod with the same labels
// and a pod behind another Deployment's ReplicaSet must be left untouched. The
// ReplicaSet→owner lookup is memoized per pass: one GET per distinct
// ReplicaSet, not per pod.
func TestApply_Eviction_SkipsPodsNotOwnedByTarget(t *testing.T) {
	stale := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}
	owned1 := replicaSetOwnedPod("owned-1", "web-abc", stale)
	owned2 := replicaSetOwnedPod("owned-2", "web-abc", stale)
	foreign := replicaSetOwnedPod("zz-foreign", "other-abc", stale)
	bare := runningPod("zz-bare-debug", stale)
	bare.OwnerReferences = nil

	targetRS := replicaSetOwnedBy("web-abc", "web", "dep-uid")
	otherRS := replicaSetOwnedBy("other-abc", "other", "other-dep-uid")

	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}
	target := deploymentMember("web", "dep-uid")
	target.Object.(*appsv1.Deployment).Spec.Replicas = ptr.To[int32](2)

	var evicted []string
	rsGets, listingGets := 0, 0
	replacing := replacingEvictions(&evicted, recs)
	funcs := interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*appsv1.ReplicaSet); ok {
				rsGets++
			}
			return cl.Get(ctx, key, obj, opts...)
		},
		// The wait for a replacement lists the member's pods again, each
		// time with its own memo: only the pass's first listing is counted.
		SubResourceCreate: func(ctx context.Context, inner client.Client, sub string, obj, subObj client.Object, opts ...client.SubResourceCreateOption) error {
			if len(evicted) == 0 {
				listingGets = rsGets
			}
			return replacing.SubResourceCreate(ctx, inner, sub, obj, subObj, opts...)
		},
	}
	c := clusterOf(t, target).
		WithObjects(owned1, owned2, foreign, bare, targetRS, otherRS).
		WithInterceptorFuncs(funcs).
		Build()

	p := New(c, false /* eviction path */, testEvictionOpts()...)

	if err := p.Apply(context.Background(), target, recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	want := []string{"owned-1", "owned-2"}
	if len(evicted) != len(want) || evicted[0] != want[0] || evicted[1] != want[1] {
		t.Errorf("expected only owned pods evicted in order %v, got %v", want, evicted)
	}
	// Two distinct ReplicaSets referenced by three pods: the memo must keep
	// the GETs of a listing at two.
	if listingGets != 2 {
		t.Errorf("expected 2 ReplicaSet GETs (memoized per listing), got %d", listingGets)
	}

	// The bystanders must still exist, untouched.
	for _, name := range []string{"zz-bare-debug", "zz-foreign"} {
		var got corev1.Pod
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, &got); err != nil {
			t.Errorf("bystander pod %s should still exist: %v", name, err)
		}
	}
}

// The same ownership filter on the in-place path: only a pod whose controller
// ownerRef UID matches the target is resized.
func TestApply_InPlace_SkipsPodsNotOwnedByTarget(t *testing.T) {
	stale := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}
	owned := statefulSetPod("web-0", stale)
	owned.OwnerReferences[0].UID = "sts-uid"
	other := statefulSetPod("web2-0", stale)
	other.OwnerReferences[0].Name = "web2"
	other.OwnerReferences[0].UID = "other-sts-uid"
	bare := runningPod("bare-debug", stale)
	bare.OwnerReferences = nil

	var resized []string
	var evictionCalled bool
	c := clusterOf(t, statefulSetMember()).
		WithObjects(owned, other, bare).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resized = append(resized, obj.GetName())
				}
				return nil
			},
			SubResourceCreate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
				if sub == "eviction" {
					evictionCalled = true
				}
				return nil
			},
		}).
		Build()

	p := New(c, true /* in-place */)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}
	target := statefulSetMember()

	if err := p.Apply(context.Background(), target, recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(resized) != 1 || resized[0] != "web-0" {
		t.Errorf("expected only the owned pod web-0 resized, got %v", resized)
	}
	if evictionCalled {
		t.Error("no pod should be evicted on the in-place path")
	}
}

func TestApply_SuppressesSmallDecrease(t *testing.T) {
	// Pod at 1000m CPU. Rec 995m (-5m) is below the band max(50m,10m)=50m.
	pod := runningPod("p", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1000m")})
	var evicted []string
	c := clusterOf(t, testMember()).WithObjects(pod).
		WithInterceptorFuncs(evictionInterceptor(&evicted)).Build()
	p := New(c, false, testEvictionOpts()...)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("995m")}}

	out := p.Apply(context.Background(), testMember(), recs, ApplySettings{Tolerance: tol5})
	if out.Err != nil {
		t.Fatalf("Apply: %v", out.Err)
	}
	if len(evicted) != 0 {
		t.Fatalf("sub-threshold decrease must not evict, got %v", evicted)
	}
	// The controller's suppression metric is fed from this count.
	if want := map[string]int{"cpu": 1}; !maps.Equal(out.Suppressed, want) {
		t.Fatalf("suppressed = %v, want %v", out.Suppressed, want)
	}
}

func TestApply_AppliesIncrease(t *testing.T) {
	pod := runningPod("p", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1000m")})
	var evicted []string
	c := clusterOf(t, testMember()).WithObjects(pod).
		WithInterceptorFuncs(evictionInterceptor(&evicted)).Build()
	p := New(c, false, testEvictionOpts()...)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("1010m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{Tolerance: tol5}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(evicted) != 1 {
		t.Fatalf("increase must recycle, got %v", evicted)
	}
}

// The in-place path honours the downsize tolerance: a sub-threshold decrease
// produces no /resize patch and is counted as suppressed.
func TestApply_InPlaceOnly_SuppressesSmallDecrease(t *testing.T) {
	// Pod at 1000m CPU. Rec 995m (-5m) is below the band max(50m,10m)=50m.
	pod := jobPod("p", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1000m")})
	var resizeCalled bool
	c := clusterOf(t, jobMember()).WithObjects(pod).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					resizeCalled = true
				}
				return nil
			},
		}).Build()
	p := New(c, true)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("995m")}}

	out := p.Apply(context.Background(), jobMember(), recs, ApplySettings{Tolerance: tol5})
	if out.Err != nil {
		t.Fatalf("Apply: %v", out.Err)
	}
	if resizeCalled {
		t.Error("sub-threshold decrease must not trigger an in-place resize")
	}
	if out.Changed() != 0 {
		t.Errorf("resized count = %d, want 0", out.Changed())
	}
	if want := map[string]int{"cpu": 1}; !maps.Equal(out.Suppressed, want) {
		t.Fatalf("suppressed = %v, want %v", out.Suppressed, want)
	}
}

// Tolerance is per-dimension: when CPU crosses the threshold but memory does
// not, the patch carries the new CPU request only and memory alone is reported
// suppressed.
func TestApply_InPlaceOnly_MixedRecAppliesCrossingDimensionOnly(t *testing.T) {
	// current CPU 1000m, memory 1Gi (1024Mi).
	// rec CPU 900m: delta 100m >= band max(50m,10m)=50m -> applied.
	// rec memory 1000Mi: delta 24Mi < band max(51Mi,15Mi)=51Mi -> suppressed (kept 1Gi).
	pod := jobPod("p", corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("1000m"),
		corev1.ResourceMemory: resource.MustParse("1Gi"),
	})
	var patched *corev1.Pod
	c := clusterOf(t, jobMember()).WithObjects(pod).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					patched = obj.(*corev1.Pod).DeepCopy()
				}
				return nil
			},
		}).Build()
	p := New(c, true)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("900m"), MemoryRequest: qtyp("1000Mi")}}

	out := p.Apply(context.Background(), jobMember(), recs, ApplySettings{Tolerance: tol5})
	if out.Err != nil {
		t.Fatalf("Apply: %v", out.Err)
	}
	if out.Changed() != 1 {
		t.Fatalf("resized count = %d, want 1 (CPU crosses threshold)", out.Changed())
	}
	if patched == nil {
		t.Fatal("expected a /resize patch carrying the CPU change")
	}
	got := patched.Spec.Containers[0].Resources.Requests
	if got.Cpu().Cmp(resource.MustParse("900m")) != 0 {
		t.Errorf("CPU request = %s, want 900m (the crossing dimension is applied)", got.Cpu().String())
	}
	if got.Memory().Cmp(resource.MustParse("1Gi")) != 0 {
		t.Errorf("memory request = %s, want 1Gi unchanged (sub-threshold decrease suppressed)", got.Memory().String())
	}
	if want := map[string]int{"memory": 1}; !maps.Equal(out.Suppressed, want) {
		t.Fatalf("suppressed = %v, want %v (memory only)", out.Suppressed, want)
	}
}

// The tolerance withholds a request decrease, keeping the running request,
// but lets the limit's decrease through: written as such, the limit would sit
// below the request and the apiserver would reject the resize on every pass.
// The limit is raised to the running request instead, and the next pass finds
// the pod at target.
func TestApply_InPlace_SuppressedRequestDecreaseNeverLeavesTheLimitBelowIt(t *testing.T) {
	pod := jobPod("p", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")})
	pod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1000m")}
	var patched *corev1.Pod
	c := clusterOf(t, jobMember()).WithObjects(pod).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if sub == "resize" {
					patched = obj.(*corev1.Pod).DeepCopy()
				}
				return nil
			},
		}).Build()
	p := New(c, true)
	// Request -20m is inside the band max(25m, 10m); limit -510m is not.
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("480m"), CPULimit: qtyp("490m")}}

	if err := p.Apply(context.Background(), jobMember(), recs, ApplySettings{Tolerance: tol5}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if patched == nil {
		t.Fatal("expected a /resize patch carrying the limit decrease")
	}
	res := patched.Spec.Containers[0].Resources
	if res.Requests.Cpu().Cmp(resource.MustParse("500m")) != 0 || res.Limits.Cpu().Cmp(resource.MustParse("500m")) != 0 {
		t.Fatalf("resized to request %s limit %s, want the suppressed 500m request and the limit raised to it",
			res.Requests.Cpu(), res.Limits.Cpu())
	}

	patched.ResourceVersion = ""
	c = clusterOf(t, jobMember()).WithObjects(patched).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
				t.Error("a pod at its raised limit was resized again")
				return nil
			},
		}).Build()
	out := New(c, true).Apply(context.Background(), jobMember(), recs, ApplySettings{Tolerance: tol5})
	if out.Err != nil {
		t.Fatalf("second Apply: %v", out.Err)
	}
	if out.Pods.Stale != 0 {
		t.Errorf("stale pods = %d, want 0: the pod runs everything that can be applied", out.Pods.Stale)
	}
}

// Of the init containers only sidecars are resized in place; a classic one
// has already exited.
func TestApply_InPlace_ResizesSidecarsNotClassicInitContainers(t *testing.T) {
	pod := runningPod("p", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})
	pod.Spec.InitContainers = []corev1.Container{
		{Name: "migrate", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}}},
		{Name: "sidecar", RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways), Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}}},
	}
	var sidecarPatch *corev1.Pod
	c := clusterOf(t, testMember()).WithObjects(pod).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, sub string, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
				if data, err := patch.Data(obj); err == nil && strings.Contains(string(data), "initContainers") {
					sidecarPatch = obj.(*corev1.Pod).DeepCopy()
				}
				return nil
			},
		}).Build()
	recs := map[string]ContainerRecommendation{
		"app":     {CPURequest: qtyp("100m")},
		"migrate": {CPURequest: qtyp("100m")},
		"sidecar": {CPURequest: qtyp("100m")},
	}

	res := New(c, true).Apply(context.Background(), declaring(testMember(), pod), recs, ApplySettings{})
	if res.Err != nil {
		t.Fatalf("Apply: %v", res.Err)
	}
	if want := []string{"app", "sidecar"}; !slices.Equal(res.Containers, want) {
		t.Errorf("changed containers = %v, want %v: a classic init container is never resized", res.Containers, want)
	}
	if sidecarPatch == nil {
		t.Fatal("expected a sidecar /resize patch")
	}
	if got := sidecarPatch.Spec.InitContainers[1].Resources.Requests.Cpu().String(); got != "100m" {
		t.Errorf("sidecar CPU = %s, want 100m", got)
	}
	if got := sidecarPatch.Spec.InitContainers[0].Resources.Requests.Cpu().String(); got != "50m" {
		t.Errorf("classic init container CPU = %s, want 50m untouched", got)
	}
}

// withSafeToEvictAnnotation stamps the cluster-autoscaler safe-to-evict
// annotation on a pod.
func withSafeToEvictAnnotation(pod *corev1.Pod, value string) *corev1.Pod {
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[SafeToEvictAnnotation] = value
	return pod
}

func TestApply_SafeToEvictFalseBlocksEviction(t *testing.T) {
	blocked := withSafeToEvictAnnotation(
		runningPod("blocked", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}), "false")
	stale := runningPod("stale", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")})

	var evicted []string
	c := clusterOf(t, testMember()).
		WithObjects(blocked, stale).
		WithInterceptorFuncs(evictionInterceptor(&evicted)).
		Build()

	p := New(c, false, testEvictionOpts()...)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(evicted) != 1 || evicted[0] != "stale" {
		t.Errorf("expected only 'stale' evicted (annotated pod skipped), got %v", evicted)
	}
}

func TestApply_SafeToEvictIgnoredWhenOptionSet(t *testing.T) {
	blocked := withSafeToEvictAnnotation(
		runningPod("blocked", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}), "false")

	var evicted []string
	c := clusterOf(t, testMember()).
		WithObjects(blocked).
		WithInterceptorFuncs(evictionInterceptor(&evicted)).
		Build()

	p := New(c, false, testEvictionOpts()...)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{IgnoreSafeToEvict: true}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(evicted) != 1 || evicted[0] != "blocked" {
		t.Errorf("expected 'blocked' evicted with ignore option, got %v", evicted)
	}
}

// Only the literal value "false" blocks eviction, matching cluster-autoscaler.
func TestApply_SafeToEvictNonFalseValueDoesNotBlock(t *testing.T) {
	safeTrue := withSafeToEvictAnnotation(
		runningPod("safe-true", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}), "true")
	garbage := withSafeToEvictAnnotation(
		runningPod("garbage", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")}), "no")

	var evicted []string
	c := clusterOf(t, testMember()).
		WithObjects(safeTrue, garbage).
		WithInterceptorFuncs(evictionInterceptor(&evicted)).
		Build()

	p := New(c, false, testEvictionOpts()...)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(evicted) != 2 {
		t.Errorf("expected both pods evicted (annotation not 'false'), got %v", evicted)
	}
}

// The safe-to-evict gate covers the in-place path's eviction fallback too.
func TestApply_InPlace_InfeasibleFallbackHonorsSafeToEvict(t *testing.T) {
	blocked := withSafeToEvictAnnotation(
		withResizePendingCondition(
			runningPod("blocked", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")}),
			corev1.PodReasonInfeasible,
		), "false")

	var evicted []string
	c := clusterOf(t, testMember()).
		WithObjects(blocked).
		WithInterceptorFuncs(evictionInterceptor(&evicted)).
		Build()

	p := New(c, true /* in-place */, testEvictionOpts()...)
	recs := map[string]ContainerRecommendation{"app": {CPURequest: qtyp("200m")}}

	if err := p.Apply(context.Background(), testMember(), recs, ApplySettings{}).Err; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(evicted) != 0 {
		t.Errorf("expected no eviction for annotated pod, got %v", evicted)
	}
}

func applyRecsToPodSpec(spec *corev1.PodSpec, recs map[string]ContainerRecommendation) {
	for _, w := range Inject(spec.Containers, spec.InitContainers, false, recs).Writes {
		if w.Init {
			spec.InitContainers[w.Index].Resources = w.Resources
		} else {
			spec.Containers[w.Index].Resources = w.Resources
		}
	}
}
