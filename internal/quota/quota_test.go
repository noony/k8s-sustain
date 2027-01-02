package quota_test

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/noony/k8s-sustain/internal/quota"
)

func list(kv ...string) corev1.ResourceList {
	out := corev1.ResourceList{}
	for i := 0; i < len(kv); i += 2 {
		out[corev1.ResourceName(kv[i])] = resource.MustParse(kv[i+1])
	}
	return out
}

func quotaOf(name string, hard, used corev1.ResourceList, scopes ...corev1.ResourceQuotaScope) corev1.ResourceQuota {
	return corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: name},
		Spec:       corev1.ResourceQuotaSpec{Hard: hard, Scopes: scopes},
		Status:     corev1.ResourceQuotaStatus{Hard: hard, Used: used},
	}
}

func container(requests, limits corev1.ResourceList) corev1.Container {
	return corev1.Container{Name: "app", Resources: corev1.ResourceRequirements{Requests: requests, Limits: limits}}
}

func pod(requests, limits corev1.ResourceList, shape ...func(*corev1.Pod)) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "p"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{container(requests, limits)}},
	}
	for _, f := range shape {
		f(p)
	}
	return p
}

func cpu(q string, shape ...func(*corev1.Pod)) *corev1.Pod { return pod(list("cpu", q), nil, shape...) }

// actuated is a pod whose kubelet still gives it the resources it ran before
// a resize.
func actuated(requests corev1.ResourceList) func(*corev1.Pod) {
	return func(p *corev1.Pod) {
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: "app", AllocatedResources: requests, Resources: &corev1.ResourceRequirements{Requests: requests},
		}}
	}
}

const refused, fits = "q", ""

func TestRoomForNew(t *testing.T) {
	for _, tc := range []struct {
		name   string
		quotas []corev1.ResourceQuota
		pod    *corev1.Pod
		want   string
	}{
		{"no quota", nil, cpu("10"), fits},
		{"exactly the room left", []corev1.ResourceQuota{quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "800m"))}, cpu("200m"), fits},
		{"past the room left", []corev1.ResourceQuota{quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "800m"))}, cpu("201m"), refused},
		{"cpu is requests.cpu", []corev1.ResourceQuota{quotaOf("q", list("cpu", "1"), list("cpu", "800m"))}, cpu("201m"), refused},
		{"memory requests", []corev1.ResourceQuota{quotaOf("q", list("requests.memory", "1Gi"), list("requests.memory", "1000Mi"))}, pod(list("memory", "25Mi"), nil), refused},
		{"memory is requests.memory", []corev1.ResourceQuota{quotaOf("q", list("memory", "1Gi"), list("memory", "1000Mi"))}, pod(list("memory", "24Mi"), nil), fits},
		{"cpu limits", []corev1.ResourceQuota{quotaOf("q", list("limits.cpu", "1"), list("limits.cpu", "0"))}, pod(list("cpu", "1m"), list("cpu", "2")), refused},
		{"memory limits", []corev1.ResourceQuota{quotaOf("q", list("limits.memory", "1Gi"), list("limits.memory", "0"))}, pod(list("memory", "1Mi"), list("memory", "2Gi")), refused},
		{"a resource no Recommendation changes", []corev1.ResourceQuota{quotaOf("q", list("pods", "1"), list("pods", "1"))}, cpu("1"), fits},
		{"a limit the pod does not declare", []corev1.ResourceQuota{quotaOf("q", list("limits.cpu", "10"), list("limits.cpu", "0"))}, cpu("1"), refused},
		{"usage not computed yet", []corev1.ResourceQuota{quotaOf("q", list("requests.cpu", "10"), nil)}, cpu("1"), refused},
		{"nothing asked of a quota overdrawn", []corev1.ResourceQuota{quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "2"))}, cpu("0"), fits},
		{
			"the tightest of two",
			[]corev1.ResourceQuota{quotaOf("roomy", list("requests.cpu", "10"), list("requests.cpu", "0")), quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "900m"))},
			cpu("200m"), refused,
		},
		{
			"overhead is charged",
			[]corev1.ResourceQuota{quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "800m"))},
			cpu("200m", func(p *corev1.Pod) { p.Spec.Overhead = list("cpu", "1m") }), refused,
		},
		{
			"an init container larger than the containers is charged",
			[]corev1.ResourceQuota{quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "800m"))},
			cpu("100m", func(p *corev1.Pod) { p.Spec.InitContainers = []corev1.Container{container(list("cpu", "300m"), nil)} }), refused,
		},
		{
			"a sidecar adds to the containers",
			[]corev1.ResourceQuota{quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "800m"))},
			cpu("150m", func(p *corev1.Pod) {
				sidecar := container(list("cpu", "100m"), nil)
				sidecar.RestartPolicy = ptr.To(corev1.ContainerRestartPolicyAlways)
				p.Spec.InitContainers = []corev1.Container{sidecar}
			}), refused,
		},
		{
			"resources set for the pod as a whole need none per container",
			[]corev1.ResourceQuota{quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "0"))},
			pod(nil, nil, func(p *corev1.Pod) { p.Spec.Resources = &corev1.ResourceRequirements{Requests: list("cpu", "1")} }), fits,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := quota.RoomOf(tc.quotas).ForNew(tc.pod); got != tc.want {
				t.Errorf("refusing quota = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRoomForResize(t *testing.T) {
	atQuota := quotaOf("q", list("requests.cpu", "1", "requests.memory", "1Gi"), list("requests.cpu", "1", "requests.memory", "512Mi"))
	overQuota := quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "3"))
	both := func(c, m string) *corev1.Pod { return pod(list("cpu", c, "memory", m), nil) }
	for _, tc := range []struct {
		name          string
		quota         corev1.ResourceQuota
		before, after *corev1.Pod
		want          string
	}{
		{"an increase at the quota", atQuota, both("500m", "64Mi"), both("501m", "64Mi"), refused},
		{"a decrease at the quota", atQuota, both("500m", "64Mi"), both("100m", "64Mi"), fits},
		{"a decrease over the quota", overQuota, cpu("500m"), cpu("400m"), fits},
		{"only what grows is asked for", atQuota, both("500m", "64Mi"), both("100m", "128Mi"), fits},
		{"what one resource frees does not pay for another", atQuota, both("500m", "64Mi"), both("501m", "1Mi"), refused},
		{
			"back up to what the kubelet still gives the pod", atQuota,
			pod(list("cpu", "100m", "memory", "64Mi"), nil, actuated(list("cpu", "500m", "memory", "64Mi"))),
			pod(list("cpu", "500m", "memory", "64Mi"), nil, actuated(list("cpu", "500m", "memory", "64Mi"))), fits,
		},
		{"a limit taken off a pod the quota wants one of", quotaOf("q", list("limits.cpu", "10"), list("limits.cpu", "1")), pod(list("cpu", "1"), list("cpu", "1")), cpu("1"), refused},
		{
			"a quota the pod enters charges it whole",
			quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "900m"), corev1.ResourceQuotaScopeNotBestEffort),
			cpu("0"), cpu("200m"), refused,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := quota.RoomOf([]corev1.ResourceQuota{tc.quota}).ForResize(tc.before, tc.after); got != tc.want {
				t.Errorf("refusing quota = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRoomForReplacement(t *testing.T) {
	for _, tc := range []struct {
		name    string
		quota   corev1.ResourceQuota
		evicted *corev1.Pod
		next    *corev1.Pod
		want    string
	}{
		{"larger than the room freed", quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "1")), cpu("500m"), cpu("501m"), refused},
		{"as large as the room freed", quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "1")), cpu("500m"), cpu("500m"), fits},
		{"smaller, the quota still overdrawn", quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "3")), cpu("500m"), cpu("400m"), refused},
		{
			"a BestEffort pod frees nothing in the quota its replacement enters",
			quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "900m"), corev1.ResourceQuotaScopeNotBestEffort),
			cpu("0"), cpu("200m"), refused,
		},
		{
			"what the kubelet still gives the pod is freed",
			quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "1")),
			cpu("100m", actuated(list("cpu", "500m"))), cpu("400m"), fits,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := quota.RoomOf([]corev1.ResourceQuota{tc.quota}).ForReplacement(tc.evicted, tc.next); got != tc.want {
				t.Errorf("refusing quota = %q, want %q", got, tc.want)
			}
		})
	}
}

// A quota judges only the pods all of its scopes select.
func TestRoomScopes(t *testing.T) {
	deadline := func(p *corev1.Pod) { p.Spec.ActiveDeadlineSeconds = ptr.To[int64](60) }
	priority := func(class string) func(*corev1.Pod) {
		return func(p *corev1.Pod) { p.Spec.PriorityClassName = class }
	}
	acrossNamespaces := func(p *corev1.Pod) {
		p.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{PodAffinityTerm: corev1.PodAffinityTerm{Namespaces: []string{"other"}}}},
		}}
	}
	withinNamespace := func(p *corev1.Pod) {
		p.Spec.Affinity = &corev1.Affinity{PodAffinity: &corev1.PodAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{TopologyKey: "zone"}},
		}}
	}
	scopes := func(s ...corev1.ResourceQuotaScope) corev1.ResourceQuotaSpec {
		return corev1.ResourceQuotaSpec{Scopes: s}
	}
	priorityClass := func(op corev1.ScopeSelectorOperator, values ...string) corev1.ResourceQuotaSpec {
		return corev1.ResourceQuotaSpec{ScopeSelector: &corev1.ScopeSelector{MatchExpressions: []corev1.ScopedResourceSelectorRequirement{{
			ScopeName: corev1.ResourceQuotaScopePriorityClass, Operator: op, Values: values,
		}}}}
	}
	for _, tc := range []struct {
		name  string
		spec  corev1.ResourceQuotaSpec
		pod   *corev1.Pod
		judge bool
	}{
		{"Terminating, with a deadline", scopes(corev1.ResourceQuotaScopeTerminating), cpu("1", deadline), true},
		{"Terminating, without", scopes(corev1.ResourceQuotaScopeTerminating), cpu("1"), false},
		{"NotTerminating, with a deadline", scopes(corev1.ResourceQuotaScopeNotTerminating), cpu("1", deadline), false},
		{"NotTerminating, without", scopes(corev1.ResourceQuotaScopeNotTerminating), cpu("1"), true},
		{"BestEffort, a pod that requests", scopes(corev1.ResourceQuotaScopeBestEffort), cpu("1"), false},
		{"NotBestEffort, a pod that requests", scopes(corev1.ResourceQuotaScopeNotBestEffort), cpu("1"), true},
		{"NotBestEffort, a pod that only limits", scopes(corev1.ResourceQuotaScopeNotBestEffort), pod(list("cpu", "0"), list("memory", "1Gi")), true},
		{"NotBestEffort, a pod that requests nothing", scopes(corev1.ResourceQuotaScopeNotBestEffort), cpu("0"), false},
		{"PriorityClass, with one", scopes(corev1.ResourceQuotaScopePriorityClass), cpu("1", priority("high")), true},
		{"PriorityClass, without", scopes(corev1.ResourceQuotaScopePriorityClass), cpu("1"), false},
		{"PriorityClass In, the class", priorityClass(corev1.ScopeSelectorOpIn, "high"), cpu("1", priority("high")), true},
		{"PriorityClass In, another", priorityClass(corev1.ScopeSelectorOpIn, "high"), cpu("1", priority("low")), false},
		{"PriorityClass NotIn, another", priorityClass(corev1.ScopeSelectorOpNotIn, "high"), cpu("1", priority("low")), true},
		{"PriorityClass DoesNotExist, without", priorityClass(corev1.ScopeSelectorOpDoesNotExist), cpu("1"), true},
		{"CrossNamespacePodAffinity, across", scopes(corev1.ResourceQuotaScopeCrossNamespacePodAffinity), cpu("1", acrossNamespaces), true},
		{"CrossNamespacePodAffinity, within", scopes(corev1.ResourceQuotaScopeCrossNamespacePodAffinity), cpu("1", withinNamespace), false},
		{"every scope must select it", scopes(corev1.ResourceQuotaScopeNotBestEffort, corev1.ResourceQuotaScopeTerminating), cpu("1"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Full, and short of nothing else: it refuses every pod it judges.
			hard := list("requests.cpu", "1")
			q := corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "q"}, Spec: tc.spec, Status: corev1.ResourceQuotaStatus{Hard: hard}}
			want := fits
			if tc.judge {
				want = refused
			}
			if got := quota.RoomOf([]corev1.ResourceQuota{q}).ForNew(tc.pod); got != want {
				t.Errorf("refusing quota = %q, want %q", got, want)
			}
		})
	}
}

func TestIsRefusal(t *testing.T) {
	forbidden := func(msg string) error {
		return apierrors.NewForbidden(corev1.Resource("pods"), "p", errors.New(msg))
	}
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{forbidden("exceeded quota: compute, requested: requests.cpu=1, used: requests.cpu=1, limited: requests.cpu=1"), true},
		{forbidden("failed quota: compute: must specify limits.cpu for: app"), true},
		{forbidden("status unknown for quota: compute, resources: requests.cpu"), true},
		{forbidden("User \"sa\" cannot patch resource \"pods/resize\""), false},
		{errors.New("exceeded quota: compute"), false},
		{nil, false},
	} {
		if got := quota.IsRefusal(tc.err); got != tc.want {
			t.Errorf("IsRefusal(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestRoomInReadsTheNamespaceAlone(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	full := quotaOf("q", list("requests.cpu", "1"), list("requests.cpu", "1"))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&full).Build()
	for ns, want := range map[string]string{"prod": refused, "staging": fits} {
		room, err := quota.RoomIn(context.Background(), c, ns)
		if err != nil {
			t.Fatal(err)
		}
		if got := room.ForNew(cpu("1")); got != want {
			t.Errorf("%s: refusing quota = %q, want %q", ns, got, want)
		}
	}

	failing := interceptor.NewClient(c, interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
		return errors.New("cache not synced")
	}})
	if _, err := quota.RoomIn(context.Background(), failing, "prod"); err == nil {
		t.Error("a failed list must surface as an error")
	}
}
