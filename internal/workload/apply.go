package workload

import (
	"context"
	"errors"
	"fmt"
	"slices"

	rolloutsv1alpha1 "github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/maintenance"
)

// ErrRefused is wrapped by every error Apply returns for a member it will not
// touch as it stands: a kind without an apply rule, an object of another
// kind, a member without a UID, a workload without a valid selector. Retrying
// cannot help until the member or the controller changes.
var ErrRefused = errors.New("refused")

// Member is one live object of an identity that a Recommendation is applied
// to. For a workload kind it is the workload object, and only pods whose
// controller ownerRef chain resolves to its UID are touched. A bare-pod
// identity has no owner object: its governed pods are applied together, each
// its own member object.
type Member struct {
	Kind string
	// Object is the workload object. Not read for kind Pod.
	Object client.Object
	// Pods are a bare-pod identity's governed pods. Read only for kind Pod.
	Pods []*corev1.Pod
	// Containers and InitContainers are what the member declares: its pod
	// template's, or a bare-pod identity's union. Apply narrows the
	// Recommendation to them.
	Containers, InitContainers []corev1.Container
}

// RecommendOnly is what makes a member recommend-only, empty when nothing
// does.
type RecommendOnly string

const (
	// RecommendOnlyFlag: the controller's --recommend-only.
	RecommendOnlyFlag RecommendOnly = "flag"
	// RecommendOnlyPolicy: the Policy's rightSizing.recommendOnly.
	RecommendOnlyPolicy RecommendOnly = "policy"
)

// ApplySettings are the Policy's choices for applying to one member.
type ApplySettings struct {
	// RecommendOnly, when set, applies nothing and reads no pod.
	RecommendOnly RecommendOnly
	// DryRun evaluates the member's pods without touching any, so OnCreate can
	// count the pods still waiting for a rollout to pick up the
	// Recommendation.
	DryRun bool
	// Tolerance withholds decreases below the Policy's downsize threshold, and
	// evictions for request increases below its upsize threshold.
	Tolerance Tolerance
	// IgnoreSafeToEvict evicts pods annotated safe-to-evict=false.
	IgnoreSafeToEvict bool
	// EvictLastReady evicts a pod even when that leaves the member with no
	// Ready pod. Unset, such an eviction is withheld (docs/adr/0013).
	EvictLastReady bool
	// Maintenance says how far a running pod may be disturbed at an instant.
	// The zero value allows everything at any time.
	Maintenance maintenance.Schedule
}

// ApplySettingsFor maps policy to its choices for a member of kind.
// recommendOnly is the controller's --recommend-only, which no Policy can
// turn off.
func ApplySettingsFor(policy *sustainv1alpha1.Policy, kind string, recommendOnly bool) ApplySettings {
	rs := policy.Spec.RightSizing
	mode := rs.Update.Types.ModeForKind(kind)
	var why RecommendOnly
	switch {
	case recommendOnly:
		why = RecommendOnlyFlag
	case rs.RecommendOnly:
		why = RecommendOnlyPolicy
	}
	// Windows that cannot be read allow nothing, and the Policy's condition
	// says why.
	windows, _ := maintenance.Of(rs.Update.Maintenance)
	return ApplySettings{
		RecommendOnly: why,
		// Only Ongoing touches running pods; under OnCreate the webhook
		// applies resources at admission.
		DryRun:            mode == nil || *mode != sustainv1alpha1.UpdateModeOngoing,
		Tolerance:         toleranceOf(rs.ResourcesConfigs),
		IgnoreSafeToEvict: rs.Update.Eviction.IgnoreAutoscalerSafeToEvictAnnotations,
		EvictLastReady:    rs.Update.Eviction.LastReadyPod == sustainv1alpha1.LastReadyPodEvict,
		Maintenance:       windows,
	}
}

// ResultKind classifies what one Apply did with a member.
type ResultKind int

const (
	// ResultDone: the member's pods were driven toward the Recommendation,
	// and counted.
	ResultDone ResultKind = iota
	// ResultIdle: there was nothing to apply, no Recommendation for the
	// member's containers or recommend-only. No pod was read.
	ResultIdle
	// ResultCountedOnly: a dry run counted the pods still waiting for the
	// Recommendation, and touched none.
	ResultCountedOnly
	// ResultFailed: a step failed.
	ResultFailed
)

// Step is what applying to a member failed on: the reason its Blocked
// identity reports. Apply fails on StepPatch or StepResize; a caller that
// withholds the apply fails the member on StepPrometheus or StepStore.
type Step string

const (
	// StepPrometheus: the identity's inputs could not be read.
	StepPrometheus Step = "prometheus"
	// StepPatch: listing, resizing or evicting the pods of a kind that
	// evicts.
	StepPatch Step = "patch"
	// StepResize: listing or resizing the pods of an in-place-only kind.
	StepResize Step = "resize"
	// StepStore: the identity's Recommendation could not be stored for the
	// webhook, which the replacement of an evicted pod would read.
	StepStore Step = "store"
)

// Result is what one Apply did with a member.
type Result struct {
	Kind ResultKind
	// Step and Err are the step that failed and why, set for ResultFailed.
	Step Step
	Err  error
	// Pods counts the member's live pods and those still stale after the
	// pass, when Counted: always for ResultDone, and for ResultCountedOnly
	// unless the member's pods could not be listed.
	Pods    PodCounts
	Counted bool
	// Resized and Evicted name the pods resized in place and evicted.
	Resized, Evicted []string
	// Withheld names, per reason, the pods the pass chose not to change, or
	// not in full. It is not a failure.
	Withheld map[Withholding][]string
	// ResizedContainers and EvictedContainers name, sorted, the containers
	// whose resources changed on a pod resized in place and on an evicted one.
	ResizedContainers, EvictedContainers []string
	// Suppressed counts the pods on which the Tolerance withheld a change, by
	// resource and direction.
	Suppressed map[Suppression]int
}

// Withholding is why a pass chose not to make a change a pod calls for.
type Withholding string

const (
	// WithheldLastReady: the eviction would have left the member with no
	// Ready pod (docs/adr/0013).
	WithheldLastReady Withholding = "last-ready"
	// WithheldQuota: the namespace's ResourceQuotas have no room for the pod
	// as it would become (docs/adr/0023).
	WithheldQuota Withholding = "quota"
	// WithheldMaintenance: no maintenance window of the Policy allows the
	// change now, or a part of it (docs/adr/0024).
	WithheldMaintenance Withholding = "maintenance"
)

// Suppression is a change the Tolerance withheld from a pod: a decrease below
// the downsize threshold, or a request increase below the upsize threshold
// that the pass left unapplied, the pod being neither resized nor evicted for
// it.
type Suppression struct {
	Resource  corev1.ResourceName
	Direction Direction
}

// Direction is which way a suppressed change goes.
type Direction string

const (
	Decrease Direction = "decrease"
	Increase Direction = "increase"
)

// Changed counts the pods resized in place or evicted.
func (r Result) Changed() int { return len(r.Resized) + len(r.Evicted) }

func (r *Result) withhold(pod *corev1.Pod, why Withholding) {
	if slices.Contains(r.Withheld[why], pod.Name) {
		return
	}
	if r.Withheld == nil {
		r.Withheld = map[Withholding][]string{}
	}
	r.Withheld[why] = append(r.Withheld[why], pod.Name)
}

func (r *Result) countSuppressed(resource corev1.ResourceName, direction Direction) {
	if r.Suppressed == nil {
		r.Suppressed = map[Suppression]int{}
	}
	r.Suppressed[Suppression{Resource: resource, Direction: direction}]++
}

// Apply drives a member's pods toward rec, the identity's Recommendation,
// narrowed to the containers the member declares. Each pod is judged against
// its own Recommendation, which for a DaemonSet holding variants is the one
// of its node's size (docs/adr/0016): what it is resized to, whether it
// counts stale, and whether it is evidence that replacements arrive healthy.
// Pods are resized in place where the cluster supports it and otherwise
// evicted one at a time, so the webhook injects its Recommendation into the
// replacement, and only while the member has the pods it wants and those
// already carrying theirs are healthy. Unless s says otherwise, the member's
// last Ready pod is not evicted. Pods of in-place-only kinds are never
// evicted.
func (p *Patcher) Apply(ctx context.Context, m Member, rec Recommendation, s ApplySettings) Result {
	logger := log.FromContext(ctx)
	rec = rec.narrowed(m.Containers, m.InitContainers)
	if len(rec.AllNodes) == 0 {
		logger.V(1).Info("no recommendation for the member's containers, nothing to apply")
		return Result{Kind: ResultIdle}
	}
	if s.RecommendOnly != "" {
		logger.Info("recommend-only: applying nothing", "source", s.RecommendOnly, "recommendations", rec.AllNodes, "variants", rec.Variants)
		return Result{Kind: ResultIdle}
	}
	rule, ok := applyRules[m.Kind]
	if !ok {
		return Result{Kind: ResultFailed, Step: StepPatch, Err: fmt.Errorf("%w: no apply rule for kind %q", ErrRefused, m.Kind)}
	}
	step := StepPatch
	if rule.inPlaceOnly {
		step = StepResize
	}
	pods, err := rule.podsOf(ctx, p.client, m)
	var t targets
	if err == nil {
		t, err = p.targetsOf(ctx, rec, pods)
	}
	switch {
	case err != nil && s.DryRun:
		// Not a failure: a dry run touches no pod.
		logger.Info("counting the member's pods failed, pod counts left unchanged", "error", err.Error())
		return Result{Kind: ResultCountedOnly}
	case err != nil:
		return Result{Kind: ResultFailed, Step: step, Err: err}
	case s.DryRun:
		return Result{Kind: ResultCountedOnly, Pods: countPods(pods, t, s.Tolerance, nil), Counted: true}
	}
	logger.V(1).Info("applying recommendations", "recommendations", rec.AllNodes, "variants", rec.Variants)
	var res Result
	if rule.inPlaceOnly {
		res, err = p.resizeInPlaceOnly(ctx, pods, t, s)
	} else {
		res, err = p.recycle(ctx, rule, m, pods, t, s)
	}
	if err != nil {
		res.Kind, res.Step, res.Err = ResultFailed, step, err
		return res
	}
	res.Kind = ResultDone
	return res
}

// applyRule is how Apply treats one kind's members.
type applyRule struct {
	// inPlaceOnly kinds never have a pod evicted: eviction would destroy work
	// nothing redoes. Their running pods are resized in place or left alone.
	inPlaceOnly bool
	podsOf      func(ctx context.Context, c client.Client, m Member) ([]*corev1.Pod, error)
	// desiredPods reads how many pods a member object wants. Every kind that
	// evicts has one: it is what tells a replacement that never arrives from
	// a member that scaled down.
	desiredPods func(obj client.Object) (int, error)
	// overlaps kinds have a pod's replacement created while the pod is still
	// terminating, and charged to the namespace's quotas beside it.
	overlaps bool
}

func (r applyRule) overlapping() applyRule {
	r.overlaps = true
	return r
}

// applyRules holds one rule per kind in SupportedKinds.
var applyRules = map[string]applyRule{
	"Deployment": evicting(
		func(o *appsv1.Deployment) *metav1.LabelSelector { return o.Spec.Selector },
		func(o *appsv1.Deployment) int32 { return ptr.Deref(o.Spec.Replicas, 1) }).overlapping(),
	"StatefulSet": evicting(
		func(o *appsv1.StatefulSet) *metav1.LabelSelector { return o.Spec.Selector },
		func(o *appsv1.StatefulSet) int32 { return ptr.Deref(o.Spec.Replicas, 1) }),
	// A DaemonSet has no replica count: it wants one pod per node it targets.
	"DaemonSet": evicting(
		func(o *appsv1.DaemonSet) *metav1.LabelSelector { return o.Spec.Selector },
		func(o *appsv1.DaemonSet) int32 { return o.Status.DesiredNumberScheduled }),
	"Rollout": evicting(
		func(o *rolloutsv1alpha1.Rollout) *metav1.LabelSelector { return o.Spec.Selector },
		func(o *rolloutsv1alpha1.Rollout) int32 { return ptr.Deref(o.Spec.Replicas, 1) }).overlapping(),
	// Evicting a job pod kills the run; a CronJob's next run gets the
	// Recommendation from the webhook.
	"CronJob": {inPlaceOnly: true, podsOf: cronJobPods},
	// A standalone Job has no next run: resizing its running pod is the only
	// correction after creation.
	"Job": {inPlaceOnly: true, podsOf: jobPods},
	// No controller would recreate an evicted bare pod.
	"Pod": {inPlaceOnly: true, podsOf: barePods},
}

// InPlaceOnly reports whether Apply never evicts a pod of kind, only resizing
// it in place.
func InPlaceOnly(kind string) bool {
	return applyRules[kind].inPlaceOnly
}

// DesiredPods reads how many pods obj, a member of kind, wants. A kind whose
// pods are never evicted has no such count and is refused.
func DesiredPods(kind string, obj client.Object) (int, error) {
	read := applyRules[kind].desiredPods
	if read == nil {
		return 0, fmt.Errorf("%w: no desired pod count for kind %q", ErrRefused, kind)
	}
	return read(obj)
}

// evicting is the rule of a kind whose stale pods are evicted: its pods are
// those its selector matches and it owns, and desired is how many it wants.
func evicting[T client.Object](selectorOf func(T) *metav1.LabelSelector, desired func(T) int32) applyRule {
	return applyRule{
		podsOf: selectedPods(selectorOf),
		desiredPods: func(obj client.Object) (int, error) {
			o, ok := obj.(T)
			if !ok {
				return 0, fmt.Errorf("%w: no desired pod count in a %T", ErrRefused, obj)
			}
			return int(desired(o)), nil
		},
	}
}

// memberObject returns the member's workload object as T. A member without a
// UID is refused: the UID is what tells its pods from a bystander's.
func memberObject[T client.Object](m Member) (T, error) {
	obj, ok := m.Object.(T)
	if !ok {
		var zero T
		return zero, fmt.Errorf("%w: %s member is a %T", ErrRefused, m.Kind, m.Object)
	}
	if obj.GetUID() == "" {
		return obj, fmt.Errorf("%w: %s %s/%s has no UID", ErrRefused, m.Kind, obj.GetNamespace(), obj.GetName())
	}
	return obj, nil
}

// selectedPods lists the pods matching a workload's selector and keeps those
// it owns, so a bystander that merely shares the labels is never touched.
func selectedPods[T client.Object](selectorOf func(T) *metav1.LabelSelector) func(context.Context, client.Client, Member) ([]*corev1.Pod, error) {
	return func(ctx context.Context, c client.Client, m Member) ([]*corev1.Pod, error) {
		obj, err := memberObject[T](m)
		if err != nil {
			return nil, err
		}
		// LabelSelectorAsSelector(nil) matches nothing: the member would look
		// converged while none of its pods was ever considered.
		ls := selectorOf(obj)
		if ls == nil {
			return nil, fmt.Errorf("%w: %s %s/%s has no selector", ErrRefused, m.Kind, obj.GetNamespace(), obj.GetName())
		}
		sel, err := metav1.LabelSelectorAsSelector(ls)
		if err != nil {
			return nil, fmt.Errorf("%w: parsing selector of %s %s/%s: %w", ErrRefused, m.Kind, obj.GetNamespace(), obj.GetName(), err)
		}
		var list corev1.PodList
		if err := c.List(ctx, &list, client.InNamespace(obj.GetNamespace()), client.MatchingLabelsSelector{Selector: sel}); err != nil {
			return nil, fmt.Errorf("listing pods: %w", err)
		}
		logger := log.FromContext(ctx)
		rsOwned := map[string]bool{}
		pods := make([]*corev1.Pod, 0, len(list.Items))
		for i := range list.Items {
			pod := &list.Items[i]
			owned, err := PodOwnedByWorkload(ctx, c, pod, obj.GetUID(), rsOwned)
			if err != nil {
				return nil, fmt.Errorf("resolving owner of pod %s: %w", pod.Name, err)
			}
			if !owned {
				logger.V(1).Info("skipping pod matching selector but not owned by target workload",
					"pod", pod.Name, "targetKind", m.Kind, "targetName", obj.GetName())
				continue
			}
			pods = append(pods, pod)
		}
		return pods, nil
	}
}

func cronJobPods(ctx context.Context, c client.Client, m Member) ([]*corev1.Pod, error) {
	cj, err := memberObject[*batchv1.CronJob](m)
	if err != nil {
		return nil, err
	}
	jobs, err := activeJobsOf(ctx, c, cj)
	if err != nil {
		return nil, fmt.Errorf("listing jobs for cronjob: %w", err)
	}
	var pods []*corev1.Pod
	for i := range jobs {
		jobPods, err := podsOfJob(ctx, c, &jobs[i])
		if err != nil {
			return nil, fmt.Errorf("listing pods for job %s: %w", jobs[i].Name, err)
		}
		pods = append(pods, jobPods...)
	}
	log.FromContext(ctx).V(1).Info("listed cronjob pods", "cronjob", cj.Name, "jobs", len(jobs), "pods", len(pods))
	return pods, nil
}

func jobPods(ctx context.Context, c client.Client, m Member) ([]*corev1.Pod, error) {
	job, err := memberObject[*batchv1.Job](m)
	if err != nil {
		return nil, err
	}
	pods, err := podsOfJob(ctx, c, job)
	if err != nil {
		return nil, fmt.Errorf("listing pods for job %s: %w", job.Name, err)
	}
	return pods, nil
}

// barePods takes the pods the inventory found rather than a selector: the
// owner-name grouping them is an annotation, which no selector can match, and
// the inventory also leaves out pods the Policy does not govern.
func barePods(ctx context.Context, _ client.Client, m Member) ([]*corev1.Pod, error) {
	pods := make([]*corev1.Pod, 0, len(m.Pods))
	for _, pod := range m.Pods {
		if pod.UID == "" {
			return nil, fmt.Errorf("%w: bare pod %s/%s has no UID", ErrRefused, pod.Namespace, pod.Name)
		}
		if ref := metav1.GetControllerOf(pod); ref != nil {
			log.FromContext(ctx).Info("skipping controller-owned pod in a bare-pod identity",
				"pod", pod.Name, "namespace", pod.Namespace, "ownerKind", ref.Kind, "ownerName", ref.Name)
			continue
		}
		pods = append(pods, pod)
	}
	return pods, nil
}
