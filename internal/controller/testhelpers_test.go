package controller

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	rolloutsv1alpha1 "github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
	prom "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/governance"
	"github.com/noony/k8s-sustain/internal/inventory"
	"github.com/noony/k8s-sustain/internal/ledger"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/recommender/recommendertest"
	"github.com/noony/k8s-sustain/internal/workload"
)

func qty(s string) *resource.Quantity { q := resource.MustParse(s); return &q }

func testutilCounterValue(t *testing.T, vec *prom.CounterVec, ns, kind, name, container string) float64 {
	t.Helper()
	return testutil.ToFloat64(vec.With(prom.Labels{
		"namespace": ns, "owner_kind": kind, "owner_name": name, "container": container,
	}))
}

// controllerRef is the controller ownerReference to the kind/name object the
// helpers below build, whose UID is always name-uid.
func controllerRef(kind, name string) []metav1.OwnerReference {
	return []metav1.OwnerReference{{Kind: kind, Name: name, UID: types.UID(name + "-uid"), Controller: ptr.To(true)}}
}

func annotatedDeployment(ns, name, policy string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(name + "-uid")},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      map[string]string{"app": name},
					Annotations: map[string]string{sustainv1alpha1.PolicyAnnotation: policy},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
			},
		},
	}
}

// annotatedJob builds a standalone (not CronJob-owned), non-terminal Job
// opted into policy via its pod template annotation.
func annotatedJob(ns, name, policy string) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(name + "-uid")},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{sustainv1alpha1.PolicyAnnotation: policy},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
			},
		},
	}
}

// testFullScheme registers every kind the reconciler lists or writes.
func testFullScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		appsv1.AddToScheme, autoscalingv2.AddToScheme, batchv1.AddToScheme, rolloutsv1alpha1.AddToScheme,
		sustainv1alpha1.AddToScheme, corev1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatalf("scheme: %v", err)
		}
	}
	return scheme
}

// reconcilerOn wires a PolicyReconciler around c with the bits
// SetupWithManager would normally inject (patcher, recorder, ledger) and the
// given inputs fetcher. The ledger's clock stands still: a test that needs
// backoff to elapse gives the reconciler a ledger on a clock it controls. The
// recorder is verbose, so an event reads "<type> <reason> <action> <note>":
// the action is what tells two events of one reason apart.
func reconcilerOn(c client.Client, scheme *runtime.Scheme, inputs recommender.InputsFetcher, inPlace bool) *PolicyReconciler {
	return &PolicyReconciler{
		Client:                   c,
		Scheme:                   scheme,
		Inputs:                   inputs,
		Capacity:                 recommendertest.StaticCapacity{},
		Bounds:                   recommendertest.StaticBounds{},
		Clock:                    clock.RealClock{},
		Policies:                 governance.NewPolicyLister(nil),
		ReconcileInterval:        time.Hour,
		WorkloadConcurrencyLimit: 1,
		InPlaceUpdates:           inPlace,
		recorder:                 &events.FakeRecorder{Events: make(chan string, 100), Verbose: true},
		patcher:                  workload.New(c, inPlace),
		ledger:                   ledger.New(clocktesting.NewFakePassiveClock(time.Now())),
	}
}

// fakeClientBuilder preloads objs. WorkloadRecommendation needs its status
// subresource registered: the fake client rejects Status().Patch outright for
// types it was not told about, and the pass's claim writes the
// observed-resources snapshot there.
func fakeClientBuilder(scheme *runtime.Scheme, objs ...runtime.Object) *fake.ClientBuilder {
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&sustainv1alpha1.Policy{}, &sustainv1alpha1.WorkloadRecommendation{}).
		WithRuntimeObjects(objs...)
}

// reconcilerForPolicy is a reconciler for policy against a Prometheus that
// knows no identity, which exercises the "no recommendations yet" branch.
func reconcilerForPolicy(t *testing.T, policy *sustainv1alpha1.Policy, extra ...runtime.Object) *PolicyReconciler {
	t.Helper()
	return reconcilerWithInputs(t, recommendertest.NewStaticInputs(), false, append([]runtime.Object{policy}, extra...)...)
}

// reconcilerWithInputs wires a fully-populated PolicyReconciler against inputs
// and a fake cluster preloaded with objs. inPlace controls the patcher mode.
func reconcilerWithInputs(t *testing.T, inputs recommender.InputsFetcher, inPlace bool, objs ...runtime.Object) *PolicyReconciler {
	t.Helper()
	scheme := testFullScheme(t)
	return reconcilerOn(fakeClientBuilder(scheme, objs...).Build(), scheme, inputs, inPlace)
}

func identityOf(ns, kind, name string) promclient.WorkloadIdentity {
	return promclient.WorkloadIdentity{Namespace: ns, OwnerKind: kind, OwnerName: name}
}

// appUsage is a per-pod p95 of 100m CPU and 64Mi memory for container "app".
func appUsage() []recommender.InputsOption {
	return []recommender.InputsOption{
		recommender.WithCPUUsage(promclient.ContainerValues{"app": 0.1}),
		recommender.WithMemoryUsage(promclient.ContainerValues{"app": 64 << 20}),
	}
}

// usageFor serves appUsage for one identity, so the reconciler computes a
// recommendation for it deterministically.
func usageFor(ns, kind, name string) *recommendertest.StaticInputs {
	return recommendertest.NewStaticInputs().Set(identityOf(ns, kind, name), appUsage()...)
}

// reconcilerWithLaggingWLRList builds a reconciler whose FIRST
// WorkloadRecommendationList comes back empty, whatever the store holds — the
// informer-cache lag a fake client cannot otherwise express. Every later List,
// and every other kind, behaves normally. lists counts the intercepted calls so
// a test can prove the interceptor actually fired.
func reconcilerWithLaggingWLRList(
	t *testing.T, inputs recommender.InputsFetcher, lists *atomic.Int32, objs ...runtime.Object,
) *PolicyReconciler {
	t.Helper()
	scheme := testFullScheme(t)
	c := fakeClientBuilder(scheme, objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*sustainv1alpha1.WorkloadRecommendationList); ok && lists.Add(1) == 1 {
					return nil // cache has not caught up: nothing to see yet
				}
				return cl.List(ctx, list, opts...)
			},
		}).
		Build()
	return reconcilerOn(c, scheme, inputs, false)
}

// reconcilerCountingWLRStatusWrites is reconcilerWithInputs plus a counter of
// every WorkloadRecommendation status patch the reconcile issues. Status writes
// are the unit the WLR write path is judged in: a stable workload must cost
// none, so a test that cannot count them cannot tell a converged cache from one
// being rewritten every cycle.
func reconcilerCountingWLRStatusWrites(
	t *testing.T, inputs recommender.InputsFetcher, writes *atomic.Int32, objs ...runtime.Object,
) *PolicyReconciler {
	t.Helper()
	scheme := testFullScheme(t)
	c := fakeClientBuilder(scheme, objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, obj client.Object,
				patch client.Patch, opts ...client.SubResourcePatchOption,
			) error {
				if _, ok := obj.(*sustainv1alpha1.WorkloadRecommendation); ok {
					writes.Add(1)
				}
				return cl.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	r := reconcilerOn(c, scheme, inputs, false)
	r.WorkloadConcurrencyLimit = 4
	return r
}

func groupedDeployment(ns, name, ownerName, policy string) *appsv1.Deployment {
	d := annotatedDeployment(ns, name, policy)
	d.CreationTimestamp = metav1.NewTime(time.Now().Add(-24 * time.Hour))
	d.Spec.Template.Annotations[sustainv1alpha1.OwnerNameAnnotation] = ownerName
	return d
}

func identityPod(ns, name string, labels, annotations map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns, Name: name, UID: types.UID(name + "-uid"), Labels: labels, Annotations: annotations,
			CreationTimestamp: metav1.NewTime(time.Now().Add(-24 * time.Hour)),
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:      "app",
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("999m")}},
		}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

// deploymentPod is an identityPod of the Deployment the helpers name dep.
func deploymentPod(ns, name, dep string) *corev1.Pod {
	pod := identityPod(ns, name, map[string]string{"app": dep}, nil)
	pod.OwnerReferences = controllerRef("Deployment", dep)
	return pod
}

func gaugeOf(t *testing.T, metric, ns, kind, name string) float64 {
	t.Helper()
	series := seriesForWorkload(t, metric, ns, kind, name)
	if len(series) != 1 {
		t.Fatalf("%s{%s/%s/%s}: want exactly one series, got %d", metric, ns, kind, name, len(series))
	}
	return series[0].GetGauge().GetValue()
}

func labelOf(m *dto.Metric, name string) string {
	for _, l := range m.Label {
		if l.GetName() == name {
			return l.GetValue()
		}
	}
	return ""
}

func policyGauge(t *testing.T, metric, policy string) float64 {
	t.Helper()
	return gaugeValue(t, metric, map[string]string{"policy": policy})
}

// blockedOn is the step the identity ns/kind/name is Blocked on, as its
// retry_state series reports it, empty when it is not Blocked.
func blockedOn(t *testing.T, ns, kind, name string) string {
	t.Helper()
	state := seriesForWorkload(t, "k8s_sustain_workload_retry_state", ns, kind, name)
	switch len(state) {
	case 0:
		return ""
	case 1:
		return labelOf(state[0], "reason")
	}
	t.Fatalf("retry_state{%s/%s/%s}: want at most one series, got %d", ns, kind, name, len(state))
	return ""
}

// barePod builds a running bare pod opted into policy "p" under the
// owner-name identity ownerName.
func barePod(ns, name, ownerName string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
			UID:       types.UID(name + "-uid"),
			Annotations: map[string]string{
				sustainv1alpha1.PolicyAnnotation:    "p",
				sustainv1alpha1.OwnerNameAnnotation: ownerName,
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "worker",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("999m")},
			},
		}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

// barePodTarget builds the target the way Reconcile does — an inventory
// snapshot of the namespace's pods, then targetsOf under policy "p" — so
// membership comes from the production rule rather than being hand-assembled.
// pods is everything the cluster holds, including pods of other identities and
// pods the rule disqualifies, which must not end up as members.
func barePodTarget(t *testing.T, ns, ownerName string, pods ...*corev1.Pod) *workloadTarget {
	t.Helper()
	ongoing := sustainv1alpha1.UpdateModeOngoing
	objs := []client.Object{policyManaging("p", sustainv1alpha1.UpdateTypes{Pod: &ongoing})}
	for _, p := range pods {
		objs = append(objs, p.DeepCopy())
	}
	c := fake.NewClientBuilder().WithScheme(testFullScheme(t)).WithObjects(objs...).Build()
	snap, err := inventory.Take(context.Background(), c, inventory.Options{Basis: inventory.Basis{Policies: governance.NewPolicyLister(nil), Clock: clock.RealClock{}}})
	if err != nil {
		t.Fatalf("inventory: %v", err)
	}
	if id, ok := snap.Lookup(identityOf(ns, "Pod", ownerName)); ok {
		if targets := targetsOf(id, "p"); len(targets) == 1 {
			return targets[0]
		}
	}
	return &workloadTarget{Member: workload.Member{Kind: "Pod"}, Name: ownerName, Namespace: ns}
}
