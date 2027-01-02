package v1alpha1_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	structuraldefaulting "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

func policyCRD(t *testing.T) *apiextensions.CustomResourceDefinition {
	t.Helper()
	raw, err := os.ReadFile("../../charts/k8s-sustain/files/crds/k8s.sustain.io_policies.yaml")
	if err != nil {
		t.Fatalf("read CRD: %v", err)
	}
	var v1 apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(raw, &v1); err != nil {
		t.Fatalf("parse CRD: %v", err)
	}
	var crd apiextensions.CustomResourceDefinition
	if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&v1, &crd, nil); err != nil {
		t.Fatalf("convert CRD: %v", err)
	}
	return &crd
}

// The apiserver would accept the generated CRD: its schema is structural and
// every CEL rule compiles within its cost budget.
func TestPolicyCRDPassesTheAPIServersValidation(t *testing.T) {
	crd := policyCRD(t)
	crd.Status.StoredVersions = []string{crd.Spec.Versions[0].Name}
	if errs := validation.ValidateCustomResourceDefinition(context.Background(), crd); len(errs) > 0 {
		t.Fatal(errs.ToAggregate())
	}
}

// controllerAddedLabels are the labels a controller writes on pods, or on a
// Job's pod template, that a selector may not use: the controller matches pod
// templates and the webhook pods, and the two disagree on these.
var controllerAddedLabels = []string{
	"pod-template-hash",
	"rollouts-pod-template-hash",
	"controller-revision-hash",
	"pod-template-generation",
	"statefulset.kubernetes.io/pod-name",
	"apps.kubernetes.io/pod-index",
	"controller-uid",
	"job-name",
	"batch.kubernetes.io/controller-uid",
	"batch.kubernetes.io/job-name",
	"batch.kubernetes.io/job-completion-index",
}

func validatePolicy(t *testing.T, crd *apiextensions.CustomResourceDefinition, policy string) field.ErrorList {
	t.Helper()
	// The conversion hoists the schema of a single version to spec.validation.
	s, err := structuralschema.NewStructural(crd.Spec.Validation.OpenAPIV3Schema)
	if err != nil {
		t.Fatalf("structural schema: %v", err)
	}
	var obj map[string]any
	if err := yaml.Unmarshal([]byte(policy), &obj); err != nil {
		t.Fatalf("parse Policy: %v", err)
	}
	errs, _ := cel.NewValidator(s, true, celconfig.PerCallLimit).
		Validate(context.Background(), field.NewPath(""), s, obj, nil, celconfig.RuntimeCELCostBudget)
	return errs
}

// update.eviction.lastReadyPod takes Keep or Evict alone, and an eviction
// block that leaves it out is stored with Keep.
func TestPolicyLastReadyPodIsKeepOrEvict(t *testing.T) {
	crd := policyCRD(t)
	policy := func(eviction string) map[string]any {
		var obj map[string]any
		doc := "apiVersion: k8s.sustain.io/v1alpha1\nkind: Policy\nmetadata: {name: p}\nspec: {rightSizing: {update: {eviction: " + eviction + "}}}"
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatalf("parse Policy: %v", err)
		}
		return obj
	}
	validator, _, err := apiservervalidation.NewSchemaValidator(crd.Spec.Validation.OpenAPIV3Schema)
	if err != nil {
		t.Fatalf("schema validator: %v", err)
	}
	for value, valid := range map[string]bool{"Keep": true, "Evict": true, "keep": false, "Never": false, `""`: false} {
		t.Run("value "+value, func(t *testing.T) {
			errs := apiservervalidation.ValidateCustomResource(nil, policy("{lastReadyPod: "+value+"}"), validator)
			if valid != (len(errs) == 0) {
				t.Errorf("errors = %v, want valid = %v", errs, valid)
			}
		})
	}

	s, err := structuralschema.NewStructural(crd.Spec.Validation.OpenAPIV3Schema)
	if err != nil {
		t.Fatalf("structural schema: %v", err)
	}
	obj := policy("{ignoreAutoscalerSafeToEvictAnnotations: true}")
	structuraldefaulting.Default(obj, s)
	got, _, err := unstructured.NestedString(obj, "spec", "rightSizing", "update", "eviction", "lastReadyPod")
	if err != nil || got != "Keep" {
		t.Errorf("lastReadyPod left out is stored as %q (err %v), want Keep", got, err)
	}
}

func TestPolicyLabelSelectorRejectsControllerAddedLabels(t *testing.T) {
	crd := policyCRD(t)
	selector := func(s string) string {
		return "apiVersion: k8s.sustain.io/v1alpha1\nkind: Policy\nmetadata: {name: p}\nspec: {selector: {labelSelector: " + s + "}}"
	}
	for _, key := range controllerAddedLabels {
		for form, s := range map[string]string{
			"matchLabels":      `{matchLabels: {tier: web, "` + key + `": x}}`,
			"matchExpressions": `{matchExpressions: [{key: tier, operator: Exists}, {key: "` + key + `", operator: DoesNotExist}]}`,
		} {
			t.Run(form+"/"+key, func(t *testing.T) {
				errs := validatePolicy(t, crd, selector(s))
				if len(errs) != 1 || !strings.Contains(errs[0].Error(), form+" may not use a label") {
					t.Errorf("errors = %v, want %s refused", errs, form)
				}
			})
		}
	}
	for name, s := range map[string]string{
		"empty":                      `{}`,
		"user labels":                `{matchLabels: {tier: web, app: api}, matchExpressions: [{key: track, operator: NotIn, values: [canary]}]}`,
		"a prefix of a reserved key": `{matchLabels: {"job": x}, matchExpressions: [{key: "batch.kubernetes.io/job", operator: Exists}]}`,
		"k8s-sustain's own keys":     `{matchLabels: {"k8s.sustain.io/owner-name": x}, matchExpressions: [{key: "k8s.sustain.io/policy", operator: Exists}]}`,
	} {
		t.Run("accepts "+name, func(t *testing.T) {
			if errs := validatePolicy(t, crd, selector(s)); len(errs) > 0 {
				t.Errorf("errors = %v, want none", errs)
			}
		})
	}
}

// keepIntegerCPU needs a CPU limit that follows the rounded request: only
// equalsToRequest and keepLimitRequestRatio keep it equal to the request.
func TestPolicyKeepIntegerCPURequiresACPULimitThatFollowsTheRequest(t *testing.T) {
	crd := policyCRD(t)
	policy := func(rightSizing string) string {
		return "apiVersion: k8s.sustain.io/v1alpha1\nkind: Policy\nmetadata: {name: p}\nspec: {rightSizing: " + rightSizing + "}"
	}
	for name, rightSizing := range map[string]string{
		"keepLimit":              `{keepIntegerCPU: true, resourcesConfigs: {cpu: {limits: {keepLimit: true}}}}`,
		"noLimit":                `{keepIntegerCPU: true, resourcesConfigs: {cpu: {limits: {noLimit: true}}}}`,
		"requestsLimitsRatio":    `{keepIntegerCPU: true, resourcesConfigs: {cpu: {limits: {requestsLimitsRatio: 1}}}}`,
		"no CPU limit strategy":  `{keepIntegerCPU: true}`,
		"the strategy on memory": `{keepIntegerCPU: true, resourcesConfigs: {memory: {limits: {equalsToRequest: true}}}}`,
		"equalsToRequest: false": `{keepIntegerCPU: true, resourcesConfigs: {cpu: {limits: {equalsToRequest: false}}}}`,
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			errs := validatePolicy(t, crd, policy(rightSizing))
			if len(errs) != 1 || !strings.HasSuffix(errs[0].Field, "spec.rightSizing.keepIntegerCPU") ||
				!strings.Contains(errs[0].Error(), "keepIntegerCPU requires the CPU limit strategy to be equalsToRequest or keepLimitRequestRatio") {
				t.Errorf("errors = %v, want keepIntegerCPU refused", errs)
			}
		})
	}
	for name, rightSizing := range map[string]string{
		"equalsToRequest":       `{keepIntegerCPU: true, resourcesConfigs: {cpu: {limits: {equalsToRequest: true}}}}`,
		"keepLimitRequestRatio": `{keepIntegerCPU: true, resourcesConfigs: {cpu: {limits: {keepLimitRequestRatio: true}}}}`,
		"the field unset":       `{resourcesConfigs: {cpu: {limits: {noLimit: true}}}}`,
		"the field false":       `{keepIntegerCPU: false, resourcesConfigs: {cpu: {limits: {keepLimit: true}}}}`,
		"no right-sizing":       `{}`,
	} {
		t.Run("accepts "+name, func(t *testing.T) {
			if errs := validatePolicy(t, crd, policy(rightSizing)); len(errs) > 0 {
				t.Errorf("errors = %v, want none", errs)
			}
		})
	}
}

// surgeHold is whole minutes or hours, "0" to turn the signal off or at least
// 5m, for either resource, and is refused on a request the Policy keeps.
func TestPolicySurgeHoldIsZeroOrAtLeastFiveMinutes(t *testing.T) {
	crd := policyCRD(t)
	validator, _, err := apiservervalidation.NewSchemaValidator(crd.Spec.Validation.OpenAPIV3Schema)
	if err != nil {
		t.Fatalf("schema validator: %v", err)
	}
	refusals := func(resource, requests string) []string {
		doc := "apiVersion: k8s.sustain.io/v1alpha1\nkind: Policy\nmetadata: {name: p}\nspec: {rightSizing: {resourcesConfigs: {" +
			resource + ": {requests: " + requests + "}}}}"
		var obj map[string]any
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatalf("parse Policy: %v", err)
		}
		var out []string
		for _, e := range append(apiservervalidation.ValidateCustomResource(nil, obj, validator), validatePolicy(t, crd, doc)...) {
			out = append(out, e.Error())
		}
		return out
	}
	for _, resource := range []string{"cpu", "memory"} {
		for _, hold := range []string{`"0"`, "5m", "9m", "10m", "90m", "1h", "24h", "168h"} {
			t.Run(resource+" accepts "+hold, func(t *testing.T) {
				if errs := refusals(resource, "{surgeHold: "+hold+", percentile: 90}"); len(errs) > 0 {
					t.Errorf("errors = %v, want none", errs)
				}
			})
		}
		for _, hold := range []string{"4m", "1m", "0m", "0h", "05m", "1d", "30s", `"24"`, `""`, "1h30m", "1000000h"} {
			t.Run(resource+" rejects "+hold, func(t *testing.T) {
				if errs := refusals(resource, "{surgeHold: "+hold+"}"); len(errs) == 0 {
					t.Error("accepted")
				}
			})
		}
		for _, hold := range []string{"24h", `"0"`} {
			t.Run(resource+" rejects "+hold+" on a kept request", func(t *testing.T) {
				errs := refusals(resource, "{keepRequest: true, surgeHold: "+hold+"}")
				if len(errs) != 1 || !strings.Contains(errs[0], "keepRequest cannot be combined with") {
					t.Errorf("errors = %v, want keepRequest refused with a surgeHold", errs)
				}
			})
		}
	}
	if errs := refusals("cpu", "{keepRequest: true}"); len(errs) > 0 {
		t.Errorf("a kept request without a surgeHold: errors = %v, want none", errs)
	}
}

// update.maintenance: every bound of a window, unique days, what it allows, and
// a time zone only beside windows.
func TestPolicyMaintenance(t *testing.T) {
	crd := policyCRD(t)
	document := func(maintenance string) string {
		return "apiVersion: k8s.sustain.io/v1alpha1\nkind: Policy\nmetadata: {name: p}\nspec: {rightSizing: {update: {maintenance: " + maintenance + "}}}"
	}
	validator, _, err := apiservervalidation.NewSchemaValidator(crd.Spec.Validation.OpenAPIV3Schema)
	if err != nil {
		t.Fatalf("schema validator: %v", err)
	}
	s, err := structuralschema.NewStructural(crd.Spec.Validation.OpenAPIV3Schema)
	if err != nil {
		t.Fatalf("structural schema: %v", err)
	}
	parsed := func(maintenance string) map[string]any {
		var obj map[string]any
		if err := yaml.Unmarshal([]byte(document(maintenance)), &obj); err != nil {
			t.Fatalf("parse Policy: %v", err)
		}
		return obj
	}
	refused := func(maintenance string) bool {
		obj := parsed(maintenance)
		return len(apiservervalidation.ValidateCustomResource(nil, obj, validator))+
			len(listtype.ValidateListSetsAndMaps(nil, s, obj))+
			len(validatePolicy(t, crd, document(maintenance))) > 0
	}
	window := func(fields string) string { return "{windows: [{" + fields + "}]}" }
	nine := strings.TrimSuffix(strings.Repeat(`{start: "00:00", duration: 1h}, `, 9), ", ")
	for maintenance, valid := range map[string]bool{
		"{}":                                   true,
		window(`start: "22:00", duration: 8h`): true,
		window(`start: "00:00", duration: 24h, days: [Mon, Sun], allow: ResizeInPlace`): true,
		window(`start: "23:59", duration: 168h, allow: IncreaseInPlace`):                true,
		window(`start: "06:00", duration: 5m, allow: Everything`):                       true,
		`{timeZone: Europe/Paris, windows: [{start: "22:00", duration: 8h}]}`:           true,
		"{windows: [" + nine + "]}":                                                     false,
		"{timeZone: Europe/Paris}":                                                      false,
		"{timeZone: Europe/Paris, windows: []}":                                         false,
		window(`duration: 8h`):                                                          false,
		window(`start: "22:00"`):                                                        false,
		window(`start: "24:00", duration: 1h`):                                          false,
		window(`start: "9:00", duration: 1h`):                                           false,
		window(`start: "22:60", duration: 1h`):                                          false,
		window(`start: "22:00", duration: 4m`):                                          false,
		window(`start: "22:00", duration: 169h`):                                        false,
		window(`start: "22:00", duration: 1h30m`):                                       false,
		window(`start: "22:00", duration: 1d`):                                          false,
		window(`start: "22:00", duration: 1h, days: [Mon, Mon]`):                        false,
		window(`start: "22:00", duration: 1h, days: [Monday]`):                          false,
		window(`start: "22:00", duration: 1h, allow: Nothing`):                          false,
		window(`start: "22:00", duration: 1h, allow: evictionsToo`):                     false,
	} {
		t.Run(maintenance, func(t *testing.T) {
			if refused(maintenance) == valid {
				t.Errorf("refused = %v, want %v", !valid, !valid)
			}
		})
	}

	obj := parsed(window(`start: "22:00", duration: 8h`))
	structuraldefaulting.Default(obj, s)
	windows, _, err := unstructured.NestedSlice(obj, "spec", "rightSizing", "update", "maintenance", "windows")
	if err != nil || len(windows) != 1 || windows[0].(map[string]any)["allow"] != "Everything" {
		t.Errorf("windows stored as %v (err %v), want allow: Everything", windows, err)
	}
}
