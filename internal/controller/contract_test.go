package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/governance"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/recommender/recommendertest"
	whhandler "github.com/noony/k8s-sustain/internal/webhook"
	"github.com/noony/k8s-sustain/internal/wlrcache"
	"github.com/noony/k8s-sustain/internal/workload"
)

// TestIntegration_ControllerWritesCache_WebhookReadsIt is the contract test
// between the controller (WLR writer) and the webhook (WLR reader) — the
// only two components in the recommendation pipeline now that the webhook
// never queries Prometheus itself. It catches drift in:
//   - WLR object name format (wlrcache.Name)
//   - sweep label key (sustainv1alpha1.WLRPolicyLabel)
//   - status shape (Containers map, ObservedAt, ServableUntil, Outcome)
//
// The webhook reads via its real ServeHTTP entry point — the WLR is its only
// recommendation source, so this is the primary path, not a fallback.
func TestIntegration_ControllerWritesCache_WebhookReadsIt(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := sustainv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme sustain: %v", err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme apps: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme core: %v", err)
	}

	// Pod → ReplicaSet → Deployment chain so resolveOwner finds Deployment.
	policy := basicOngoingPolicy("intg-policy")
	ctrlTrue := true
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "web-abc123",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "Deployment",
				Name:       "web",
				Controller: &ctrlTrue,
			}},
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&sustainv1alpha1.WorkloadRecommendation{}).
		WithObjects(policy, rs).
		Build()

	wantCPU := resource.MustParse("250m")
	wantMem := resource.MustParse("128Mi")
	controllerStores(t, c, policy.Name, map[string]workload.ContainerRecommendation{
		"app": {CPURequest: &wantCPU, MemoryRequest: &wantMem},
	}, time.Now())

	// Sanity: the WLR landed where the webhook will look for it, and carries
	// the new sweep label so list-by-policy calls find it server-side.
	var wlr sustainv1alpha1.WorkloadRecommendation
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "deployment-web"}, &wlr); err != nil {
		t.Fatalf("WLR not written by controller upsert: %v", err)
	}
	if got := wlr.Labels[sustainv1alpha1.WLRPolicyLabel]; got != policy.Name {
		t.Errorf("WLR sweep label = %q, want %q", got, policy.Name)
	}

	// The webhook has no Prometheus client at all to fall back from.
	h := &whhandler.Handler{Policies: governance.NewPolicyLister(nil), Client: c}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   "default",
			Name:        "web-abc123-xyz",
			Annotations: map[string]string{sustainv1alpha1.PolicyAnnotation: policy.Name},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "ReplicaSet",
				Name:       rs.Name,
				Controller: &ctrlTrue,
			}},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app"}},
		},
	}

	resp := sendAdmission(t, h, pod)

	if !resp.Allowed {
		t.Fatalf("admission denied; want allowed (fail-open). result=%v", resp.Result)
	}
	if len(resp.Patch) == 0 {
		t.Fatal("no patch returned; webhook should have injected from the WLR the controller wrote")
	}
	patchStr := string(resp.Patch)
	// Loose substring assertions: the JSONPatch is RFC 6902 ops, values are
	// quantity strings. We just need to see the cached numbers flow through.
	if !strings.Contains(patchStr, `"250m"`) {
		t.Errorf("patch missing cached CPU 250m: %s", patchStr)
	}
	if !strings.Contains(patchStr, `"128Mi"`) {
		t.Errorf("patch missing cached memory 128Mi: %s", patchStr)
	}
}

// The servableUntil the controller stamps is the webhook's only defense
// against injecting from a controller that has stopped reconciling: a WLR past
// it must yield no patch at all.
func TestIntegration_StaleCache_WebhookFallsOpen(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := sustainv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme sustain: %v", err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme apps: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme core: %v", err)
	}

	policy := basicOngoingPolicy("intg-stale")
	ctrlTrue := true
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "web-abc123",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "Deployment", Name: "web", Controller: &ctrlTrue,
			}},
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&sustainv1alpha1.WorkloadRecommendation{}).
		WithObjects(policy, rs).
		Build()

	// Computed two days ago, so stamped servable until long since.
	wantCPU := resource.MustParse("250m")
	controllerStores(t, c, policy.Name, map[string]workload.ContainerRecommendation{
		"app": {CPURequest: &wantCPU},
	}, time.Now().Add(-2*24*time.Hour))

	h := &whhandler.Handler{Policies: governance.NewPolicyLister(nil), Client: c}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   "default",
			Name:        "web-abc123-xyz",
			Annotations: map[string]string{sustainv1alpha1.PolicyAnnotation: policy.Name},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, Controller: &ctrlTrue,
			}},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
	}

	resp := sendAdmission(t, h, pod)
	if !resp.Allowed {
		t.Fatalf("admission denied; want allowed")
	}
	if len(resp.Patch) != 0 {
		t.Errorf("expected no patch on stale cache; got: %s", string(resp.Patch))
	}
}

// A finished Job's CPU samples leave the window before its memory samples do.
// The pass in between has memory inputs only: it must leave the CPU request
// where the pass before put it, or the Job's next run is admitted on its
// template's CPU (docs/adr/0017).
func TestIntegration_APassWithoutCPUDataKeepsTheCPURequestTheWebhookInjects(t *testing.T) {
	const ns = "batch"
	id := identityOf(ns, "Job", "report")
	inputs := recommendertest.NewStaticInputs().Set(id, appUsage()...)
	job := annotatedJob(ns, "report", "p")
	job.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	r := reconcilerWithInputs(t, inputs, false,
		policyManaging("p", sustainv1alpha1.UpdateTypes{Job: updateMode(sustainv1alpha1.UpdateModeOnCreate)}), job)

	reconcileOnce(t, r, "p")
	computed := getWLRFor(t, r, ns, "Job", "report").Status.Containers["app"]
	if computed.CPURequest == nil || computed.MemoryRequest == nil {
		t.Fatalf("first pass stored %+v, want a CPU and a memory request", computed)
	}

	inputs.Set(id, recommender.WithMemoryUsage(promclient.ContainerValues{"app": 128 << 20}))
	reconcileOnce(t, r, "p")

	wlr := getWLRFor(t, r, ns, "Job", "report")
	app := wlr.Status.Containers["app"]
	if app.CPURequest == nil || app.CPURequest.Cmp(*computed.CPURequest) != 0 {
		t.Errorf("CPU request after the pass without CPU data = %v, want the %v it held", app.CPURequest, computed.CPURequest)
	}
	if app.MemoryRequest == nil || app.MemoryRequest.Cmp(*computed.MemoryRequest) <= 0 {
		t.Errorf("memory request = %v, want one recomputed above %v", app.MemoryRequest, computed.MemoryRequest)
	}
	if _, ok := wlrcache.RetainedSince(wlr.Status.Trace["app"].CPU); !ok {
		t.Errorf("CPU trace = %+v, want it closed by the retained stage", wlr.Status.Trace["app"].CPU)
	}
	if wlr.Status.Outcome != sustainv1alpha1.OutcomeComputed {
		t.Errorf("outcome = %s, want Computed", wlr.Status.Outcome)
	}

	h := &whhandler.Handler{Policies: governance.NewPolicyLister(nil), Client: r.Client}
	resp := sendAdmission(t, h, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns, Name: "report-x7k2p",
			Annotations:     map[string]string{sustainv1alpha1.PolicyAnnotation: "p"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: "report", Controller: ptr.To(true)}},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
	})
	for what, q := range map[string]*resource.Quantity{"CPU": app.CPURequest, "memory": app.MemoryRequest} {
		if !strings.Contains(string(resp.Patch), `"`+q.String()+`"`) {
			t.Errorf("patch misses the %s request %s: %s", what, q, resp.Patch)
		}
	}
}

// controllerStores stores recs for Deployment default/web under policy the way
// a reconcile's pass does, on a 5m interval: its claim on the identity, then
// its record, computed at.
func controllerStores(t *testing.T, c client.Client, policy string, recs map[string]workload.ContainerRecommendation, at time.Time) {
	t.Helper()
	ref := sustainv1alpha1.WorkloadReference{Kind: "Deployment", Namespace: "default", Name: "web"}
	l := wlrcache.Lifetimes{ReconcileInterval: 5 * time.Minute, Retention: wlrcache.DefaultRetention}
	known, err := wlrcache.Ensure(context.Background(), c, ref, policy, nil, l)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	decision := wlrcache.Decision{Outcome: sustainv1alpha1.OutcomeComputed, Recs: recs}
	if _, err := wlrcache.Record(context.Background(), c, known, decision, at, l); err != nil {
		t.Fatalf("Record: %v", err)
	}
}

// basicOngoingPolicy is a minimal Ongoing-mode Deployment policy that
// matches all namespaces. p95 for both CPU and memory.
func basicOngoingPolicy(name string) *sustainv1alpha1.Policy {
	mode := sustainv1alpha1.UpdateModeOngoing
	p95 := int32(95)
	return &sustainv1alpha1.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: sustainv1alpha1.PolicySpec{
			RightSizing: sustainv1alpha1.RightSizingSpec{
				Update: sustainv1alpha1.UpdateSpec{
					Types: sustainv1alpha1.UpdateTypes{Deployment: &mode},
				},
				ResourcesConfigs: sustainv1alpha1.ResourcesConfigs{
					CPU:    sustainv1alpha1.ResourceConfig{Window: "168h", Requests: sustainv1alpha1.ResourceRequestsConfig{Percentile: &p95}},
					Memory: sustainv1alpha1.ResourceConfig{Window: "168h", Requests: sustainv1alpha1.ResourceRequestsConfig{Percentile: &p95}},
				},
			},
		},
	}
}

// sendAdmission wraps a Pod into an AdmissionReview, runs it through the
// webhook handler's ServeHTTP, and returns the parsed AdmissionResponse.
func sendAdmission(t *testing.T, h *whhandler.Handler, pod *corev1.Pod) *admissionv1.AdmissionResponse {
	t.Helper()

	raw, err := json.Marshal(pod)
	if err != nil {
		t.Fatalf("marshal pod: %v", err)
	}
	review := &admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
		Request: &admissionv1.AdmissionRequest{
			UID:       "test-uid",
			Namespace: pod.Namespace,
			Name:      pod.Name,
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: raw},
		},
	}
	body, err := json.Marshal(review)
	if err != nil {
		t.Fatalf("marshal review: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mutate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("webhook HTTP status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var out admissionv1.AdmissionReview
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatalf("decode admission response: %v", err)
	}
	if out.Response == nil {
		t.Fatal("no Response in AdmissionReview")
	}
	return out.Response
}
