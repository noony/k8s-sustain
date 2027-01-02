// Package quota answers whether a namespace's ResourceQuotas have room for a
// pod, by the rule the apiserver applies when the pod is created or resized.
package quota

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	podresources "k8s.io/component-helpers/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Room is what the ResourceQuotas of one namespace leave for its pods' CPU and
// memory. Each method names the first quota that refuses what it is asked, and
// is empty when none does.
type Room struct {
	quotas []corev1.ResourceQuota
}

// RoomIn reads the Room of namespace.
func RoomIn(ctx context.Context, c client.Reader, namespace string) (Room, error) {
	var list corev1.ResourceQuotaList
	if err := c.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return Room{}, fmt.Errorf("listing ResourceQuotas: %w", err)
	}
	return RoomOf(list.Items), nil
}

// RoomOf is the Room quotas leave, all of one namespace.
func RoomOf(quotas []corev1.ResourceQuota) Room { return Room{quotas: quotas} }

// Unlimited reports whether no quota limits the namespace: every pod fits.
func (r Room) Unlimited() bool { return len(r.quotas) == 0 }

// ForNew asks for pod beside every pod the quotas already charge.
func (r Room) ForNew(pod *corev1.Pod) string {
	return r.refusing(pod, func(*corev1.ResourceQuota) (asked, freed corev1.ResourceList) {
		return charged(pod), nil
	})
}

// ForResize asks for after in place of before, one pod resized. Only what
// grows is asked for, so a decrease fits whatever the quotas hold.
func (r Room) ForResize(before, after *corev1.Pod) string {
	return r.refusing(after, func(q *corev1.ResourceQuota) (asked, freed corev1.ResourceList) {
		asked = charged(after)
		if !matches(q, before) {
			return asked, nil
		}
		was := charged(before)
		for name, v := range asked {
			v.Sub(was[name])
			if v.Sign() < 0 {
				v = resource.Quantity{}
			}
			asked[name] = v
		}
		return asked, nil
	})
}

// ForReplacement asks for replacement once evicted is gone. Unlike a resize, a
// replacement is charged whole: in a namespace over its quota even a smaller
// one is refused.
func (r Room) ForReplacement(evicted, replacement *corev1.Pod) string {
	return r.refusing(replacement, func(q *corev1.ResourceQuota) (asked, freed corev1.ResourceList) {
		if matches(q, evicted) {
			freed = charged(evicted)
		}
		return charged(replacement), freed
	})
}

func (r Room) refusing(pod *corev1.Pod, usage func(*corev1.ResourceQuota) (asked, freed corev1.ResourceList)) string {
	for i := range r.quotas {
		q := &r.quotas[i]
		if !matches(q, pod) {
			continue
		}
		asked, freed := usage(q)
		if refuses(q, pod, asked, freed) {
			return q.Name
		}
	}
	return ""
}

// IsRefusal reports whether err is the apiserver refusing a pod for a
// ResourceQuota.
func IsRefusal(err error) bool {
	if !apierrors.IsForbidden(err) {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "exceeded quota: ") || strings.Contains(msg, "failed quota: ") || strings.Contains(msg, "status unknown for quota: ")
}

// RoomOnly reduces q to what a Room reads.
func RoomOnly(q *corev1.ResourceQuota) *corev1.ResourceQuota {
	return &corev1.ResourceQuota{
		TypeMeta:   q.TypeMeta,
		ObjectMeta: metav1.ObjectMeta{Namespace: q.Namespace, Name: q.Name, UID: q.UID, ResourceVersion: q.ResourceVersion},
		Spec:       corev1.ResourceQuotaSpec{Scopes: q.Spec.Scopes, ScopeSelector: q.Spec.ScopeSelector},
		Status:     q.Status,
	}
}

// tracked are the quota resources a Recommendation can change. The bare names
// are the requests' other spelling.
var tracked = []corev1.ResourceName{
	corev1.ResourceCPU, corev1.ResourceRequestsCPU, corev1.ResourceLimitsCPU,
	corev1.ResourceMemory, corev1.ResourceRequestsMemory, corev1.ResourceLimitsMemory,
}

func refuses(q *corev1.ResourceQuota, pod *corev1.Pod, asked, freed corev1.ResourceList) bool {
	for _, name := range tracked {
		hard, limited := q.Status.Hard[name]
		if !limited {
			continue
		}
		used, known := q.Status.Used[name]
		if !known || !declaredByAll(pod, name) {
			return true
		}
		if ask := asked[name]; !ask.IsZero() {
			total := used.DeepCopy()
			total.Sub(freed[name])
			total.Add(ask)
			if total.Cmp(hard) > 0 {
				return true
			}
		}
	}
	return false
}

// declaredByAll reports whether every container of pod declares what name
// counts, which the apiserver asks of a pod under a quota on CPU or memory
// unless it sets resources for the pod as a whole.
func declaredByAll(pod *corev1.Pod, name corev1.ResourceName) bool {
	if podresources.IsPodLevelResourcesSet(pod) {
		return true
	}
	for _, c := range slices.Concat(pod.Spec.Containers, pod.Spec.InitContainers) {
		if _, ok := counted(c.Resources.Requests, c.Resources.Limits)[name]; !ok {
			return false
		}
	}
	return true
}

// charged is what the quotas count for pod: the larger of what its spec asks
// and what its status says the kubelet gave it, since a decrease frees nothing
// until it is enacted.
func charged(pod *corev1.Pod) corev1.ResourceList {
	opts := podresources.PodResourcesOptions{UseStatusResources: true}
	return counted(podresources.PodRequests(pod, opts), podresources.PodLimits(pod, opts))
}

func counted(requests, limits corev1.ResourceList) corev1.ResourceList {
	out := corev1.ResourceList{}
	set := func(from corev1.ResourceList, name corev1.ResourceName, as ...corev1.ResourceName) {
		if v, ok := from[name]; ok {
			for _, n := range as {
				out[n] = v.DeepCopy()
			}
		}
	}
	set(requests, corev1.ResourceCPU, corev1.ResourceCPU, corev1.ResourceRequestsCPU)
	set(requests, corev1.ResourceMemory, corev1.ResourceMemory, corev1.ResourceRequestsMemory)
	set(limits, corev1.ResourceCPU, corev1.ResourceLimitsCPU)
	set(limits, corev1.ResourceMemory, corev1.ResourceLimitsMemory)
	return out
}

// matches reports whether q counts pod: every one of its scopes selects it.
func matches(q *corev1.ResourceQuota, pod *corev1.Pod) bool {
	for _, scope := range q.Spec.Scopes {
		if !inScope(pod, corev1.ScopedResourceSelectorRequirement{ScopeName: scope, Operator: corev1.ScopeSelectorOpExists}) {
			return false
		}
	}
	if q.Spec.ScopeSelector != nil {
		for _, req := range q.Spec.ScopeSelector.MatchExpressions {
			if !inScope(pod, req) {
				return false
			}
		}
	}
	return true
}

func inScope(pod *corev1.Pod, req corev1.ScopedResourceSelectorRequirement) bool {
	switch req.ScopeName {
	case corev1.ResourceQuotaScopeTerminating:
		return hasDeadline(pod)
	case corev1.ResourceQuotaScopeNotTerminating:
		return !hasDeadline(pod)
	case corev1.ResourceQuotaScopeBestEffort:
		return isBestEffort(pod)
	case corev1.ResourceQuotaScopeNotBestEffort:
		return !isBestEffort(pod)
	case corev1.ResourceQuotaScopePriorityClass:
		return hasPriorityClass(pod, req)
	case corev1.ResourceQuotaScopeCrossNamespacePodAffinity:
		return hasCrossNamespaceAffinity(pod)
	}
	return false
}

func hasDeadline(pod *corev1.Pod) bool {
	return pod.Spec.ActiveDeadlineSeconds != nil && *pod.Spec.ActiveDeadlineSeconds >= 0
}

func isBestEffort(pod *corev1.Pod) bool {
	asks := func(r corev1.ResourceRequirements) bool {
		for _, v := range counted(r.Requests, r.Limits) {
			if v.Sign() > 0 {
				return true
			}
		}
		return false
	}
	if pod.Spec.Resources != nil && asks(*pod.Spec.Resources) {
		return false
	}
	return !slices.ContainsFunc(slices.Concat(pod.Spec.Containers, pod.Spec.InitContainers), func(c corev1.Container) bool {
		return asks(c.Resources)
	})
}

var scopeOperators = map[corev1.ScopeSelectorOperator]selection.Operator{
	corev1.ScopeSelectorOpIn:           selection.In,
	corev1.ScopeSelectorOpNotIn:        selection.NotIn,
	corev1.ScopeSelectorOpExists:       selection.Exists,
	corev1.ScopeSelectorOpDoesNotExist: selection.DoesNotExist,
}

func hasPriorityClass(pod *corev1.Pod, req corev1.ScopedResourceSelectorRequirement) bool {
	r, err := labels.NewRequirement(string(req.ScopeName), scopeOperators[req.Operator], req.Values)
	if err != nil {
		return false
	}
	set := labels.Set{}
	if pod.Spec.PriorityClassName != "" {
		set[string(req.ScopeName)] = pod.Spec.PriorityClassName
	}
	return r.Matches(set)
}

func hasCrossNamespaceAffinity(pod *corev1.Pod) bool {
	a := pod.Spec.Affinity
	if a == nil {
		return false
	}
	var terms []corev1.PodAffinityTerm
	add := func(required []corev1.PodAffinityTerm, preferred []corev1.WeightedPodAffinityTerm) {
		terms = append(terms, required...)
		for _, p := range preferred {
			terms = append(terms, p.PodAffinityTerm)
		}
	}
	if p := a.PodAffinity; p != nil {
		add(p.RequiredDuringSchedulingIgnoredDuringExecution, p.PreferredDuringSchedulingIgnoredDuringExecution)
	}
	if p := a.PodAntiAffinity; p != nil {
		add(p.RequiredDuringSchedulingIgnoredDuringExecution, p.PreferredDuringSchedulingIgnoredDuringExecution)
	}
	return slices.ContainsFunc(terms, func(t corev1.PodAffinityTerm) bool {
		return len(t.Namespaces) > 0 || t.NamespaceSelector != nil
	})
}
