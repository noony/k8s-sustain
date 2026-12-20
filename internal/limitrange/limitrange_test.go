package limitrange_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/noony/k8s-sustain/internal/limitrange"
)

func cpu(q string) corev1.ResourceList {
	return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(q)}
}

func memory(q string) corev1.ResourceList {
	return corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(q)}
}

func limitRange(namespace, name string, items ...corev1.LimitRangeItem) corev1.LimitRange {
	return corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       corev1.LimitRangeSpec{Limits: items},
	}
}

func container(items ...corev1.LimitRangeItem) corev1.LimitRange {
	for i := range items {
		items[i].Type = corev1.LimitTypeContainer
	}
	return limitRange("prod", "containers", items...)
}

func wantQuantity(t *testing.T, what string, got *resource.Quantity, want string) {
	t.Helper()
	switch {
	case want == "" && got != nil:
		t.Errorf("%s = %s, want none", what, got)
	case want != "" && (got == nil || got.Cmp(resource.MustParse(want)) != 0):
		t.Errorf("%s = %v, want %s", what, got, want)
	}
}

func wantBound(t *testing.T, what string, got limitrange.Bound, minQ, maxQ, ratio, defaultRequest, defaultLimit string) {
	t.Helper()
	wantQuantity(t, what+" min", got.Min, minQ)
	wantQuantity(t, what+" max", got.Max, maxQ)
	wantQuantity(t, what+" ratio", got.MaxLimitRequestRatio, ratio)
	wantQuantity(t, what+" default request", got.DefaultRequest, defaultRequest)
	wantQuantity(t, what+" default limit", got.DefaultLimit, defaultLimit)
}

// Several LimitRanges bound a container together: the highest min, the lowest
// max and the lowest ratio, and of their defaults the lowest limit and the
// highest request.
func TestOf_TakesTheTightestOfEveryLimitRange(t *testing.T) {
	got := limitrange.Of([]corev1.LimitRange{
		container(corev1.LimitRangeItem{
			Min: cpu("100m"), Max: cpu("4"), MaxLimitRequestRatio: cpu("4"), DefaultRequest: cpu("200m"), Default: cpu("2"),
		}),
		container(
			corev1.LimitRangeItem{Min: cpu("250m"), Max: cpu("8"), DefaultRequest: cpu("500m"), Default: cpu("1")},
			corev1.LimitRangeItem{Max: cpu("2"), MaxLimitRequestRatio: cpu("1500m")},
		),
	})

	wantBound(t, "cpu", got.Of(corev1.ResourceCPU), "250m", "2", "1500m", "500m", "1")
	if _, ok := got[corev1.ResourceMemory]; ok {
		t.Errorf("memory = %+v, want no bound: no LimitRange names it", got[corev1.ResourceMemory])
	}
	wantBound(t, "memory", got.Of(corev1.ResourceMemory), "", "", "", "", "")
}

// Default limits differ only between LimitRanges: where two default
// different ones, which a container gets is not defined, so a container
// declaring none has an undefined limit. Within one LimitRange the last
// item's default is the one applied, and LimitRanges defaulting the same
// limit, or one alone, leave nothing undefined.
func TestOf_SaysWhenDefaultLimitsDiffer(t *testing.T) {
	bare := corev1.Container{Name: "app"}
	declaring := corev1.Container{Name: "app", Resources: corev1.ResourceRequirements{Limits: cpu("4")}}
	cases := []struct {
		name        string
		ranges      []corev1.LimitRange
		wantDefault string
		wantDiffers bool
	}{
		{"two LimitRanges defaulting different limits", []corev1.LimitRange{
			container(corev1.LimitRangeItem{Default: cpu("2")}), container(corev1.LimitRangeItem{Default: cpu("1")}),
		}, "1", true},
		{"two LimitRanges defaulting the same limit", []corev1.LimitRange{
			container(corev1.LimitRangeItem{Default: cpu("1")}), container(corev1.LimitRangeItem{Default: cpu("1000m")}),
		}, "1", false},
		{"one LimitRange defaulting, one not", []corev1.LimitRange{
			container(corev1.LimitRangeItem{Default: cpu("2")}), container(corev1.LimitRangeItem{Min: cpu("100m")}),
		}, "2", false},
		{"one LimitRange whose items default different limits", []corev1.LimitRange{
			container(corev1.LimitRangeItem{Default: cpu("1")}, corev1.LimitRangeItem{Default: cpu("2")}),
		}, "2", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := limitrange.Of(tc.ranges)

			b := got.Of(corev1.ResourceCPU)
			wantQuantity(t, "default limit", b.DefaultLimit, tc.wantDefault)
			if b.DefaultLimitDiffers != tc.wantDiffers {
				t.Errorf("DefaultLimitDiffers = %v, want %v", b.DefaultLimitDiffers, tc.wantDiffers)
			}
			if undefined := got.LimitUndefined(bare, corev1.ResourceCPU); undefined != tc.wantDiffers {
				t.Errorf("the limit of a container declaring none is undefined: %v, want %v", undefined, tc.wantDiffers)
			}
			if got.LimitUndefined(declaring, corev1.ResourceCPU) || got.LimitUndefined(bare, corev1.ResourceMemory) {
				t.Error("a declared limit, or one no LimitRange defaults, is undefined; want neither")
			}
		})
	}
}

// Only type: Container items bound a container, and only for CPU and memory.
func TestOf_CountsOnlyContainerItemsOfCPUAndMemory(t *testing.T) {
	got := limitrange.Of([]corev1.LimitRange{limitRange("prod", "mixed",
		corev1.LimitRangeItem{Type: corev1.LimitTypePod, Max: cpu("1"), Min: memory("1Gi")},
		corev1.LimitRangeItem{Type: corev1.LimitTypePersistentVolumeClaim, Max: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		corev1.LimitRangeItem{Type: corev1.LimitTypeContainer, Max: corev1.ResourceList{
			corev1.ResourceMemory:           resource.MustParse("512Mi"),
			corev1.ResourceEphemeralStorage: resource.MustParse("1Gi"),
		}},
	)})

	if len(got) != 1 {
		t.Fatalf("bounds = %+v, want memory's alone", got)
	}
	wantBound(t, "memory", got.Of(corev1.ResourceMemory), "", "512Mi", "", "", "")
}

func TestOf_NoLimitRangeBoundsNothing(t *testing.T) {
	if got := limitrange.Of(nil); len(got) != 0 {
		t.Errorf("bounds = %+v, want none", got)
	}
}

// A ratio below 1 is one the apiserver never stores; it is not a bound.
func TestOf_IgnoresARatioBelowOne(t *testing.T) {
	got := limitrange.Of([]corev1.LimitRange{container(corev1.LimitRangeItem{MaxLimitRequestRatio: cpu("0")})})

	if len(got) != 0 {
		t.Errorf("bounds = %+v, want none", got)
	}
}

// A container is completed as the apiserver completes it, on a copy: the
// container it was given keeps what it declared.
func TestDefaulted_CompletesACopy(t *testing.T) {
	bounds := limitrange.Of([]corev1.LimitRange{container(corev1.LimitRangeItem{
		DefaultRequest: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
		Default:        corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("256Mi")},
	})})
	declared := corev1.Container{Name: "app", Resources: corev1.ResourceRequirements{
		Requests: cpu("250m"),
		Limits:   memory("128Mi"),
	}}
	before := *declared.DeepCopy()

	got := bounds.Defaulted(declared)

	if !equality.Semantic.DeepEqual(declared, before) {
		t.Errorf("the declared container = %+v, want it left as %+v", declared.Resources, before.Resources)
	}
	wantQuantity(t, "cpu request", ptrTo(got.Resources.Requests[corev1.ResourceCPU]), "250m")
	wantQuantity(t, "cpu limit", ptrTo(got.Resources.Limits[corev1.ResourceCPU]), "1")
	wantQuantity(t, "memory limit", ptrTo(got.Resources.Limits[corev1.ResourceMemory]), "128Mi")
	if q, ok := got.Resources.Requests[corev1.ResourceMemory]; ok {
		t.Errorf("memory request = %s, want none: a declared limit is its request before the namespace's defaults apply", q.String())
	}
}

func TestDefaulted_ANamespaceWithoutDefaultsCompletesNothing(t *testing.T) {
	bounds := limitrange.Of([]corev1.LimitRange{container(corev1.LimitRangeItem{MaxLimitRequestRatio: cpu("2")})})

	got := bounds.Defaulted(corev1.Container{Name: "app"})

	if got.Resources.Requests != nil || got.Resources.Limits != nil {
		t.Errorf("resources = %+v, want none", got.Resources)
	}
}

func ptrTo(q resource.Quantity) *resource.Quantity { return &q }

func TestAdmitsRatio(t *testing.T) {
	two := limitrange.Bound{MaxLimitRequestRatio: ptrTo(resource.MustParse("2"))}
	cases := []struct {
		name           string
		bound          limitrange.Bound
		limit, request string
		want           bool
	}{
		{"at the ratio", two, "1", "500m", true},
		{"a millicore over", two, "1001m", "500m", false},
		{"under it", two, "512Mi", "512Mi", true},
		{"no request", two, "1", "0", false},
		{"no ratio", limitrange.Bound{}, "64", "1m", true},
		{"a fractional ratio", limitrange.Bound{MaxLimitRequestRatio: ptrTo(resource.MustParse("1500m"))}, "150Mi", "100Mi", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.bound.AdmitsRatio(resource.MustParse(tc.limit), resource.MustParse(tc.request)); got != tc.want {
				t.Errorf("AdmitsRatio(%s, %s) = %v, want %v", tc.limit, tc.request, got, tc.want)
			}
		})
	}
}

// The reader lists the namespace it is asked for at every read, so a
// LimitRange created since the last one is honoured, and a failed List is the
// read's error.
func TestReader(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	prod := container(corev1.LimitRangeItem{Max: cpu("2")})
	other := limitRange("staging", "containers", corev1.LimitRangeItem{Type: corev1.LimitTypeContainer, Max: cpu("1")})
	var failing error
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&prod, &other).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, w client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if failing != nil {
				return failing
			}
			return w.List(ctx, list, opts...)
		},
	}).Build()
	r := limitrange.NewReader(c)
	ctx := context.Background()

	got, err := r.ForNamespace(ctx, "prod")
	if err != nil {
		t.Fatalf("ForNamespace: %v", err)
	}
	wantBound(t, "prod cpu", got.Of(corev1.ResourceCPU), "", "2", "", "", "")

	tighter := limitRange("prod", "tighter", corev1.LimitRangeItem{Type: corev1.LimitTypeContainer, Max: cpu("500m")})
	if err := c.Create(ctx, &tighter); err != nil {
		t.Fatalf("create: %v", err)
	}
	if got, err = r.ForNamespace(ctx, "prod"); err != nil {
		t.Fatalf("ForNamespace: %v", err)
	}
	wantBound(t, "prod cpu after a new LimitRange", got.Of(corev1.ResourceCPU), "", "500m", "", "", "")

	if got, err = r.ForNamespace(ctx, "empty"); err != nil || len(got) != 0 {
		t.Errorf("a namespace without a LimitRange = %+v, %v; want no bounds", got, err)
	}

	failing = errors.New("limitranges is forbidden")
	if got, err = r.ForNamespace(ctx, "prod"); err == nil || got != nil || !strings.Contains(err.Error(), "limitranges is forbidden") {
		t.Errorf("a failed List = %+v, %v; want its error and no bounds", got, err)
	}
}
