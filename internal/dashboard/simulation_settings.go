package dashboard

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"k8s.io/apimachinery/pkg/api/resource"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
)

// simulationSettings are the settings of a Policy's right-sizing spec that
// shape a Recommendation, as a Simulation runs with them and overrides them;
// how a Recommendation is applied is no part of them.
type simulationSettings struct {
	ResourcesConfigs       sustainv1alpha1.ResourcesConfigs       `json:"resourcesConfigs"`
	AutoscalerCoordination sustainv1alpha1.AutoscalerCoordination `json:"autoscalerCoordination"`
	ExcludeInitContainers  bool                                   `json:"excludeInitContainers"`
	NodeFit                sustainv1alpha1.NodeFit                `json:"nodeFit"`
	DaemonSetSizing        sustainv1alpha1.DaemonSetSizing        `json:"daemonSetSizing"`
	KeepIntegerCPU         bool                                   `json:"keepIntegerCPU"`
}

func settingsOf(spec sustainv1alpha1.RightSizingSpec) simulationSettings {
	return simulationSettings{
		ResourcesConfigs:       spec.ResourcesConfigs,
		AutoscalerCoordination: spec.AutoscalerCoordination,
		ExcludeInitContainers:  spec.ExcludeInitContainers,
		NodeFit:                cmp.Or(spec.NodeFit, sustainv1alpha1.NodeFitLargest),
		DaemonSetSizing:        cmp.Or(spec.DaemonSetSizing, sustainv1alpha1.DaemonSetSizingPerNodeSize),
		KeepIntegerCPU:         spec.KeepIntegerCPU,
	}
}

func (s simulationSettings) rightSizing() sustainv1alpha1.RightSizingSpec {
	return sustainv1alpha1.RightSizingSpec{
		ResourcesConfigs:       s.ResourcesConfigs,
		AutoscalerCoordination: s.AutoscalerCoordination,
		ExcludeInitContainers:  s.ExcludeInitContainers,
		NodeFit:                s.NodeFit,
		DaemonSetSizing:        s.DaemonSetSizing,
		KeepIntegerCPU:         s.KeepIntegerCPU,
	}
}

// settingsError is an override the Policy CRD would reject, attributed to the
// field it is about.
type settingsError struct {
	field, msg string
}

func (e *settingsError) Error() string { return e.field + ": " + e.msg }

// quantityFields are the paths, under a resource, of the settings a Kubernetes
// quantity decodes: a malformed quantity fails its decode without naming the
// field.
var quantityFields = [][]string{
	{"requests", "minAllowed"},
	{"requests", "maxAllowed"},
	{"downsizeThreshold", "minDecrease"},
	{"upsizeThreshold", "minIncrease"},
}

// override merges patch, a JSON merge patch (RFC 7386) of simulationSettings,
// onto s: a key it sets replaces the base's, and a null removes it. The
// merged settings are checked against the Policy CRD's rules, and a rule they
// break is the override's unless s already broke it: the apiserver admitted
// s, maybe before the CRD gained the rule, and the controller computes with it
// all the same.
func (s simulationSettings) override(patch json.RawMessage) (simulationSettings, error) {
	if len(bytes.TrimSpace(patch)) == 0 || bytes.Equal(bytes.TrimSpace(patch), []byte("null")) {
		return s, nil
	}
	if !bytes.HasPrefix(bytes.TrimSpace(patch), []byte("{")) {
		return s, &settingsError{field: "override", msg: "must be a JSON object"}
	}
	base, err := json.Marshal(s)
	if err != nil {
		return s, err
	}
	merged, err := jsonpatch.MergePatch(base, patch)
	if err != nil {
		return s, &settingsError{field: "override", msg: err.Error()}
	}
	if err := checkQuantities(merged); err != nil {
		return s, err
	}
	var out simulationSettings
	dec := json.NewDecoder(bytes.NewReader(merged))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return s, &settingsError{field: "override", msg: err.Error()}
	}
	// A null removes the setting, which then takes the CRD's default.
	out.NodeFit = cmp.Or(out.NodeFit, sustainv1alpha1.NodeFitLargest)
	out.DaemonSetSizing = cmp.Or(out.DaemonSetSizing, sustainv1alpha1.DaemonSetSizingPerNodeSize)
	admitted := s.violations()
	for _, v := range out.violations() {
		if !slices.Contains(admitted, v) {
			return s, &v
		}
	}
	return out, nil
}

func checkQuantities(doc []byte) error {
	var settings struct {
		ResourcesConfigs map[string]map[string]any `json:"resourcesConfigs"`
	}
	if err := json.Unmarshal(doc, &settings); err != nil {
		return &settingsError{field: "override.resourcesConfigs", msg: err.Error()}
	}
	for _, res := range []string{"cpu", "memory"} {
		for _, path := range quantityFields {
			parent, _ := settings.ResourcesConfigs[res][path[0]].(map[string]any)
			v, ok := parent[path[1]].(string)
			if !ok {
				continue
			}
			if _, err := resource.ParseQuantity(v); err != nil {
				field := strings.Join(append([]string{"resourcesConfigs", res}, path...), ".")
				return &settingsError{field: field, msg: fmt.Sprintf("invalid quantity %q", v)}
			}
		}
	}
	return nil
}

// The CRD's rules on a resource's surgeHold.
const surgeHoldMaxLength = 7

var (
	surgeHoldPattern    = regexp.MustCompile(`^(0|[1-9][0-9]*(m|h))$`)
	surgeHoldLongEnough = regexp.MustCompile(`^(0|[5-9]m|[1-9][0-9]+m|[1-9][0-9]*h)$`)
)

// violations lists every rule of the Policy CRD that s breaks. The rules are
// copied from api/v1alpha1's markers; a test holds the copy to every rule the
// generated CRD declares.
func (s simulationSettings) violations() []settingsError {
	out := resourceViolations("resourcesConfigs.cpu", s.ResourcesConfigs.CPU)
	out = append(out, resourceViolations("resourcesConfigs.memory", s.ResourcesConfigs.Memory)...)
	if a := s.AutoscalerCoordination.ReplicaBudgetAnchor; a != nil && (*a < 0 || *a > 1) {
		out = append(out, settingsError{field: "autoscalerCoordination.replicaBudgetAnchor", msg: fmt.Sprintf("%v must be between 0 and 1", *a)})
	}
	if f := s.NodeFit; f != "" && f != sustainv1alpha1.NodeFitLargest && f != sustainv1alpha1.NodeFitDisabled {
		out = append(out, settingsError{field: "nodeFit", msg: fmt.Sprintf("%q must be Largest or Disabled", f)})
	}
	if d := s.DaemonSetSizing; d != "" && d != sustainv1alpha1.DaemonSetSizingPerNodeSize && d != sustainv1alpha1.DaemonSetSizingAllNodes {
		out = append(out, settingsError{field: "daemonSetSizing", msg: fmt.Sprintf("%q must be PerNodeSize or AllNodes", d)})
	}
	if l := s.ResourcesConfigs.CPU.Limits; s.KeepIntegerCPU && !l.EqualsToRequest && !l.KeepLimitRequestRatio {
		out = append(out, settingsError{field: "keepIntegerCPU", msg: "keepIntegerCPU requires the CPU limit strategy to be equalsToRequest or keepLimitRequestRatio"})
	}
	return out
}

func resourceViolations(path string, c sustainv1alpha1.ResourceConfig) []settingsError {
	var out []settingsError
	broken := func(field, format string, args ...any) {
		out = append(out, settingsError{field: path + field, msg: fmt.Sprintf(format, args...)})
	}
	if c.Window != "" && !windowPattern.MatchString(c.Window) {
		broken(".window", "%q must be a duration like 168h or 14d, with no sub-minute unit", c.Window)
	}
	req := c.Requests
	if p := req.Percentile; p != nil && (*p < 1 || *p > 100) {
		broken(".requests.percentile", "%d must be between 1 and 100", *p)
	}
	if h := req.Headroom; h != nil && (*h < 0 || *h > 100) {
		broken(".requests.headroom", "%d must be between 0 and 100", *h)
	}
	if req.MinAllowed != nil && req.MaxAllowed != nil && req.MinAllowed.Cmp(*req.MaxAllowed) > 0 {
		broken(".requests", "minAllowed must be less than or equal to maxAllowed")
	}
	if req.KeepRequest && (req.Headroom != nil || req.Percentile != nil || req.MinAllowed != nil || req.MaxAllowed != nil || req.SurgeHold != "") {
		broken(".requests", "keepRequest cannot be combined with headroom, percentile, minAllowed, maxAllowed, or surgeHold (they have no effect when the request is kept)")
	}
	if h := req.SurgeHold; h != "" {
		switch {
		case len(h) > surgeHoldMaxLength:
			broken(".requests.surgeHold", "%q must be at most %d characters", h, surgeHoldMaxLength)
		case !surgeHoldPattern.MatchString(h):
			broken(".requests.surgeHold", "%q must be 0 or whole minutes or hours, like 30m or 24h", h)
		case !surgeHoldLongEnough.MatchString(h):
			broken(".requests", "surgeHold must be 0 or at least 5m")
		}
	}
	l := c.Limits
	if r := l.RequestsLimitsRatio; r != nil && *r < 1 {
		broken(".limits.requestsLimitsRatio", "%v must be at least 1", *r)
	}
	strategies := 0
	for _, set := range []bool{l.EqualsToRequest, l.KeepLimit, l.KeepLimitRequestRatio, l.NoLimit, l.RequestsLimitsRatio != nil} {
		if set {
			strategies++
		}
	}
	if strategies > 1 {
		broken(".limits", "at most one of equalsToRequest, keepLimit, keepLimitRequestRatio, noLimit, requestsLimitsRatio may be set")
	}
	if w := l.WhenCapped; w != "" && w != sustainv1alpha1.WhenCappedRaise && w != sustainv1alpha1.WhenCappedIgnore {
		broken(".limits.whenCapped", "%q must be Raise or Ignore", w)
	}
	if d := c.DownsizeThreshold; d != nil && d.Percent != nil && (*d.Percent < 0 || *d.Percent > 100) {
		broken(".downsizeThreshold.percent", "%d must be between 0 and 100", *d.Percent)
	}
	if u := c.UpsizeThreshold; u != nil && u.Percent != nil && (*u.Percent < 0 || *u.Percent > 100) {
		broken(".upsizeThreshold.percent", "%d must be between 0 and 100", *u.Percent)
	}
	return out
}
