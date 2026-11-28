package workload

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func reqs(cpu, mem string) corev1.ResourceList {
	rl := corev1.ResourceList{}
	if cpu != "" {
		rl[corev1.ResourceCPU] = resource.MustParse(cpu)
	}
	if mem != "" {
		rl[corev1.ResourceMemory] = resource.MustParse(mem)
	}
	return rl
}

func TestContainerChange(t *testing.T) {
	cases := []struct {
		name    string
		current corev1.ResourceRequirements
		rec     ContainerRecommendation
		// upsize is the upsize threshold, none when unset.
		upsize Thresholds
		want   podChange
	}{
		{
			name:    "exact match cpu+mem requests",
			current: corev1.ResourceRequirements{Requests: reqs("100m", "64Mi")},
			rec:     ContainerRecommendation{CPURequest: qtyp("100m"), MemoryRequest: qtyp("64Mi")},
			want:    noChange,
		},
		{
			name:    "empty rec is no-op match",
			current: corev1.ResourceRequirements{Requests: reqs("100m", "64Mi")},
			rec:     ContainerRecommendation{},
			want:    noChange,
		},
		{
			name:    "off by one milli cpu request",
			current: corev1.ResourceRequirements{Requests: reqs("100m", "")},
			rec:     ContainerRecommendation{CPURequest: qtyp("101m")},
			want:    requestChange,
		},
		{
			// Unset request vs explicit zero rec: unset reads as zero, so applying
			// a zero request is a no-op → match.
			name:    "unset request vs zero rec matches",
			current: corev1.ResourceRequirements{},
			rec:     ContainerRecommendation{CPURequest: qtyp("0")},
			want:    noChange,
		},
		{
			name:    "unset request vs nonzero rec differs",
			current: corev1.ResourceRequirements{},
			rec:     ContainerRecommendation{CPURequest: qtyp("100m")},
			want:    requestChange,
		},
		{
			// Unset limit vs explicit zero limit rec: both numerically zero → match.
			name:    "unset limit vs zero rec matches",
			current: corev1.ResourceRequirements{},
			rec:     ContainerRecommendation{CPULimit: qtyp("0")},
			want:    noChange,
		},
		{
			name:    "unset limit vs nonzero rec differs",
			current: corev1.ResourceRequirements{},
			rec:     ContainerRecommendation{CPULimit: qtyp("500m")},
			want:    nonEvictingChange,
		},
		{
			name:    "limit matches",
			current: corev1.ResourceRequirements{Limits: reqs("500m", "")},
			rec:     ContainerRecommendation{CPULimit: qtyp("500m")},
			want:    noChange,
		},
		{
			name:    "limit drift",
			current: corev1.ResourceRequirements{Limits: reqs("", "512Mi")},
			rec:     ContainerRecommendation{MemoryLimit: qtyp("1Gi")},
			want:    nonEvictingChange,
		},
		{
			// RemoveCPULimit with a limit still present → applying deletes it → mismatch.
			name:    "remove limit when present differs",
			current: corev1.ResourceRequirements{Limits: reqs("500m", "")},
			rec:     ContainerRecommendation{RemoveCPULimit: true},
			want:    nonEvictingChange,
		},
		{
			// RemoveCPULimit with no limit present → no-op → match.
			name:    "remove limit when absent matches",
			current: corev1.ResourceRequirements{},
			rec:     ContainerRecommendation{RemoveCPULimit: true},
			want:    noChange,
		},
		{
			// RemoveCPULimit with an explicit zero limit present → deleting a
			// zero-valued key leaves the value at zero → no-op → match. This is
			// the exact unset-vs-explicit-zero boundary the consolidation fixes.
			name:    "remove limit when present-but-zero matches",
			current: corev1.ResourceRequirements{Limits: reqs("0", "")},
			rec:     ContainerRecommendation{RemoveCPULimit: true},
			want:    noChange,
		},
		{
			// CPU differs, memory matches: should be a mismatch (CPU-only drift).
			name:    "cpu-only drift",
			current: corev1.ResourceRequirements{Requests: reqs("100m", "64Mi")},
			rec:     ContainerRecommendation{CPURequest: qtyp("200m"), MemoryRequest: qtyp("64Mi")},
			want:    requestChange,
		},
		{
			// Memory differs, CPU matches: mismatch (memory-only drift).
			name:    "memory-only drift",
			current: corev1.ResourceRequirements{Requests: reqs("100m", "64Mi")},
			rec:     ContainerRecommendation{CPURequest: qtyp("100m"), MemoryRequest: qtyp("128Mi")},
			want:    requestChange,
		},
		{
			// Equal quantities written differently (1000m == 1) still match.
			name:    "equivalent forms match",
			current: corev1.ResourceRequirements{Requests: reqs("1000m", "")},
			rec:     ContainerRecommendation{CPURequest: qtyp("1")},
			want:    noChange,
		},
		{
			// Applying would raise the recommended limit back to the running
			// request, which changes nothing: the container is at target, or
			// the patcher would resize or evict it on every pass.
			name:    "limit below the running request matches once raised",
			current: reqsRR("500m", "", "500m", ""),
			rec:     ContainerRecommendation{CPULimit: qtyp("400m")},
			want:    noChange,
		},
		{
			name:    "a request rising above the kept limit is a request change",
			current: reqsRR("100m", "", "200m", ""),
			rec:     ContainerRecommendation{CPURequest: qtyp("300m")},
			want:    requestChange,
		},
		{
			name:    "a limit lowered to the running request changes limits alone",
			current: reqsRR("500m", "", "800m", ""),
			rec:     ContainerRecommendation{CPULimit: qtyp("400m")},
			want:    nonEvictingChange,
		},
		{
			name:    "a request rising by less than the minimum increase never evicts",
			current: reqsRR("100m", "", "", ""),
			rec:     ContainerRecommendation{CPURequest: qtyp("109m")},
			upsize:  bands5,
			want:    nonEvictingChange,
		},
		{
			name:    "a request rising by the minimum increase is a request change",
			current: reqsRR("100m", "", "", ""),
			rec:     ContainerRecommendation{CPURequest: qtyp("110m")},
			upsize:  bands5,
			want:    requestChange,
		},
		{
			name:    "a request rising by less than the percentage never evicts",
			current: reqsRR("1000m", "", "", ""),
			rec:     ContainerRecommendation{CPURequest: qtyp("1049m")},
			upsize:  bands5,
			want:    nonEvictingChange,
		},
		{
			name:    "a request rising by the percentage is a request change",
			current: reqsRR("1000m", "", "", ""),
			rec:     ContainerRecommendation{CPURequest: qtyp("1050m")},
			upsize:  bands5,
			want:    requestChange,
		},
		{
			name:    "a memory request rising by less than its own minimum never evicts",
			current: reqsRR("", "100Mi", "", ""),
			rec:     ContainerRecommendation{MemoryRequest: qtyp("114Mi")},
			upsize:  bands5,
			want:    nonEvictingChange,
		},
		{
			name:    "a memory request rising by its own minimum is a request change",
			current: reqsRR("", "100Mi", "", ""),
			rec:     ContainerRecommendation{MemoryRequest: qtyp("115Mi")},
			upsize:  bands5,
			want:    requestChange,
		},
		{
			name:    "one small and one large increase are a request change",
			current: reqsRR("100m", "100Mi", "", ""),
			rec:     ContainerRecommendation{CPURequest: qtyp("101m"), MemoryRequest: qtyp("200Mi")},
			upsize:  bands5,
			want:    requestChange,
		},
		{
			name:    "a small increase with its limit never evicts",
			current: reqsRR("100m", "", "200m", ""),
			rec:     ContainerRecommendation{CPURequest: qtyp("105m"), CPULimit: qtyp("400m")},
			upsize:  bands5,
			want:    nonEvictingChange,
		},
		{
			name:    "a small increase the guard raises the limit for never evicts",
			current: reqsRR("100m", "", "100m", ""),
			rec:     ContainerRecommendation{CPURequest: qtyp("105m")},
			upsize:  bands5,
			want:    nonEvictingChange,
		},
		{
			name:    "a small first request never evicts",
			current: corev1.ResourceRequirements{},
			rec:     ContainerRecommendation{CPURequest: qtyp("5m")},
			upsize:  bands5,
			want:    nonEvictingChange,
		},
		{
			name:    "a decrease is a request change whatever the upsize threshold",
			current: reqsRR("100m", "", "", ""),
			rec:     ContainerRecommendation{CPURequest: qtyp("99m")},
			upsize:  bands5,
			want:    requestChange,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := containerChange(c.current, c.rec, c.upsize); got != c.want {
				t.Errorf("containerChange = %v, want %v", got, c.want)
			}
		})
	}
}

// reqsRR builds a ResourceRequirements from request/limit strings; empty string
// means "leave that key unset".
func reqsRR(cpuReq, memReq, cpuLim, memLim string) corev1.ResourceRequirements {
	r := corev1.ResourceRequirements{Requests: corev1.ResourceList{}, Limits: corev1.ResourceList{}}
	if cpuReq != "" {
		r.Requests[corev1.ResourceCPU] = resource.MustParse(cpuReq)
	}
	if memReq != "" {
		r.Requests[corev1.ResourceMemory] = resource.MustParse(memReq)
	}
	if cpuLim != "" {
		r.Limits[corev1.ResourceCPU] = resource.MustParse(cpuLim)
	}
	if memLim != "" {
		r.Limits[corev1.ResourceMemory] = resource.MustParse(memLim)
	}
	return r
}

// bands5 is the default-shaped threshold: 5% with 10m CPU / 15Mi memory
// floors. tol5 is the default-shaped tolerance, bands5 in both directions.
var (
	bands5 = Thresholds{CPU: Band{Percent: 5, Floor: resource.MustParse("10m")}, Memory: Band{Percent: 5, Floor: resource.MustParse("15Mi")}}
	tol5   = Tolerance{Downsize: bands5, Upsize: bands5}
)

func assertQtyEq(t *testing.T, field string, want, got *resource.Quantity) {
	t.Helper()
	switch {
	case want == nil && got == nil:
	case want == nil && got != nil:
		t.Fatalf("%s: want nil (cleared), got %s", field, got.String())
	case want != nil && got == nil:
		t.Fatalf("%s: want %s, got nil", field, want.String())
	case want.Cmp(*got) != 0:
		t.Fatalf("%s: want %s, got %s", field, want.String(), got.String())
	}
}

func TestClampDecreaseToTolerance(t *testing.T) {
	tests := []struct {
		name       string
		current    corev1.ResourceRequirements
		rec        ContainerRecommendation
		tol        Thresholds
		wantCPUReq *resource.Quantity // nil => expect cleared
		wantMemReq *resource.Quantity
	}{
		{name: "cpu increase always kept", current: reqsRR("100m", "", "", ""), rec: ContainerRecommendation{CPURequest: qtyp("110m")}, tol: bands5, wantCPUReq: qtyp("110m")},
		{name: "cpu small decrease below percent and floor cleared", current: reqsRR("1000m", "", "", ""), rec: ContainerRecommendation{CPURequest: qtyp("995m")}, tol: bands5, wantCPUReq: nil},
		{name: "cpu decrease above percent kept", current: reqsRR("1000m", "", "", ""), rec: ContainerRecommendation{CPURequest: qtyp("900m")}, tol: bands5, wantCPUReq: qtyp("900m")},
		{name: "cpu tiny absolute decrease below floor cleared", current: reqsRR("4m", "", "", ""), rec: ContainerRecommendation{CPURequest: qtyp("2m")}, tol: bands5, wantCPUReq: nil},
		{name: "memory decrease below 15Mi floor cleared", current: reqsRR("", "100Mi", "", ""), rec: ContainerRecommendation{MemoryRequest: qtyp("90Mi")}, tol: bands5, wantMemReq: nil},
		{name: "memory decrease above floor kept", current: reqsRR("", "100Mi", "", ""), rec: ContainerRecommendation{MemoryRequest: qtyp("80Mi")}, tol: bands5, wantMemReq: qtyp("80Mi")},
		{name: "memory large workload percent dominates kept", current: reqsRR("", "2Gi", "", ""), rec: ContainerRecommendation{MemoryRequest: qtyp("1900Mi")}, tol: bands5, wantMemReq: qtyp("1900Mi")},
		{name: "zero tolerance keeps every decrease", current: reqsRR("1000m", "", "", ""), rec: ContainerRecommendation{CPURequest: qtyp("999m")}, tol: Thresholds{}, wantCPUReq: qtyp("999m")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := clampDecreaseToTolerance(tc.current, tc.rec, tc.tol)
			assertQtyEq(t, "cpuReq", tc.wantCPUReq, got.CPURequest)
			if tc.wantMemReq != nil || tc.rec.MemoryRequest != nil {
				assertQtyEq(t, "memReq", tc.wantMemReq, got.MemoryRequest)
			}
		})
	}
}

func TestClampLimitRemovalAlwaysKept(t *testing.T) {
	cur := reqsRR("", "", "200m", "256Mi")
	rec := ContainerRecommendation{RemoveCPULimit: true, RemoveMemoryLimit: true}
	got := clampDecreaseToTolerance(cur, rec, bands5)
	if !got.RemoveCPULimit {
		t.Fatal("cpu limit removal must never be suppressed")
	}
	if !got.RemoveMemoryLimit {
		t.Fatal("memory limit removal must never be suppressed")
	}
}

func TestClampRecsToTolerance(t *testing.T) {
	containers := []corev1.Container{{Name: "app", Resources: reqsRR("1000m", "", "", "")}}

	t.Run("clamps matched container and passes through unmatched", func(t *testing.T) {
		recs := map[string]ContainerRecommendation{
			"app":     {CPURequest: qtyp("995m")}, // sub-threshold decrease -> cleared
			"sidecar": {CPURequest: qtyp("3m")},   // no current -> passes through unchanged
		}
		got := clampRecsToTolerance(containers, recs, bands5)
		if got["app"].CPURequest != nil {
			t.Fatalf("app: want cleared, got %s", got["app"].CPURequest.String())
		}
		if got["sidecar"].CPURequest == nil || got["sidecar"].CPURequest.Cmp(resource.MustParse("3m")) != 0 {
			t.Fatalf("sidecar: want 3m passthrough, got %v", got["sidecar"].CPURequest)
		}
		// input map must not be mutated
		if recs["app"].CPURequest == nil {
			t.Fatal("input recs map was mutated")
		}
	})

	t.Run("empty recs returns same map", func(t *testing.T) {
		recs := map[string]ContainerRecommendation{}
		if got := clampRecsToTolerance(containers, recs, bands5); len(got) != 0 {
			t.Fatalf("want empty, got %d entries", len(got))
		}
	})
}

// containerChange only ever sees a container that exists: planFor skips a
// recommendation for a container the pod does not run.
func TestContainerChange_MissingResourceMaps(t *testing.T) {
	// Current has neither requests nor limits set at all (nil maps).
	current := corev1.ResourceRequirements{}
	// A rec that wants concrete values must report a mismatch.
	rec := ContainerRecommendation{CPURequest: qtyp("100m"), MemoryLimit: qtyp("256Mi")}
	if containerChange(current, rec, Thresholds{}) != requestChange {
		t.Error("expected a request change: nil resource maps vs concrete recommendation")
	}
}

// The plan of a pod of two containers, "app" and "side", each running 100m CPU
// and 100Mi memory: the pod's change is the largest of its containers', and a
// pod is stale only for a request change.
func TestPlanFor_Thresholds(t *testing.T) {
	noUpsize := Tolerance{Downsize: bands5}
	for _, tc := range []struct {
		name string
		tol  Tolerance
		recs map[string]ContainerRecommendation
		want podChange
	}{
		{
			name: "a small increase", tol: tol5,
			recs: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("101m")}},
			want: nonEvictingChange,
		},
		{
			name: "an increase at the threshold", tol: tol5,
			recs: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("110m")}},
			want: requestChange,
		},
		{
			name: "one container's small increase and another's large one", tol: tol5,
			recs: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("101m")}, "side": {CPURequest: qtyp("200m")}},
			want: requestChange,
		},
		{
			name: "small increases in both containers", tol: tol5,
			recs: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("101m")}, "side": {MemoryRequest: qtyp("101Mi")}},
			want: nonEvictingChange,
		},
		{
			name: "a small increase beside a decrease the downsize threshold withholds", tol: tol5,
			recs: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("101m"), MemoryRequest: qtyp("99Mi")}},
			want: nonEvictingChange,
		},
		{
			name: "a small increase beside a decrease past the downsize threshold", tol: tol5,
			recs: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("101m"), MemoryRequest: qtyp("50Mi")}},
			want: requestChange,
		},
		{
			name: "a decrease the downsize threshold withholds", tol: tol5,
			recs: map[string]ContainerRecommendation{"app": {MemoryRequest: qtyp("99Mi")}},
			want: noChange,
		},
		{
			name: "a small increase, the upsize threshold at zero", tol: noUpsize,
			recs: map[string]ContainerRecommendation{"app": {CPURequest: qtyp("101m")}},
			want: requestChange,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "app", Resources: reqsRR("100m", "100Mi", "", "")},
				{Name: "side", Resources: reqsRR("100m", "100Mi", "", "")},
			}}}

			plan := planFor(pod, tc.recs, tc.tol)

			if plan.change != tc.want || plan.stale() != (tc.want == requestChange) {
				t.Errorf("change = %v stale = %v, want %v, stale only for a request change", plan.change, plan.stale(), tc.want)
			}
		})
	}
}
