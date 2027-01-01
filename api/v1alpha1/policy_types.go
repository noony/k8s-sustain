package v1alpha1

import (
	"reflect"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// PolicyAnnotation names the Policy governing a workload. Pods inherit
	// it from the pod template, so the webhook reads the same value.
	//
	// Example: k8s.sustain.io/policy: my-rightsizing-policy
	PolicyAnnotation = "k8s.sustain.io/policy"

	// OwnerNameAnnotation overrides the workload identity derived from the
	// ownerReferences chain: a bare pod becomes kind "Pod" with this name, a
	// pod with a real owner is grouped under this shared identity. The
	// recording rules read it from kube-state-metrics' kube_pod_annotations
	// and carry it as the owner_name label, so the value must be a valid label
	// value (RFC 1123, at most 63 chars); any other value is ignored.
	//
	// Example: k8s.sustain.io/owner-name: etl-daily
	OwnerNameAnnotation = "k8s.sustain.io/owner-name"

	// OptOutAnnotation excludes a workload from a Policy inherited from a less
	// specific level (Namespace, or metadata when the pod template is
	// evaluated). Only the literal string "true" opts out.
	//
	// Example: k8s.sustain.io/opt-out: "true"
	OptOutAnnotation = "k8s.sustain.io/opt-out"

	// WLRPolicyLabel labels each WorkloadRecommendation with the Policy that
	// produced it, so list calls can be scoped server-side.
	WLRPolicyLabel = "k8s.sustain.io/policy"

	// WLRStubLabel marks a WorkloadRecommendation created by the webhook at
	// admission rather than by the controller. Provenance only; nothing reads
	// it to decide behavior.
	WLRStubLabel = "k8s.sustain.io/stub"
)

// UpdateMode defines how resources are updated on a given workload type.
// +kubebuilder:validation:Enum=OnCreate;Ongoing
type UpdateMode string

const (
	UpdateModeOnCreate UpdateMode = "OnCreate"
	UpdateModeOngoing  UpdateMode = "Ongoing"
)

// ResourceRequestsConfig configures how resource requests are computed.
// +kubebuilder:validation:XValidation:rule="!has(self.minAllowed) || !has(self.maxAllowed) || quantity(self.minAllowed).compareTo(quantity(self.maxAllowed)) <= 0",message="minAllowed must be less than or equal to maxAllowed"
// +kubebuilder:validation:XValidation:rule="!(has(self.keepRequest) && self.keepRequest) || (!has(self.headroom) && !has(self.percentile) && !has(self.minAllowed) && !has(self.maxAllowed) && !has(self.surgeHold))",message="keepRequest cannot be combined with headroom, percentile, minAllowed, maxAllowed, or surgeHold (they have no effect when the request is kept)"
// +kubebuilder:validation:XValidation:rule="!has(self.surgeHold) || self.surgeHold.matches('^(0|[5-9]m|[1-9][0-9]+m|[1-9][0-9]*h)$')",message="surgeHold must be 0 or at least 5m"
type ResourceRequestsConfig struct {
	// Headroom adds a safety buffer on top of the computed recommendation (percentage, 0-100).
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	Headroom *int32 `json:"headroom,omitempty"`
	// KeepRequest disables request updates when true.
	// +optional
	KeepRequest bool `json:"keepRequest,omitempty"`
	// MaxAllowed caps the recommended request value.
	// +optional
	MaxAllowed *resource.Quantity `json:"maxAllowed,omitempty"`
	// MinAllowed floors the recommended request value.
	// +optional
	MinAllowed *resource.Quantity `json:"minAllowed,omitempty"`
	// Percentile is the histogram percentile used for the recommendation (e.g. 95); 100 resolves to the maximum sample over the window.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	Percentile *int32 `json:"percentile,omitempty"`
	// SurgeHold is how long the request keeps a level the busiest replica held, once read: for CPU the level held for 9 of the last 11 minutes by pods past their first 10 minutes, for memory its working set. Minutes or hours (e.g. "30m", "24h"), never read as longer than the window; defaults to 24h when unset, and "0" turns it off. A resource the workload's autoscaler targets on averageUtilization gets none.
	// +optional
	// +kubebuilder:validation:Pattern=`^(0|[1-9][0-9]*(m|h))$`
	// +kubebuilder:validation:MaxLength=7
	SurgeHold string `json:"surgeHold,omitempty"`
}

// ResourceLimitsConfig configures how resource limits are set relative to requests.
// +kubebuilder:validation:XValidation:rule="((has(self.equalsToRequest) && self.equalsToRequest) ? 1 : 0) + ((has(self.keepLimit) && self.keepLimit) ? 1 : 0) + ((has(self.keepLimitRequestRatio) && self.keepLimitRequestRatio) ? 1 : 0) + ((has(self.noLimit) && self.noLimit) ? 1 : 0) + (has(self.requestsLimitsRatio) ? 1 : 0) <= 1",message="at most one of equalsToRequest, keepLimit, keepLimitRequestRatio, noLimit, requestsLimitsRatio may be set"
type ResourceLimitsConfig struct {
	// EqualsToRequest sets the limit equal to the computed request.
	// +optional
	EqualsToRequest bool `json:"equalsToRequest,omitempty"`
	// KeepLimit leaves the existing limit unchanged.
	// +optional
	KeepLimit bool `json:"keepLimit,omitempty"`
	// KeepLimitRequestRatio preserves the current limit-to-request ratio.
	// +optional
	KeepLimitRequestRatio bool `json:"keepLimitRequestRatio,omitempty"`
	// NoLimit removes the limit entirely.
	// +optional
	NoLimit bool `json:"noLimit,omitempty"`
	// RequestsLimitsRatio sets the limit as a multiple (>= 1) of the request.
	// +optional
	// +kubebuilder:validation:Minimum=1
	RequestsLimitsRatio *float64 `json:"requestsLimitsRatio,omitempty"`
	// WhenCapped says what a container capped at its limit of the resource gets: its CPU usage at 95% of the limit or more in 4 of the last 5 minutes, or its working set at 90% of its memory limit or more. Raise lifts the limit to at least 1.2 times the highest limit the container was capped at in the last 24h, and never contributes more than twice what it starts from: a limit the container keeps is raised alone, and a limit derived from the request is raised through the request. Ignore leaves the limit to the strategy. Defaults to Raise when unset. A container without a limit is never capped.
	// +optional
	WhenCapped WhenCapped `json:"whenCapped,omitempty"`
}

// WhenCapped says what a container capped at its limit gets (docs/adr/0021).
// +kubebuilder:validation:Enum=Raise;Ignore
type WhenCapped string

const (
	WhenCappedRaise  WhenCapped = "Raise"
	WhenCappedIgnore WhenCapped = "Ignore"
)

// ResourceConfig holds the recommendation configuration for one resource dimension (CPU or memory).
type ResourceConfig struct {
	// Window is the Prometheus duration of the observation window used for recommendation (e.g. "96h").
	// +optional
	// +kubebuilder:validation:Pattern=`^([0-9]+(m|h|d|w|y))+$`
	Window string `json:"window,omitempty"`
	// Requests configures how resource requests are computed.
	// +optional
	Requests ResourceRequestsConfig `json:"requests,omitempty"`
	// Limits configures how resource limits are derived from requests.
	// +optional
	Limits ResourceLimitsConfig `json:"limits,omitempty"`
	// DownsizeThreshold suppresses decreases smaller than max(percent% of current, minDecrease); defaults to 5% and 10m CPU / 15Mi memory when unset.
	// +optional
	DownsizeThreshold *DownsizeThreshold `json:"downsizeThreshold,omitempty"`
	// UpsizeThreshold keeps a pod from being evicted for a request increase smaller than max(percent% of the current request, minIncrease); defaults to 5% and 10m CPU / 15Mi memory when unset. A resize in place applies every increase.
	// +optional
	UpsizeThreshold *UpsizeThreshold `json:"upsizeThreshold,omitempty"`
}

// DownsizeThreshold gates whether a resource decrease is large enough to
// justify recycling a pod.
type DownsizeThreshold struct {
	// Percent is the minimum decrease as a percentage of the current value (default 5).
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	Percent *int32 `json:"percent,omitempty"`
	// MinDecrease is the minimum decrease as an absolute quantity (default 10m for CPU, 15Mi for memory).
	// +optional
	MinDecrease *resource.Quantity `json:"minDecrease,omitempty"`
}

// UpsizeThreshold gates whether a request increase is large enough to justify
// evicting a pod. It gates evictions alone: a pod that can be resized in place
// gets every increase.
type UpsizeThreshold struct {
	// Percent is the minimum increase as a percentage of the current request (default 5).
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	Percent *int32 `json:"percent,omitempty"`
	// MinIncrease is the minimum increase as an absolute quantity (default 10m for CPU, 15Mi for memory).
	// +optional
	MinIncrease *resource.Quantity `json:"minIncrease,omitempty"`
}

// ResourcesConfigs groups CPU and memory recommendation configs.
type ResourcesConfigs struct {
	// CPU holds the recommendation config for CPU resources.
	// +optional
	CPU ResourceConfig `json:"cpu,omitempty"`
	// Memory holds the recommendation config for memory resources.
	// +optional
	Memory ResourceConfig `json:"memory,omitempty"`
}

// LastReadyPodPolicy is what the controller does with an eviction that would
// leave a workload with no Ready pod.
// +kubebuilder:validation:Enum=Keep;Evict
type LastReadyPodPolicy string

const (
	// LastReadyPodKeep withholds the eviction: the pod keeps its resources
	// until it is resized in place or replaced for another reason.
	LastReadyPodKeep LastReadyPodPolicy = "Keep"
	// LastReadyPodEvict evicts the pod, accepting that the workload serves
	// nothing until the replacement is Ready.
	LastReadyPodEvict LastReadyPodPolicy = "Evict"
)

// EvictionPolicy controls eviction-related behaviour during right-sizing.
type EvictionPolicy struct {
	// IgnoreAutoscalerSafeToEvictAnnotations evicts pods even when they carry cluster-autoscaler.kubernetes.io/safe-to-evict: "false".
	// +optional
	IgnoreAutoscalerSafeToEvictAnnotations bool `json:"ignoreAutoscalerSafeToEvictAnnotations,omitempty"`
	// LastReadyPod is what happens to an eviction that would leave the workload with no Ready pod: Keep (the default, also when unset) withholds it, Evict goes ahead. A pod that is not Ready is evicted either way.
	// +optional
	// +kubebuilder:default=Keep
	LastReadyPod LastReadyPodPolicy `json:"lastReadyPod,omitempty"`
}

// AutoscalerCoordination configures HPA/ScaledObject-aware request shaping.
type AutoscalerCoordination struct {
	// Enabled turns on the overhead formula for any resource the autoscaler targets on averageUtilization.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// ReplicaBudgetAnchor is the fraction into [minReplicas, maxReplicas] the workload should sit at steady state (typically 0.10); nil disables replica correction.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1
	ReplicaBudgetAnchor *float64 `json:"replicaBudgetAnchor,omitempty"`
}

// RightSizingSpec defines how resource recommendations are computed and applied.
// +kubebuilder:validation:XValidation:rule="!has(self.keepIntegerCPU) || !self.keepIntegerCPU || (has(self.resourcesConfigs) && has(self.resourcesConfigs.cpu) && has(self.resourcesConfigs.cpu.limits) && ((has(self.resourcesConfigs.cpu.limits.equalsToRequest) && self.resourcesConfigs.cpu.limits.equalsToRequest) || (has(self.resourcesConfigs.cpu.limits.keepLimitRequestRatio) && self.resourcesConfigs.cpu.limits.keepLimitRequestRatio)))",message="keepIntegerCPU requires the CPU limit strategy to be equalsToRequest or keepLimitRequestRatio",fieldPath=".keepIntegerCPU"
type RightSizingSpec struct {
	// Update configures which workload types are reconciled and how.
	// +optional
	Update UpdateSpec `json:"update,omitempty"`
	// ResourcesConfigs holds per-resource-dimension recommendation configs.
	// +optional
	ResourcesConfigs ResourcesConfigs `json:"resourcesConfigs,omitempty"`
	// AutoscalerCoordination configures HPA/ScaledObject-aware request shaping.
	// +optional
	AutoscalerCoordination AutoscalerCoordination `json:"autoscalerCoordination,omitempty"`
	// ExcludeInitContainers skips init containers, including restartable sidecars, for every workload this policy targets.
	// +optional
	ExcludeInitContainers bool `json:"excludeInitContainers,omitempty"`
	// RecommendOnly puts every workload governed by this policy in dry-run; it is ORed with the global --recommend-only flag.
	// +optional
	RecommendOnly bool `json:"recommendOnly,omitempty"`
	// NodeFit keeps a pod's requests within what the largest node the pod can land on holds, never below what its signals read; Disabled leaves them as computed. The nodes a pod can land on are those Ready for 10 minutes, not cordoned, that satisfy its node selector and required node affinity and whose NoSchedule and NoExecute taints it tolerates; with none, nothing is fitted. A DaemonSet is never fitted this way: each of its variants is fitted to the nodes of its own size, and its all-nodes value is left as computed.
	// +optional
	// +kubebuilder:default=Largest
	NodeFit NodeFit `json:"nodeFit,omitempty"`
	// DaemonSetSizing says whether a DaemonSet gets, beside its Recommendation over all nodes, one variant per node size, computed from its pods on nodes of that size. AllNodes computes and stores the all-nodes Recommendation alone, and removes stored variants.
	// +optional
	// +kubebuilder:default=PerNodeSize
	DaemonSetSizing DaemonSetSizing `json:"daemonSetSizing,omitempty"`
	// KeepIntegerCPU rounds to an integer CPU the CPU request of every container declaring one whole number of CPUs, at least 1, as its CPU request and limit: up, or down where maxAllowed, the node fit or a LimitRange stops it, never below what the container uses; a request no integer CPU fits stays as computed. For pods the kubelet's static CPU manager gives exclusive cores.
	// +optional
	KeepIntegerCPU bool `json:"keepIntegerCPU,omitempty"`
}

// NodeFit says which node a Recommendation's requests are fitted to: Largest
// is the largest node the pod can land on (docs/adr/0018).
// +kubebuilder:validation:Enum=Largest;Disabled
type NodeFit string

const (
	NodeFitLargest  NodeFit = "Largest"
	NodeFitDisabled NodeFit = "Disabled"
)

// DaemonSetSizing says which nodes a DaemonSet's Recommendation is computed
// over.
// +kubebuilder:validation:Enum=PerNodeSize;AllNodes
type DaemonSetSizing string

const (
	DaemonSetSizingPerNodeSize DaemonSetSizing = "PerNodeSize"
	DaemonSetSizingAllNodes    DaemonSetSizing = "AllNodes"
)

// UpdateTypes defines the update mode for each supported workload kind.
type UpdateTypes struct {
	// +optional
	// +kubebuilder:validation:Enum=OnCreate;Ongoing
	Deployment *UpdateMode `json:"deployment,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=OnCreate;Ongoing
	StatefulSet *UpdateMode `json:"statefulSet,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=OnCreate;Ongoing
	DaemonSet *UpdateMode `json:"daemonSet,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=OnCreate;Ongoing
	// CronJob never mutates the CronJob spec: OnCreate injects resources at pod admission, Ongoing additionally resizes running job pods in place.
	CronJob *UpdateMode `json:"cronJob,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=OnCreate;Ongoing
	Job *UpdateMode `json:"job,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=OnCreate;Ongoing
	ArgoRollout *UpdateMode `json:"argoRollout,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=OnCreate;Ongoing
	// Pod targets bare pods that opt in via the owner-name annotation: OnCreate injects resources at admission, Ongoing additionally resizes running pods in place (k8s >= 1.33); bare pods are never evicted.
	Pod *UpdateMode `json:"pod,omitempty"`
}

// ModeForKind returns the update mode configured for the given workload
// kind, or nil if the policy does not opt that kind in.
func (t UpdateTypes) ModeForKind(kind string) *UpdateMode {
	switch kind {
	case "Deployment":
		return t.Deployment
	case "StatefulSet":
		return t.StatefulSet
	case "DaemonSet":
		return t.DaemonSet
	case "CronJob":
		return t.CronJob
	case "Job":
		return t.Job
	case "Rollout":
		return t.ArgoRollout
	case "Pod":
		return t.Pod
	}
	return nil
}

// UpdateTypesField returns the JSON name of the UpdateTypes field ModeForKind
// reads for kind, or "" when it reads none. It is derived from ModeForKind,
// so the two cannot disagree.
func UpdateTypesField(kind string) string {
	var t UpdateTypes
	v := reflect.ValueOf(&t).Elem()
	modeType := reflect.TypeFor[*UpdateMode]()
	for i := range v.NumField() {
		if v.Field(i).Type() == modeType {
			v.Field(i).Set(reflect.ValueOf(new(UpdateMode)))
		}
	}
	mode := t.ModeForKind(kind)
	if mode == nil {
		return ""
	}
	for i := range v.NumField() {
		if v.Field(i).Type() == modeType && v.Field(i).Interface() == any(mode) {
			name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
			return name
		}
	}
	return ""
}

// EffectiveRecommendOnly reports whether recommendations for this policy
// must not be applied: the global flag is a master switch ORed with the
// per-policy field. Both injection paths must gate on this.
func (p *Policy) EffectiveRecommendOnly(global bool) bool {
	return global || p.Spec.RightSizing.RecommendOnly
}

// MaintenanceAllow is how far applying a recommendation may disturb a running
// pod. Each value allows what the next one does, and more.
// +kubebuilder:validation:Enum=Everything;ResizeInPlace;IncreaseInPlace
type MaintenanceAllow string

const (
	// MaintenanceAllowEverything allows evictions and every in-place resize.
	MaintenanceAllowEverything MaintenanceAllow = "Everything"
	// MaintenanceAllowResizeInPlace allows the in-place resizes that restart
	// no container.
	MaintenanceAllowResizeInPlace MaintenanceAllow = "ResizeInPlace"
	// MaintenanceAllowIncreaseInPlace allows, of those, the increases alone.
	MaintenanceAllowIncreaseInPlace MaintenanceAllow = "IncreaseInPlace"
)

// Weekday is a day of the week.
// +kubebuilder:validation:Enum=Mon;Tue;Wed;Thu;Fri;Sat;Sun
type Weekday string

// MaintenanceWindow is hours of the week, and what is applied to running pods during them.
// +kubebuilder:validation:XValidation:rule="duration(self.duration) >= duration('5m') && duration(self.duration) <= duration('168h')",message="duration must be at least 5m and at most 168h"
type MaintenanceWindow struct {
	// Days lists the days the window opens on; every day when unset.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=7
	Days []Weekday `json:"days,omitempty"`
	// Start is when the window opens on each of its days, as HH:MM on the wall clock of the time zone.
	// +kubebuilder:validation:Pattern=`^([01][0-9]|2[0-3]):[0-5][0-9]$`
	Start string `json:"start"`
	// Duration is how long it stays open, in minutes or hours on the same wall clock (e.g. "90m", "8h"), from 5m to 168h. It may pass midnight.
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]*(m|h)$`
	// +kubebuilder:validation:MaxLength=6
	Duration string `json:"duration"`
	// Allow is what is applied to running pods while the window is open: Everything (the default, also when unset), ResizeInPlace (the in-place resizes that restart no container) or IncreaseInPlace (the increases among those). When several windows are open, the one that allows the most wins.
	// +optional
	// +kubebuilder:default=Everything
	Allow MaintenanceAllow `json:"allow,omitempty"`
}

// Maintenance says when applying a recommendation may disturb running pods.
// +kubebuilder:validation:XValidation:rule="!has(self.timeZone) || (has(self.windows) && size(self.windows) > 0)",message="timeZone requires windows"
type Maintenance struct {
	// TimeZone is the IANA name of the time zone the windows are read in (e.g. "Europe/Paris"); UTC when unset.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	TimeZone string `json:"timeZone,omitempty"`
	// Windows are the hours during which recommendations are applied to running pods. Outside all of them no running pod is changed; with none, they are applied at any time.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=8
	Windows []MaintenanceWindow `json:"windows,omitempty"`
}

// UpdateSpec defines which workload types are managed and how, plus eviction behaviour.
type UpdateSpec struct {
	// Types lists the workload types and their update modes.
	// +optional
	Types UpdateTypes `json:"types,omitempty"`
	// Eviction controls eviction behaviour during right-sizing.
	// +optional
	Eviction EvictionPolicy `json:"eviction,omitempty"`
	// Maintenance restricts the hours at which running pods are resized or evicted. Pods being created get their recommendation at any time.
	// +optional
	Maintenance *Maintenance `json:"maintenance,omitempty"`
}

// PolicySelector defines which namespaces and workloads a Policy applies to.
type PolicySelector struct {
	// Namespaces is a list of namespaces to target; an empty list targets all namespaces.
	// +optional
	Namespaces []string `json:"namespaces,omitempty"`
	// LabelSelector restricts the set of workloads targeted by this policy to those whose pod template
	// labels (a bare Pod's own labels) it matches; an empty selector matches all. It may not use a label
	// a controller adds to a workload's pods or its pod template, which the controller and
	// the webhook would see on different objects.
	// +optional
	// +kubebuilder:validation:XValidation:rule="!has(self.matchLabels) || !['pod-template-hash', 'rollouts-pod-template-hash', 'controller-revision-hash', 'pod-template-generation', 'statefulset.kubernetes.io/pod-name', 'apps.kubernetes.io/pod-index', 'controller-uid', 'job-name', 'batch.kubernetes.io/controller-uid', 'batch.kubernetes.io/job-name', 'batch.kubernetes.io/job-completion-index'].exists(k, k in self.matchLabels)",message="matchLabels may not use a label a controller adds to pods (pod-template-hash, rollouts-pod-template-hash, controller-revision-hash, pod-template-generation, statefulset.kubernetes.io/pod-name, apps.kubernetes.io/pod-index, controller-uid, job-name, batch.kubernetes.io/controller-uid, batch.kubernetes.io/job-name, batch.kubernetes.io/job-completion-index): the controller matches pod templates and the webhook pods, and they disagree on these labels"
	// +kubebuilder:validation:XValidation:rule="!has(self.matchExpressions) || self.matchExpressions.all(e, !(e.key in ['pod-template-hash', 'rollouts-pod-template-hash', 'controller-revision-hash', 'pod-template-generation', 'statefulset.kubernetes.io/pod-name', 'apps.kubernetes.io/pod-index', 'controller-uid', 'job-name', 'batch.kubernetes.io/controller-uid', 'batch.kubernetes.io/job-name', 'batch.kubernetes.io/job-completion-index']))",message="matchExpressions may not use a label a controller adds to pods (pod-template-hash, rollouts-pod-template-hash, controller-revision-hash, pod-template-generation, statefulset.kubernetes.io/pod-name, apps.kubernetes.io/pod-index, controller-uid, job-name, batch.kubernetes.io/controller-uid, batch.kubernetes.io/job-name, batch.kubernetes.io/job-completion-index): the controller matches pod templates and the webhook pods, and they disagree on these labels"
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`
}

// PolicySpec defines the desired state of a Policy.
type PolicySpec struct {
	// Selector defines which namespaces and workloads this policy applies to.
	// +optional
	Selector PolicySelector `json:"selector,omitempty"`
	// RightSizing configures resource recommendation and application.
	// +optional
	RightSizing RightSizingSpec `json:"rightSizing,omitempty"`
}

// PolicyStatus defines the observed state of a Policy.
type PolicyStatus struct {
	// Conditions represent the latest available observations of the Policy state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// Policy is the Schema for the policies API.
type Policy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PolicySpec   `json:"spec,omitempty"`
	Status PolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// PolicyList contains a list of Policy.
type PolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Policy `json:"items"`
}
