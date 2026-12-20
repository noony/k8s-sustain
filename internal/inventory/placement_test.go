package inventory_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	rolloutsv1alpha1 "github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/capacity"
	"github.com/noony/k8s-sustain/internal/inventory"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

// identified is obj with a UID of its own, which a pod's owner chain leads
// to.
func identified[T client.Object](obj T) T {
	obj.SetUID(types.UID(fmt.Sprintf("%T/%s/%s", obj, obj.GetNamespace(), obj.GetName())))
	return obj
}

func controlledBy(owner client.Object, kind string) []metav1.OwnerReference {
	return []metav1.OwnerReference{{Kind: kind, Name: owner.GetName(), UID: owner.GetUID(), Controller: ptr.To(true)}}
}

// replicaSetOf is a ReplicaSet owner, a Deployment or a Rollout of kind kind,
// controls.
func replicaSetOf(owner client.Object, kind, name string) *appsv1.ReplicaSet {
	return identified(&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: owner.GetNamespace(), Name: name, OwnerReferences: controlledBy(owner, kind),
	}})
}

// podOf is a pod owner, of kind kind, controls, asking for the node pool
// named pool when one is given.
func podOf(owner client.Object, kind, name, pool string) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: owner.GetNamespace(), Name: name, OwnerReferences: controlledBy(owner, kind),
	}}
	if pool != "" {
		pod.Spec.NodeSelector = map[string]string{"pool": pool}
	}
	return pod
}

func onPool(pool string) capacity.Placement {
	return capacity.Placement{NodeSelector: map[string]string{"pool": pool}}
}

func wantPlacements(t *testing.T, snap *inventory.Snapshot, k promclient.WorkloadIdentity, fromPods bool, want ...capacity.Placement) {
	t.Helper()
	m := lookup(t, snap, k).Members[0]
	if !equality.Semantic.DeepEqual(m.Placements, want) || m.PlacedByPods != fromPods {
		t.Errorf("%v placements = %+v (read from pods: %t), want %+v (read from pods: %t)", k, m.Placements, m.PlacedByPods, want, fromPods)
	}
}

// A member without pods carries what its pod template asks of a node, a bare
// pod what its own spec asks: the node selector, the required node affinity
// and the tolerations, and nothing of a preferred affinity.
func TestMembersWithoutPodsCarryWhatTheirTemplateAsksOfANode(t *testing.T) {
	required := &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
		MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}},
	}}}
	tolerations := []corev1.Toleration{{Key: "gpu", Operator: corev1.TolerationOpExists}}
	pinned := corev1.PodSpec{
		NodeSelector: map[string]string{"pool": "gpu"},
		Tolerations:  tolerations,
		Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: required,
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{
				Weight: 1, Preference: corev1.NodeSelectorTerm{MatchExpressions: required.NodeSelectorTerms[0].MatchExpressions},
			}},
		}},
	}
	api := identified(deployment("prod", "api", base, optIn("p"), container("app", "")))
	api.Spec.Template.Spec.NodeSelector, api.Spec.Template.Spec.Tolerations, api.Spec.Template.Spec.Affinity = pinned.NodeSelector, pinned.Tolerations, pinned.Affinity
	run := barePod("prod", "etl-run-1", base, grouped("p", "etl"), container("app", ""))
	run.Spec.NodeSelector, run.Spec.Tolerations, run.Spec.Affinity = pinned.NodeSelector, pinned.Tolerations, pinned.Affinity
	anywhere := identified(deployment("prod", "web", base, optIn("p"), container("app", "")))

	snap := take(t, inventory.Options{}, everyKind("p"), api, run, anywhere)

	want := capacity.Placement{NodeSelector: pinned.NodeSelector, Required: required, Tolerations: tolerations}
	wantPlacements(t, snap, key("prod", "Deployment", "api"), false, want)
	wantPlacements(t, snap, key("prod", "Pod", "etl"), true, want)
	wantPlacements(t, snap, key("prod", "Deployment", "web"), false, capacity.Placement{})
}

// A member with pods carries what they ask of a node in place of its
// template: what admission added to them is part of it. Each distinct ask
// counts once, in the pods' name order, whatever the pod's phase; a
// terminating pod, a pod another object controls and a pod without a
// controller do not count.
func TestMembersWithPodsCarryWhatTheirPodsAskOfANode(t *testing.T) {
	api := identified(deployment("prod", "api", base, optIn("p"), container("app", "")))
	api.Spec.Template.Spec.NodeSelector = map[string]string{"pool": "template"}
	current, previous := replicaSetOf(api, "Deployment", "api-7d9"), replicaSetOf(api, "Deployment", "api-5c4")
	leaving := podOf(current, "ReplicaSet", "api-7d9-zzz", "leaving")
	leaving.DeletionTimestamp, leaving.Finalizers = ptr.To(metav1.NewTime(base)), []string{"example.com/hold"}
	pending := podOf(current, "ReplicaSet", "api-7d9-ccc", "spot")
	pending.Status.Phase = corev1.PodPending

	other := identified(deployment("prod", "other", base, optIn("p"), container("app", "")))
	stray := podOf(replicaSetOf(other, "Deployment", "other-111"), "ReplicaSet", "api-7d9-stray", "stray")
	orphan := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "api-orphan"}, Spec: corev1.PodSpec{NodeSelector: map[string]string{"pool": "orphan"}}}

	db := identified(&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "db"}})
	db.Spec.Template.Annotations = optIn("p")
	db.Spec.Template.Spec.Containers = []corev1.Container{container("app", "")}

	snap := take(t, inventory.Options{}, everyKind("p"), api, current, previous, other, db,
		podOf(current, "ReplicaSet", "api-7d9-bbb", "general"),
		podOf(current, "ReplicaSet", "api-7d9-aaa", "general"),
		podOf(previous, "ReplicaSet", "api-5c4-aaa", "old"),
		pending, leaving, stray, orphan,
		podOf(db, "StatefulSet", "db-0", "disks"),
	)

	wantPlacements(t, snap, key("prod", "Deployment", "api"), true, onPool("old"), onPool("general"), onPool("spot"))
	wantPlacements(t, snap, key("prod", "Deployment", "other"), false, capacity.Placement{})
	wantPlacements(t, snap, key("prod", "StatefulSet", "db"), true, onPool("disks"))
}

// A CronJob's pods are those of its Jobs, finished ones included: a run that
// succeeded asked of a node what the next one will.
func TestACronJobCarriesWhatItsJobsPodsAskOfANode(t *testing.T) {
	nightly := identified(&batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "nightly"}})
	nightly.Spec.JobTemplate.Spec.Template.Annotations = optIn("p")
	nightly.Spec.JobTemplate.Spec.Template.Spec.Containers = []corev1.Container{container("app", "")}
	last := identified(job("prod", "nightly-1", nil, batchv1.JobComplete))
	last.OwnerReferences = controlledBy(nightly, "CronJob")
	done := podOf(last, "Job", "nightly-1-abc", "batch")
	done.Status.Phase = corev1.PodSucceeded

	snap := take(t, inventory.Options{}, everyKind("p"), nightly, last, done)

	wantPlacements(t, snap, key("prod", "CronJob", "nightly"), true, onPool("batch"))
}

// A DaemonSet keeps its template's placement whatever its pods ask: each pod
// of a DaemonSet is pinned to its own node.
func TestADaemonSetKeepsItsTemplatesPlacement(t *testing.T) {
	agent := identified(&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "agent"}})
	agent.Spec.Template.Annotations = optIn("p")
	agent.Spec.Template.Spec.Containers = []corev1.Container{container("app", "")}

	snap := take(t, inventory.Options{}, everyKind("p"), agent, podOf(agent, "DaemonSet", "agent-x", "one-node"))

	wantPlacements(t, snap, key("prod", "DaemonSet", "agent"), false, capacity.Placement{})
}

// A Rollout that takes its template from another object has none of its own:
// with pods it carries what they ask, without it carries what the template it
// refers to asks, and nothing when that object is gone.
func TestARolloutReferringToItsTemplate(t *testing.T) {
	referred := deployment("prod", "api-template", base, nil, container("app", ""))
	referred.Spec.Template.Spec.NodeSelector = map[string]string{"pool": "referred"}
	rollout := func(name string, ref *rolloutsv1alpha1.ObjectRef) *rolloutsv1alpha1.Rollout {
		r := identified(&rolloutsv1alpha1.Rollout{ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: name, Annotations: optIn("p")}})
		r.Spec.WorkloadRef = ref
		return r
	}
	toDeployment := &rolloutsv1alpha1.ObjectRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "api-template"}
	idle := rollout("idle", toDeployment)
	live := rollout("live", toDeployment)
	lost := rollout("lost", &rolloutsv1alpha1.ObjectRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "gone"})
	revision := replicaSetOf(live, "Rollout", "live-6b8")

	snap := take(t, inventory.Options{}, everyKind("p"), referred, idle, live, lost, revision,
		podOf(revision, "ReplicaSet", "live-6b8-aaa", "admitted"))

	wantPlacements(t, snap, key("prod", "Rollout", "idle"), false, onPool("referred"))
	wantPlacements(t, snap, key("prod", "Rollout", "live"), true, onPool("admitted"))
	wantPlacements(t, snap, key("prod", "Rollout", "lost"), false, capacity.Placement{})
}

// A Rollout whose reference names nothing an object can be called reads no
// template and fails no snapshot: nothing validates the reference, and a
// client refuses to ask for such a name.
func TestARolloutReferringToNoObjectFailsNoSnapshot(t *testing.T) {
	unnamed := identified(&rolloutsv1alpha1.Rollout{ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "unnamed", Annotations: optIn("p")}})
	unnamed.Spec.WorkloadRef = &rolloutsv1alpha1.ObjectRef{APIVersion: "apps/v1", Kind: "Deployment"}
	slashed := identified(&rolloutsv1alpha1.Rollout{ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "slashed", Annotations: optIn("p")}})
	slashed.Spec.WorkloadRef = &rolloutsv1alpha1.ObjectRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "other/api"}
	refusing := fake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(everyKind("p"), unnamed, slashed).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == "" || strings.Contains(key.Name, "/") {
					return fmt.Errorf("resource name %q is not one an object can have", key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()

	snap, err := inventory.Take(context.Background(), refusing, inventory.Options{Basis: basis()})
	if err != nil {
		t.Fatalf("Take: %v", err)
	}

	wantPlacements(t, snap, key("prod", "Rollout", "unnamed"), false, capacity.Placement{})
	wantPlacements(t, snap, key("prod", "Rollout", "slashed"), false, capacity.Placement{})
}

// A snapshot narrowed to a Policy that manages neither bare pods nor Jobs
// still reads the pods of the members it holds, and the Jobs that lead a
// CronJob's pods to it.
func TestAPolicysSnapshotReadsItsMembersPods(t *testing.T) {
	policy := managing("p", sustainv1alpha1.UpdateTypes{Deployment: ongoing(), CronJob: ongoing()})
	api := identified(deployment("prod", "api", base, optIn("p"), container("app", "")))
	revision := replicaSetOf(api, "Deployment", "api-7d9")
	nightly := identified(&batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "nightly"}})
	nightly.Spec.JobTemplate.Spec.Template.Annotations = optIn("p")
	nightly.Spec.JobTemplate.Spec.Template.Spec.Containers = []corev1.Container{container("app", "")}
	run := identified(job("prod", "nightly-1", nil))
	run.OwnerReferences = controlledBy(nightly, "CronJob")
	c := fake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(policy, api, revision, nightly, run,
		podOf(revision, "ReplicaSet", "api-7d9-aaa", "spot"), podOf(run, "Job", "nightly-1-abc", "batch")).Build()

	snap, err := inventory.TakeForPolicy(context.Background(), c, policy, basis())
	if err != nil {
		t.Fatalf("TakeForPolicy: %v", err)
	}

	wantPlacements(t, snap, key("prod", "Deployment", "api"), true, onPool("spot"))
	wantPlacements(t, snap, key("prod", "CronJob", "nightly"), true, onPool("batch"))
}

// A member's placements hold the claims its pods mount and what they request
// besides CPU and memory: each replica of a StatefulSet mounts a claim of its
// own, so its placements are as many. Without a pod a member holds only the
// claims its template names: a StatefulSet's are never guessed from its claim
// templates.
func TestMembersCarryTheClaimsTheirPodsMount(t *testing.T) {
	mountingClaim := func(spec *corev1.PodSpec, claim string) {
		spec.Volumes = append(spec.Volumes, corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
		}})
	}
	statefulSet := func(name string) *appsv1.StatefulSet {
		s := identified(&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: name}})
		s.Spec.Template.Annotations = optIn("p")
		s.Spec.Template.Spec.Containers = []corev1.Container{container("app", "")}
		s.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}
		return s
	}
	db, idle := statefulSet("db"), statefulSet("idle")
	replicas := []*corev1.Pod{podOf(db, "StatefulSet", "db-0", ""), podOf(db, "StatefulSet", "db-1", "")}
	for _, pod := range replicas {
		mountingClaim(&pod.Spec, "data-"+pod.Name)
	}
	report := identified(deployment("prod", "report", base, optIn("p"), container("app", "")))
	mountingClaim(&report.Spec.Template.Spec, "shared")
	trainer := identified(deployment("prod", "trainer", base, optIn("p"), container("app", "")))
	trainer.Spec.Template.Spec.Containers[0].Resources.Limits = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}

	snap := take(t, inventory.Options{}, everyKind("p"), db, idle, report, trainer, replicas[0], replicas[1])

	claimed := func(claim string) capacity.Placement {
		return capacity.Placement{Namespace: "prod", Claims: []string{claim}}
	}
	wantPlacements(t, snap, key("prod", "StatefulSet", "db"), true, claimed("data-db-0"), claimed("data-db-1"))
	wantPlacements(t, snap, key("prod", "StatefulSet", "idle"), false, capacity.Placement{})
	wantPlacements(t, snap, key("prod", "Deployment", "report"), false, claimed("shared"))
	wantPlacements(t, snap, key("prod", "Deployment", "trainer"), false,
		capacity.Placement{Requests: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}})
}
