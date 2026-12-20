package capacity_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	"github.com/noony/k8s-sustain/internal/capacity"
)

const (
	gpu       = corev1.ResourceName("nvidia.com/gpu")
	hugePages = corev1.ResourceName("hugepages-2Mi")
	hostname  = "kubernetes.io/hostname"
)

// equipped is a node of zone, Ready for an hour at now, with cpu and memory
// allocatable beside others, which name a resource and its quantity in turn.
func equipped(name, zone, cpu, memory string, others ...string) corev1.Node {
	n := pooled(name, "general", zone, cpu, memory, time.Hour)
	n.Labels[hostname] = name
	for i := 0; i < len(others); i += 2 {
		n.Status.Allocatable[corev1.ResourceName(others[i])] = resource.MustParse(others[i+1])
	}
	return n
}

func asking(name corev1.ResourceName, quantity string) capacity.Placement {
	return capacity.Placement{Requests: corev1.ResourceList{name: resource.MustParse(quantity)}}
}

func mounting(claims ...string) capacity.Placement {
	return capacity.Placement{Namespace: "prod", Claims: claims}
}

// claim is a PersistentVolumeClaim of namespace prod bound to volume, or,
// with no volume, waiting for one of class.
func claim(name, volume, class string) corev1.PersistentVolumeClaim {
	c := corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: name}}
	c.Spec.VolumeName = volume
	if class != "" {
		c.Spec.StorageClassName = ptr.To(class)
	}
	return c
}

// volumeOn is a PersistentVolume usable from the nodes whose label key holds
// one of values.
func volumeOn(name, key string, values ...string) corev1.PersistentVolume {
	pv := corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}}
	pv.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{Required: anyOf(
		corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{in(key, values...)}},
	)}
	return pv
}

func classIn(name string, zones ...string) storagev1.StorageClass {
	c := storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if len(zones) > 0 {
		c.AllowedTopologies = []corev1.TopologySelectorTerm{{
			MatchLabelExpressions: []corev1.TopologySelectorLabelRequirement{{Key: "zone", Values: zones}},
		}}
	}
	return c
}

// Each node of storageNodes offers a CPU of its own, by which a test names
// it, and none offers less of both resources than another, so each candidate
// shows among the offers.
const cpuA, cpuB, cpuGPU, cpuHeld = "15840m", "7920m", "3960m", "1980m"

func storageNodes() ([]corev1.Node, []corev1.Pod) {
	holder := pod("device-plugin-test", "held", "DaemonSet", "0", "0")
	holder.Spec.Containers[0].Resources.Requests[gpu] = resource.MustParse("1")
	return []corev1.Node{
		equipped("a", "a", "16", "8Gi", "ephemeral-storage", "100Gi"),
		equipped("b", "b", "8", "16Gi", "ephemeral-storage", "20Gi"),
		equipped("gpu", "a", "4", "32Gi", "ephemeral-storage", "100Gi", string(gpu), "2", string(hugePages), "1Gi"),
		equipped("held", "b", "2", "64Gi", "ephemeral-storage", "100Gi", string(gpu), "1"),
	}, []corev1.Pod{*holder}
}

func storageFixture() capacity.Storage {
	elsewhere := claim("data", "pv-zone-a", "")
	elsewhere.Namespace = "other"
	unaffine := corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-anywhere"}}
	return capacity.Storage{
		Claims: []corev1.PersistentVolumeClaim{
			claim("data", "pv-zone-b", ""), elsewhere,
			claim("zone-a", "pv-zone-a", ""),
			claim("local", "pv-local", ""),
			claim("network", "pv-anywhere", ""),
			claim("lost-volume", "pv-gone", ""),
			claim("waiting-zonal", "", "zonal-a"),
			claim("waiting-anywhere", "", "anywhere"),
			claim("waiting-classless", "", ""),
			claim("waiting-lost-class", "", "gone"),
		},
		Volumes: []corev1.PersistentVolume{
			volumeOn("pv-zone-a", "zone", "a"), volumeOn("pv-zone-b", "zone", "b"), volumeOn("pv-local", hostname, "gpu"), unaffine,
		},
		Classes: []storagev1.StorageClass{classIn("zonal-a", "a"), classIn("anywhere")},
	}
}

func offeredCPU(c capacity.Candidates) []string {
	var out []string
	for _, o := range c.Offers {
		out = append(out, o.CPU.String())
	}
	return out
}

// A candidate holds what the pod requests of every resource besides CPU and
// memory, once its DaemonSet pods are served and without a margin, and is a
// node the volumes of the pod's claims can be used from: one that satisfies
// the node affinity of each volume a claim is bound to, and, for a claim not
// bound yet, one of the topologies its class allows. A claim, a volume or a
// class that is gone asks nothing.
func TestCandidates_HoldThePodsOtherResourcesAndItsVolumes(t *testing.T) {
	nodes, pods := storageNodes()
	every := []string{cpuA, cpuB, cpuGPU, cpuHeld}
	cases := []struct {
		name string
		pods []capacity.Placement
		want []string
	}{
		{"a pod asking nothing more", []capacity.Placement{{}}, every},
		{"one GPU: not the node without any, nor the one whose DaemonSet pod holds its only one", []capacity.Placement{asking(gpu, "1")}, []string{cpuGPU}},
		{"every GPU of a node: no margin is kept back", []capacity.Placement{asking(gpu, "2")}, []string{cpuGPU}},
		{"more GPUs than any node has", []capacity.Placement{asking(gpu, "3")}, nil},
		{"huge pages", []capacity.Placement{asking(hugePages, "512Mi")}, []string{cpuGPU}},
		{"ephemeral storage", []capacity.Placement{asking(corev1.ResourceEphemeralStorage, "50Gi")}, []string{cpuA, cpuGPU, cpuHeld}},
		{"a resource no node has", []capacity.Placement{asking("example.com/fpga", "1")}, nil},
		{"a volume pinned to a zone, by its own namespace's claim", []capacity.Placement{mounting("data")}, []string{cpuB, cpuHeld}},
		{"a volume pinned to one node", []capacity.Placement{mounting("local")}, []string{cpuGPU}},
		{"two volumes: the nodes both can be used from", []capacity.Placement{mounting("zone-a", "local")}, []string{cpuGPU}},
		{"two volumes no node can use both of", []capacity.Placement{mounting("data", "zone-a")}, nil},
		{"a volume without node affinity", []capacity.Placement{mounting("network")}, every},
		{"a claim waiting for a volume of a class with allowed topologies", []capacity.Placement{mounting("waiting-zonal")}, []string{cpuA, cpuGPU}},
		{"a claim waiting for a volume of a class allowing every topology", []capacity.Placement{mounting("waiting-anywhere")}, every},
		{"a claim waiting for a volume of no class", []capacity.Placement{mounting("waiting-classless")}, every},
		{"a claim waiting for a volume of a class that is gone", []capacity.Placement{mounting("waiting-lost-class")}, every},
		{"a claim that is gone", []capacity.Placement{mounting("gone")}, every},
		{"a claim bound to a volume that is gone", []capacity.Placement{mounting("lost-volume")}, every},
		{
			"a GPU and a volume of the other zone",
			[]capacity.Placement{{Requests: asking(gpu, "1").Requests, Namespace: "prod", Claims: []string{"data"}}},
			nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := capacity.NodesOf(nodes, pods, storageFixture()).Candidates(now, tc.pods...)

			if offers := offeredCPU(got); got.Nodes != len(tc.want) || !slices.Equal(offers, tc.want) {
				t.Errorf("candidates = %d nodes offering %v CPU, want those offering %v", got.Nodes, offers, tc.want)
			}
		})
	}
}

// A placement holds what the pod requests besides CPU and memory, summed as
// the scheduler sums it and with a limit standing for the request a container
// does not declare, and the claims it mounts. A pod template names only the
// claims written in it; a pod also names the claim of each of its generic
// ephemeral volumes.
func TestPlacement_HoldsThePodsOtherRequestsAndItsClaims(t *testing.T) {
	spec := corev1.PodSpec{
		Containers: []corev1.Container{
			{Name: "train", Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
				Limits:   corev1.ResourceList{gpu: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("8Gi")},
			}},
			{Name: "log", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("2Gi")}}},
		},
		InitContainers: []corev1.Container{
			{Name: "fetch", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("10Gi")}}},
		},
		Volumes: []corev1.Volume{
			{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "shared"}}},
			{Name: "again", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "shared"}}},
			{Name: "scratch", VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{}}},
			{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		},
	}
	requests := corev1.ResourceList{gpu: resource.MustParse("2"), corev1.ResourceEphemeralStorage: resource.MustParse("10Gi")}

	template := capacity.PlacementOf("prod", &spec)
	if want := (capacity.Placement{Requests: requests, Namespace: "prod", Claims: []string{"shared"}}); !equality.Semantic.DeepEqual(template, want) {
		t.Errorf("a template's placement = %+v, want %+v", template, want)
	}
	ofPod := capacity.PlacementOfPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "train-0"}, Spec: spec})
	if want := (capacity.Placement{Requests: requests, Namespace: "prod", Claims: []string{"shared", "train-0-scratch"}}); !equality.Semantic.DeepEqual(ofPod, want) {
		t.Errorf("a pod's placement = %+v, want %+v", ofPod, want)
	}

	plain := capacity.PlacementOf("prod", &corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{Requests: resources("1", "1Gi")}}}})
	if !equality.Semantic.DeepEqual(plain, capacity.Placement{}) {
		t.Errorf("the placement of a pod requesting CPU and memory alone and mounting no claim = %+v, want none", plain)
	}
}

// Placements asking the same of a node are one; those that differ in a
// request or a claim are not.
func TestDistinct_KeepsOnePlacementPerAsk(t *testing.T) {
	got := capacity.Distinct([]capacity.Placement{
		mounting("data-0"), asking(gpu, "1"), mounting("data-0"), mounting("data-1"), asking(gpu, "1"), asking(gpu, "2"),
	})

	want := []capacity.Placement{mounting("data-0"), asking(gpu, "1"), mounting("data-1"), asking(gpu, "2")}
	if !equality.Semantic.DeepEqual(got, want) {
		t.Errorf("distinct = %+v, want %+v", got, want)
	}
}

// A list of the storage that fails drops what it would have asked of a node,
// and fails no read: the claims, the volumes and the classes each on their
// own.
func TestReader_AFailedStorageListAsksNothing(t *testing.T) {
	for _, tc := range []struct {
		failing string
		pinned  []string
		waiting []string
	}{
		{failing: "nothing", pinned: []string{cpuB, cpuHeld}, waiting: []string{cpuA, cpuGPU}},
		{failing: "*v1.PersistentVolumeClaimList", pinned: []string{cpuA, cpuB, cpuGPU, cpuHeld}, waiting: []string{cpuA, cpuB, cpuGPU, cpuHeld}},
		{failing: "*v1.PersistentVolumeList", pinned: []string{cpuA, cpuB, cpuGPU, cpuHeld}, waiting: []string{cpuA, cpuGPU}},
		{failing: "*v1.StorageClassList", pinned: []string{cpuB, cpuHeld}, waiting: []string{cpuA, cpuB, cpuGPU, cpuHeld}},
	} {
		t.Run("failing "+tc.failing, func(t *testing.T) {
			nodes, _ := storageNodes()
			fixture := storageFixture()
			c := clusterOf(t)
			for i := range nodes {
				create(t, c, &nodes[i])
			}
			for i := range fixture.Claims {
				create(t, c, &fixture.Claims[i])
			}
			for i := range fixture.Volumes {
				create(t, c, &fixture.Volumes[i])
			}
			for i := range fixture.Classes {
				create(t, c, &fixture.Classes[i])
			}
			c.failingList, c.failing = tc.failing, errors.New("forbidden")
			r := capacity.NewReader(c, clocktesting.NewFakePassiveClock(now))

			for claim, want := range map[string][]string{"data": tc.pinned, "waiting-zonal": tc.waiting} {
				got, err := r.Candidates(context.Background(), now, []capacity.Placement{mounting(claim)})
				if err != nil {
					t.Fatalf("Candidates: %v", err)
				}
				if offers := offeredCPU(got); !slices.Equal(offers, want) {
					t.Errorf("candidates of a pod mounting %s = %v CPU, want %v", claim, offers, want)
				}
			}
		})
	}
}

// A storage list that hangs, as one through an informer that cannot sync
// does, holds the read only for the storage's own deadline, and keeps neither
// the nodes nor the other two lists from answering.
func TestReader_AHangingStorageListHoldsNeitherTheReadNorTheOtherLists(t *testing.T) {
	defer capacity.SetStorageDeadline(50 * time.Millisecond)()
	nodes, _ := storageNodes()
	fixture := storageFixture()
	c := clusterOf(t)
	for i := range nodes {
		create(t, c, &nodes[i])
	}
	for i := range fixture.Claims {
		create(t, c, &fixture.Claims[i])
	}
	for i := range fixture.Volumes {
		create(t, c, &fixture.Volumes[i])
	}
	for i := range fixture.Classes {
		create(t, c, &fixture.Classes[i])
	}
	c.hangingList = "*v1.StorageClassList"
	r := capacity.NewReader(c, clocktesting.NewFakePassiveClock(now))

	began := time.Now()
	pinned, err := r.Candidates(context.Background(), now, []capacity.Placement{mounting("data")})
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("the read took %s, want it held for the storage's deadline only", took)
	}
	if offers := offeredCPU(pinned); !slices.Equal(offers, []string{cpuB, cpuHeld}) {
		t.Errorf("candidates of a pod mounting a bound claim = %v CPU, want the claims and the volumes read: %v", offers, []string{cpuB, cpuHeld})
	}
	waiting, err := r.Candidates(context.Background(), now, []capacity.Placement{mounting("waiting-zonal")})
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if offers := offeredCPU(waiting); len(offers) != 4 {
		t.Errorf("candidates of a pod whose claim waits for a volume = %v CPU, want every node: the classes were not read", offers)
	}
}

// What an informer keeps of the storage is all the candidates read of it.
func TestStorageReducedToWhatIsReadAnswersTheSame(t *testing.T) {
	nodes, pods := storageNodes()
	whole := storageFixture()
	whole.Claims[0].Labels, whole.Claims[0].Spec.AccessModes = map[string]string{"app": "db"}, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	whole.Volumes[0].Spec.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")}
	whole.Classes[0].Provisioner = "example.com/disk"
	var reduced capacity.Storage
	for i := range whole.Claims {
		reduced.Claims = append(reduced.Claims, *capacity.ClaimBindingOnly(&whole.Claims[i]))
	}
	for i := range whole.Volumes {
		reduced.Volumes = append(reduced.Volumes, *capacity.VolumeAffinityOnly(&whole.Volumes[i]))
	}
	for i := range whole.Classes {
		reduced.Classes = append(reduced.Classes, *capacity.ClassTopologiesOnly(&whole.Classes[i]))
	}
	if len(reduced.Claims[0].Labels) != 0 || len(reduced.Claims[0].Spec.AccessModes) != 0 || len(reduced.Volumes[0].Spec.Capacity) != 0 || reduced.Classes[0].Provisioner != "" {
		t.Errorf("reduced storage keeps what nothing reads: %+v, %+v, %+v", reduced.Claims[0], reduced.Volumes[0], reduced.Classes[0])
	}

	for _, c := range whole.Claims {
		ask := capacity.Placement{Namespace: c.Namespace, Claims: []string{c.Name}}
		want := capacity.NodesOf(nodes, pods, whole).Candidates(now, ask)
		got := capacity.NodesOf(nodes, pods, reduced).Candidates(now, ask)
		if !equality.Semantic.DeepEqual(got, want) {
			t.Errorf("candidates of a pod mounting %s/%s from the reduced storage = %+v, want %+v", c.Namespace, c.Name, got, want)
		}
	}
}
