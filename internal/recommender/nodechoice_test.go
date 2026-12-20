package recommender_test

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/capacity"
	"github.com/noony/k8s-sustain/internal/inventory"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/recommender/recommendertest"
)

// drawnPod is a random pod of long-running containers and what each of the
// containers the Policy sizes uses: whole millicores and whole MiB, so a
// floor is exactly the usage.
type drawnPod struct {
	id       *inventory.Identity
	spec     sustainv1alpha1.RightSizingSpec
	usage    []recommender.InputsOption
	cpuFloor map[string]int64
	memFloor map[string]int64
	// integer names the containers declaring integer CPU.
	integer map[string]bool
	// unsizedCPU and unsizedMemory are what the containers without usage run
	// with: their limit, the request the apiserver gives them.
	unsizedCPU, unsizedMemory int64
}

func drawPod(r *rand.Rand) drawnPod {
	pod := drawnPod{cpuFloor: map[string]int64{}, memFloor: map[string]int64{}, integer: map[string]bool{}}
	cpu, memory := promclient.ContainerValues{}, promclient.ContainerValues{}
	var containers []corev1.Container
	for i := range 1 + r.IntN(3) {
		name := "c" + strconv.Itoa(i)
		c := corev1.Container{Name: name}
		switch kind := r.IntN(5); {
		case i > 0 && kind == 0:
			limits := corev1.ResourceList{corev1.ResourceCPU: *resource.NewMilliQuantity(int64(100+r.IntN(2000)), resource.DecimalSI)}
			pod.unsizedCPU += limits.Cpu().MilliValue()
			if r.IntN(2) == 0 {
				limits[corev1.ResourceMemory] = *resource.NewQuantity(int64(64+r.IntN(2048))<<20, resource.BinarySI)
				pod.unsizedMemory += limits.Memory().Value()
			}
			c.Resources.Limits = limits
			containers = append(containers, c)
			continue
		case kind <= 2:
			whole := resource.MustParse(strconv.Itoa(1 + r.IntN(4)))
			c.Resources = corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: whole},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: whole},
			}
			pod.integer[name] = true
		}
		milli, mebi := int64(50+r.IntN(4000)), int64(64+r.IntN(8192))
		cpu[name], memory[name] = float64(milli)/1000, float64(mebi<<20)
		pod.cpuFloor[name], pod.memFloor[name] = int64(math.Ceil(cpu[name]*1000)), mebi<<20
		containers = append(containers, c)
	}
	pod.id = &inventory.Identity{Key: fitKey, Containers: containers}
	pod.usage = []recommender.InputsOption{recommender.WithCPUUsage(cpu), recommender.WithMemoryUsage(memory)}

	headrooms := []int32{0, 10, 50, 100}
	rc := func() sustainv1alpha1.ResourceConfig {
		return sustainv1alpha1.ResourceConfig{
			Requests: sustainv1alpha1.ResourceRequestsConfig{Headroom: ptr.To(headrooms[r.IntN(len(headrooms))])},
			Limits:   sustainv1alpha1.ResourceLimitsConfig{EqualsToRequest: true},
		}
	}
	pod.spec = sustainv1alpha1.RightSizingSpec{
		ResourcesConfigs: sustainv1alpha1.ResourcesConfigs{CPU: rc(), Memory: rc()},
		KeepIntegerCPU:   r.IntN(4) > 0,
	}
	return pod
}

// fitted is what the checks read of a pod's Recommendation on some nodes.
type fitted struct {
	res recommender.Result
	// cpu and memory are what the pod asks a node for, the containers the
	// Policy does not size included; unrounded is cpu before the rounding to
	// integer CPU.
	cpu, memory, unrounded int64
	// trimmed says the node fit lowered a request.
	trimmed bool
	// requests renders every request, to tell two Recommendations apart.
	requests string
}

func (pod drawnPod) on(t *testing.T, offers ...capacity.Offer) fitted {
	t.Helper()
	return pod.under(t, pod.spec, offers...)
}

func (pod drawnPod) under(t *testing.T, spec sustainv1alpha1.RightSizingSpec, offers ...capacity.Offer) fitted {
	t.Helper()
	out := fitted{res: computeOn(t, recommendertest.StaticCapacity{Offers: offers}, spec, pod.id, pod.usage...)}
	out.cpu, out.memory, out.unrounded = pod.unsizedCPU, pod.unsizedMemory, pod.unsizedCPU
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for name := range out.res.Recs {
			if !yield(name) {
				return
			}
		}
	}) {
		rec, tr := out.res.Recs[name], out.res.Traces[name]
		out.cpu += rec.CPURequest.MilliValue()
		out.memory += rec.MemoryRequest.Value()
		out.requests += fmt.Sprintf("%s=%v/%v ", name, rec.CPURequest, rec.MemoryRequest)
		before := rec.CPURequest.MilliValue()
		if st, ok := integerCPUStage(tr); ok {
			before = ptr.To(resource.MustParse(st.Facts["from"])).MilliValue()
		}
		out.unrounded += before
		out.trimmed = out.trimmed || slices.Contains(stageNames(tr.CPU.Request), "nodeFit") || slices.Contains(stageNames(tr.Memory.Request), "nodeFit")
	}
	return out
}

func holds(o capacity.Offer, cpu, memory int64) bool {
	return o.CPU.MilliValue() >= cpu && o.Memory.Value() >= memory
}

// Over random pods of one to three containers, some declaring integer CPU and
// some the Policy cannot size, declaring limits alone, and one to three nodes
// they can land on:
//
//   - no request is below what its container uses, and each limit is its
//     request under equalsToRequest;
//   - when a node holds what the pod uses, the pod as recommended fits one of
//     the nodes;
//   - a container declaring integer CPU gets an integer CPU or a recorded
//     bound, and when a node holds the pod with every such container rounded
//     up, each is;
//   - one more node changes nothing unless the pod is then fitted to that
//     node, as if it were the only one: because no node held what the pod
//     uses before, or because the pod keeps on it at least the part it kept
//     of what it wants, give or take the rounding of the shares, and where
//     neither set of nodes trims it, at least as much CPU once rounded.
func TestNodeChoice_HoldsOverRandomPodsAndNodes(t *testing.T) {
	r := rand.New(rand.NewPCG(45, 42))
	var fittedPods, unfitted, moved, roundedUp, stood int
	for n := range 5000 {
		pod := drawPod(r)
		offers := make([]capacity.Offer, 1+r.IntN(3))
		for i := range offers {
			offers[i] = capacity.Offer{
				CPU:    *resource.NewMilliQuantity(int64(500+r.IntN(12000)), resource.DecimalSI),
				Memory: *resource.NewQuantity(int64(256+r.IntN(24*1024))<<20, resource.BinarySI),
			}
		}
		describe := func() string {
			return fmt.Sprintf("draw %d: containers %s, integer CPU %v, headroom %d/%d, floors cpu %v memory %v, offers %v",
				n, renderContainers(pod.id.Containers), pod.spec.KeepIntegerCPU,
				*pod.spec.ResourcesConfigs.CPU.Requests.Headroom, *pod.spec.ResourcesConfigs.Memory.Requests.Headroom, pod.cpuFloor, pod.memFloor, renderOffers(offers))
		}

		got := pod.on(t, offers...)

		floorCPU, floorMemory := pod.unsizedCPU, pod.unsizedMemory
		for name, rec := range got.res.Recs {
			floorCPU += pod.cpuFloor[name]
			floorMemory += pod.memFloor[name]
			if rec.CPURequest.MilliValue() < pod.cpuFloor[name] || rec.MemoryRequest.Value() < pod.memFloor[name] {
				t.Fatalf("%s: %s requests %v and %v, below what it uses", describe(), name, rec.CPURequest, rec.MemoryRequest)
			}
			if rec.CPULimit == nil || rec.CPULimit.Cmp(*rec.CPURequest) != 0 || rec.MemoryLimit == nil || rec.MemoryLimit.Cmp(*rec.MemoryRequest) != 0 {
				t.Fatalf("%s: %s limits %v and %v, want its requests %v and %v", describe(), name, rec.CPULimit, rec.MemoryLimit, rec.CPURequest, rec.MemoryRequest)
			}
		}
		holdsFloors := func(o capacity.Offer) bool { return holds(o, floorCPU, floorMemory) }
		if slices.ContainsFunc(offers, holdsFloors) {
			fittedPods++
			if !slices.ContainsFunc(offers, func(o capacity.Offer) bool { return holds(o, got.cpu, got.memory) }) {
				t.Fatalf("%s: the pod asks for %dm and %d bytes (%s), which no node holds though one holds what it uses", describe(), got.cpu, got.memory, got.requests)
			}
		} else {
			unfitted++
			if got.trimmed {
				t.Fatalf("%s: fitted (%s) though no node holds what the pod uses", describe(), got.requests)
			}
		}

		plain := pod.spec
		plain.KeepIntegerCPU, plain.NodeFit = false, sustainv1alpha1.NodeFitDisabled
		wanted := pod.under(t, plain)
		allRounded := wanted.cpu
		for name, rec := range wanted.res.Recs {
			if pod.integer[name] && pod.spec.KeepIntegerCPU {
				allRounded += (1000 - rec.CPURequest.MilliValue()%1000) % 1000
			}
		}
		everyRoundedFits := slices.ContainsFunc(offers, func(o capacity.Offer) bool { return holdsFloors(o) && holds(o, allRounded, wanted.memory) })
		for name, rec := range got.res.Recs {
			if !pod.integer[name] || !pod.spec.KeepIntegerCPU {
				continue
			}
			st, _ := integerCPUStage(got.res.Traces[name])
			switch integer := rec.CPURequest.MilliValue()%1000 == 0; {
			case !integer && st.Facts["bounded"] == "":
				t.Fatalf("%s: %s requests %v, no integer, and records no bound", describe(), name, rec.CPURequest)
			case !integer:
				stood++
			case rec.CPURequest.MilliValue() > wanted.res.Recs[name].CPURequest.MilliValue():
				roundedUp++
			}
			if up := wanted.res.Recs[name].CPURequest.MilliValue(); everyRoundedFits && rec.CPURequest.MilliValue() != (up+999)/1000*1000 {
				t.Fatalf("%s: %s requests %v, want %dm rounded up: a node holds the pod with every integer CPU rounded up", describe(), name, rec.CPURequest, up)
			}
		}

		if len(offers) == 1 {
			continue
		}
		last := offers[len(offers)-1]
		before, alone := pod.on(t, offers[:len(offers)-1]...), pod.on(t, last)
		if got.requests == before.requests {
			continue
		}
		moved++
		if got.requests != alone.requests {
			t.Fatalf("%s: with the last node %s, without it %s, on it alone %s: want one of the last two", describe(), got.requests, before.requests, alone.requests)
		}
		if !holdsFloors(last) {
			t.Fatalf("%s: the last node changed %s into %s though it does not hold what the pod uses", describe(), before.requests, got.requests)
		}
		if !slices.ContainsFunc(offers[:len(offers)-1], holdsFloors) {
			continue
		}
		part := func(f fitted) float64 {
			return min(float64(f.unrounded)/float64(wanted.cpu), float64(f.memory)/float64(wanted.memory))
		}
		slack := max(3/float64(wanted.cpu), float64(3<<20)/float64(wanted.memory))
		if part(got) < part(before)-slack {
			t.Fatalf("%s: with the last node the pod keeps %.4f of what it wants (%s), without it %.4f (%s)", describe(), part(got), got.requests, part(before), before.requests)
		}
		if !got.trimmed && !before.trimmed && got.cpu < before.cpu {
			t.Fatalf("%s: untrimmed either way, the pod asks for %dm with the last node (%s) and %dm without (%s)", describe(), got.cpu, got.requests, before.cpu, before.requests)
		}
	}
	t.Logf("%d pods a node holds, %d none does, %d moved by one more node, %d requests rounded up, %d left unrounded", fittedPods, unfitted, moved, roundedUp, stood)
	if min(fittedPods, unfitted, moved, roundedUp, stood) == 0 {
		t.Errorf("the draws miss a case: see the counts")
	}
}

func renderContainers(cs []corev1.Container) string {
	out := ""
	for _, c := range cs {
		out += c.Name + renderResources(c.Resources) + " "
	}
	return out
}

func renderOffers(offers []capacity.Offer) string {
	out := ""
	for _, o := range offers {
		out += o.CPU.String() + "/" + o.Memory.String() + " "
	}
	return out
}
