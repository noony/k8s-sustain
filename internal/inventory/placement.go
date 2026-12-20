package inventory

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	rolloutsv1alpha1 "github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/noony/k8s-sustain/internal/capacity"
)

// place gives every member that has pods their placements in place of its
// template's (docs/adr/0019): a pod's spec is the template as admission left
// it, with what a namespace's node selector or a mutating webhook added. A
// pod counts whatever its phase, unless it is terminating, and belongs to the
// member its controller owner chain leads to, by UID: the label selector
// alone is no proof of ownership. Where a pod runs is never read. A Rollout
// without pods that takes its template from another object takes that
// object's placement. DaemonSets and bare pods keep what they were given.
func (b *builder) place(ctx context.Context) error {
	placed := map[types.UID][]capacity.Placement{}
	var throughReplicaSets, throughJobs bool
	for _, id := range b.byKey {
		for _, m := range id.Members {
			if !placedByPods(m.Object) || m.Object.GetUID() == "" {
				continue
			}
			placed[m.Object.GetUID()] = nil
			switch m.Object.(type) {
			case *appsv1.Deployment, *rolloutsv1alpha1.Rollout:
				throughReplicaSets = true
			case *batchv1.CronJob:
				throughJobs = true
			}
		}
	}
	if len(placed) == 0 {
		return nil
	}

	between := func(newList func() client.ObjectList) error {
		return b.list(ctx, newList, func(obj client.Object) error {
			if ref := metav1.GetControllerOf(obj); ref != nil {
				b.controllers[obj.GetUID()] = ref.UID
			}
			return nil
		})
	}
	if throughReplicaSets {
		if err := between(func() client.ObjectList { return &appsv1.ReplicaSetList{} }); err != nil {
			return fmt.Errorf("listing replicasets: %w", err)
		}
	}
	if throughJobs && !b.jobsListed {
		if err := between(func() client.ObjectList { return &batchv1.JobList{} }); err != nil {
			return fmt.Errorf("listing jobs: %w", err)
		}
	}

	pods, err := b.podsInScope(ctx)
	if err != nil {
		return fmt.Errorf("listing pods: %w", err)
	}
	// By name, so a member's placements come in the same order at every
	// snapshot.
	pods = slices.Clone(pods)
	slices.SortFunc(pods, func(a, b *corev1.Pod) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	for _, pod := range pods {
		ref := metav1.GetControllerOf(pod)
		if ref == nil || pod.DeletionTimestamp != nil {
			continue
		}
		owner := ref.UID
		if _, direct := placed[owner]; !direct {
			owner = b.controllers[ref.UID]
		}
		if _, ok := placed[owner]; ok {
			placed[owner] = append(placed[owner], capacity.PlacementOfPod(pod))
		}
	}

	for _, id := range b.byKey {
		for i := range id.Members {
			m := &id.Members[i]
			if fromPods := placed[m.Object.GetUID()]; len(fromPods) > 0 {
				m.Placements, m.PlacedByPods = capacity.Distinct(fromPods), true
				continue
			}
			referred, err := b.referredTemplate(ctx, m.Object)
			if err != nil {
				return err
			}
			if referred != nil {
				m.Placements = []capacity.Placement{capacity.PlacementOf(m.Object.GetNamespace(), &referred.Spec)}
			}
		}
	}
	return nil
}

// placedByPods is false for the kinds whose placement is never read from
// pods: a DaemonSet's variants are fitted to the nodes of their size
// (docs/adr/0016), and a bare pod is its own spec already.
func placedByPods(obj client.Object) bool {
	switch obj.(type) {
	case *appsv1.DaemonSet, *corev1.Pod:
		return false
	}
	return true
}

// referredTemplate is the pod template obj takes from another object in place
// of its own: a Rollout's workloadRef naming a Deployment or a ReplicaSet.
// Nil for every other object, when the object it names is gone, and when it
// names none an object can have: the Rollout CRD validates no part of the
// reference, and a client refuses such a name with an error that would fail
// the whole snapshot for one Rollout.
func (b *builder) referredTemplate(ctx context.Context, obj client.Object) (*corev1.PodTemplateSpec, error) {
	rollout, ok := obj.(*rolloutsv1alpha1.Rollout)
	if !ok || rollout.Spec.WorkloadRef == nil {
		return nil, nil
	}
	ref := rollout.Spec.WorkloadRef
	if ref.Name == "" || len(content.IsPathSegmentName(ref.Name)) != 0 {
		return nil, nil
	}
	key := types.NamespacedName{Namespace: rollout.Namespace, Name: ref.Name}
	var referred client.Object
	var tmpl *corev1.PodTemplateSpec
	switch ref.Kind {
	case "Deployment":
		d := &appsv1.Deployment{}
		referred, tmpl = d, &d.Spec.Template
	case "ReplicaSet":
		rs := &appsv1.ReplicaSet{}
		referred, tmpl = rs, &rs.Spec.Template
	default:
		return nil, nil
	}
	switch err := b.reader.Get(ctx, key, referred); {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("reading %s %s referred to by rollout %s: %w", ref.Kind, key, rollout.Name, err)
	}
	return tmpl, nil
}
