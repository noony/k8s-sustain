package signalcontract

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/noony/k8s-sustain/internal/capacity"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

const nodeSizeFixture = "node_size_test.yaml"

// sizeFixture is what the node-size fixture gives promtool: each test's raw
// series and the samples it expects of the expressions it evaluates.
type sizeFixture struct {
	Tests []struct {
		InputSeries []struct {
			Series string `json:"series"`
			Values string `json:"values"`
		} `json:"input_series"`
		PromqlExprTest []struct {
			Expr       string `json:"expr"`
			ExpSamples []struct {
				Labels string `json:"labels"`
			} `json:"exp_samples"`
		} `json:"promql_expr_test"`
	} `json:"tests"`
}

var labelValue = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*=\s*"((?:[^"\\]|\\.)*)"`)

func labelsOf(series string) map[string]string {
	out := map[string]string{}
	for _, m := range labelValue.FindAllStringSubmatch(series, -1) {
		out[m[1]] = m[2]
	}
	return out
}

// nodeCapacities reads, per node, the constant capacity each of a fixture
// test's kube_node_status_capacity series gives a resource.
func nodeCapacities(t *testing.T, series []struct {
	Series string `json:"series"`
	Values string `json:"values"`
},
) map[string]map[string]float64 {
	t.Helper()
	out := map[string]map[string]float64{}
	for _, s := range series {
		if !strings.HasPrefix(s.Series, "kube_node_status_capacity{") {
			continue
		}
		labels := labelsOf(s.Series)
		value, _, _ := strings.Cut(s.Values, "x")
		v, err := strconv.ParseFloat(value, 64)
		if err != nil {
			t.Fatalf("%s: capacity %q of %s is not one constant value", nodeSizeFixture, s.Values, s.Series)
		}
		if out[labels["node"]] == nil {
			out[labels["node"]] = map[string]float64{}
		}
		out[labels["node"]][labels["resource"]] = v
	}
	return out
}

// The controller names a node's size exactly as the recording rules do, so a
// pod is served the variant computed from the pods on nodes of its own size:
// for every node of the promtool fixture, which make helm-promtool holds the
// rule to, capacity.SizeOf gives the size the rule is expected to give, a
// node missing a capacity has none on either side, and the rule still rounds
// each part to the nearest whole number as SizeOf does.
func TestNodeSizeIsTheSizeTheRecordingRuleGives(t *testing.T) {
	var fx sizeFixture
	readYAML(t, filepath.Join(repoRoot, fixturesDir, nodeSizeFixture), &fx)

	checked := 0
	for i, tc := range fx.Tests {
		for _, e := range tc.PromqlExprTest {
			if strings.TrimSpace(e.Expr) != promclient.MetricNodeSize {
				continue
			}
			want := map[string]string{}
			for _, s := range e.ExpSamples {
				labels := labelsOf(s.Labels)
				want[labels["node"]] = labels[promclient.LabelNodeSize]
			}
			for node, by := range nodeCapacities(t, tc.InputSeries) {
				cores, hasCPU := by["cpu"]
				memory, hasMemory := by["memory"]
				expected, sized := want[node]
				switch {
				case !hasCPU || !hasMemory:
					if sized {
						t.Errorf("test %d: the rule sizes node %s %q without both capacities, capacity.NodeSize gives such a node none", i, node, expected)
					}
				case !sized:
					t.Errorf("test %d: the rule gives node %s no size, capacity.SizeOf gives %q", i, node, capacity.SizeOf(cores, memory))
				default:
					checked++
					if got := capacity.SizeOf(cores, memory); got != expected {
						t.Errorf("test %d: node %s (%v cores, %v bytes): capacity.SizeOf = %q, the rule gives %q", i, node, cores, memory, got, expected)
					}
				}
			}
		}
	}
	if checked < 8 {
		t.Errorf("%s holds %d sized nodes, want the rounding cases it is read for", nodeSizeFixture, checked)
	}

	c := loadChart(t)
	defs := c.rules[promclient.MetricNodeSize]
	if len(defs) != 1 {
		t.Fatalf("%s has %d definitions, want one", promclient.MetricNodeSize, len(defs))
	}
	for part, shape := range map[string]*regexp.Regexp{
		"whole cores":           regexp.MustCompile(`round\(\s*max by \(node\) \(kube_node_status_capacity\{resource="cpu"\}\)\s*\)`),
		"the nearest GiB":       regexp.MustCompile(`round\(\s*max by \(node\) \(kube_node_status_capacity\{resource="memory"\}\) / 2\^30\s*\)`),
		"the `<c>c-<g>Gi` form": regexp.MustCompile(`"node_size", "c-", "node_size_cores", "node_size_gib"\s*\),\s*"node_size", "\$\{1\}Gi", "node_size", "\(\.\+\)"`),
	} {
		if !shape.MatchString(defs[0].Expr) {
			t.Errorf("%s no longer computes %s as capacity.SizeOf does; change both, and the fixture, together", promclient.MetricNodeSize, part)
		}
	}
}
