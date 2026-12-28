package recommender

import (
	"context"
	"errors"
	"slices"
	"testing"

	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

// watchAnswer is a Prometheus answering the watch query with fixed series,
// keyed as QueryByLabels keys them.
type watchAnswer struct {
	series map[string]float64
	err    error

	query  string
	labels []string
}

func (a *watchAnswer) QueryByLabels(_ context.Context, query string, labels ...string) (map[string]float64, error) {
	a.query, a.labels = query, labels
	return a.series, a.err
}

// The watch query holds each resource's level against the request the pods
// run with: more than 20% above it and more than the least increase a Policy
// acts on by default, 10m CPU or 15Mi memory. It holds the limit each
// container is capped at, the highest among its pods, against the limit the
// pods run with: capped while 1.2 times it is above that limit. Each
// condition's series name their resource and condition.
func TestWatchQuery(t *testing.T) {
	const want = `label_replace(label_replace(` +
		`(k8s_sustain:workload_held_pod_cpu:cores > 1.2 * k8s_sustain:container_cpu_requests_by_workload:cores)` +
		` > k8s_sustain:container_cpu_requests_by_workload:cores + 0.01` +
		`, "resource", "cpu", "", ""), "condition", "surge", "", "")` +
		` or ` +
		`label_replace(label_replace(` +
		`(k8s_sustain:workload_max_pod_memory:bytes > 1.2 * k8s_sustain:container_memory_requests_by_workload:bytes)` +
		` > k8s_sustain:container_memory_requests_by_workload:bytes + 15728640` +
		`, "resource", "memory", "", ""), "condition", "surge", "", "")` +
		` or ` +
		`label_replace(label_replace(` +
		`max by (namespace, owner_kind, owner_name, container) (k8s_sustain:container_cpu_capped_limit:cores)` +
		` > k8s_sustain:container_cpu_limits_by_workload:cores / 1.2` +
		`, "resource", "cpu", "", ""), "condition", "capped", "", "")` +
		` or ` +
		`label_replace(label_replace(` +
		`max by (namespace, owner_kind, owner_name, container) (k8s_sustain:container_memory_capped_limit:bytes)` +
		` > k8s_sustain:container_memory_limits_by_workload:bytes / 1.2` +
		`, "resource", "memory", "", ""), "condition", "capped", "", "")`

	if got := WatchQuery(); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// Each watched condition declares exactly the rules its expression reads, so
// the chart is held to all of them, and no two conditions answer under the
// same resource and name.
func TestWatch_ContractsDeclareTheRulesTheQueryReads(t *testing.T) {
	contracts := WatchContracts()
	if len(contracts) != len(watchedConditions) {
		t.Fatalf("%d contracts, want one per watched condition (%d)", len(contracts), len(watchedConditions))
	}
	seen := map[[2]string]bool{}
	var declared []string
	for i, w := range watchedConditions {
		c := contracts[i]
		if want := slices.Sorted(slices.Values(slices.Concat(c.Rules, c.PodRules))); !slices.Equal(rulesIn(w.expr), want) {
			t.Errorf("%s reads %v, its contract declares %v", c.Signal, rulesIn(w.expr), want)
		}
		if !slices.Equal(c.Labels, shardLabels) {
			t.Errorf("%s reads its rules by %v, want %v: the answer is read by them", c.Signal, c.Labels, shardLabels)
		}
		key := [2]string{string(w.resource), w.name}
		if seen[key] {
			t.Errorf("two watched conditions answer as %v", key)
		}
		seen[key] = true
		declared = append(declared, slices.Concat(c.Rules, c.PodRules)...)
	}
	slices.Sort(declared)
	if got := rulesIn(WatchQuery()); !slices.Equal(got, slices.Compact(declared)) {
		t.Errorf("the watch query reads %v, the contracts declare %v", got, declared)
	}
}

// ReadWatch runs the watch query, read by the identity, the container, the
// resource and the condition, and returns each series as one container in a
// condition, in a fixed order. A series it cannot attribute, or of a
// condition it does not declare, is left out.
func TestReadWatch(t *testing.T) {
	answer := &watchAnswer{series: map[string]float64{
		"prod|Deployment|web|app|memory|surge":   512 << 20,
		"prod|Deployment|web|app|cpu|surge":      0.7,
		"prod|Deployment|api|proxy|cpu|surge":    0.2,
		"prod|Deployment|api|proxy|cpu|unheard":  3,
		"prod|Deployment|api|proxy|disk|surge":   3,
		"prod|Deployment|api|cpu|surge":          3,
		"batch|CronJob|report|main|memory|surge": 1 << 30,
		"prod|Deployment|web|app|cpu|capped":     1,
		"prod|Deployment|web|app|memory|capped":  256 << 20,
	}}

	got, err := ReadWatch(context.Background(), answer)
	if err != nil {
		t.Fatalf("ReadWatch: %v", err)
	}
	if answer.query != WatchQuery() {
		t.Errorf("ran %s, want the watch query", answer.query)
	}
	if want := []string{"namespace", "owner_kind", "owner_name", "container", "resource", "condition"}; !slices.Equal(answer.labels, want) {
		t.Errorf("read by %v, want %v", answer.labels, want)
	}
	type row struct {
		id                             promclient.WorkloadIdentity
		container, resource, condition string
		level                          float64
	}
	var rows []row
	for _, r := range got {
		rows = append(rows, row{r.Identity, r.Container, r.Resource, r.Condition, r.Level})
	}
	want := []row{
		{promclient.WorkloadIdentity{Namespace: "batch", OwnerKind: "CronJob", OwnerName: "report"}, "main", "memory", "surge", 1 << 30},
		{prodID("api"), "proxy", "cpu", "surge", 0.2},
		{prodID("web"), "app", "cpu", "capped", 1},
		{prodID("web"), "app", "cpu", "surge", 0.7},
		{prodID("web"), "app", "memory", "capped", 256 << 20},
		{prodID("web"), "app", "memory", "surge", 512 << 20},
	}
	if !slices.Equal(rows, want) {
		t.Errorf("got  %+v\nwant %+v", rows, want)
	}
}

func TestReadWatch_ReturnsTheQuerysError(t *testing.T) {
	down := errors.New("prometheus down")

	got, err := ReadWatch(context.Background(), &watchAnswer{err: down})

	if !errors.Is(err, down) || got != nil {
		t.Errorf("got %v, %v, want the query's error and nothing read", got, err)
	}
}

// A surge is past the level a pass saw when it is more than 20% above it:
// under that, headroom absorbs the rise.
func TestReached_ASurgeIsPastALevelMoreThanAFifthBelowIt(t *testing.T) {
	answer := &watchAnswer{series: map[string]float64{"prod|Deployment|web|app|cpu|surge": 1.2}}
	got, err := ReadWatch(context.Background(), answer)
	if err != nil || len(got) != 1 {
		t.Fatalf("ReadWatch = %v, %v, want one container", got, err)
	}
	for served, want := range map[float64]bool{0.5: true, 0.99: true, 1: false, 1.01: false, 1.2: false, 2: false} {
		if past := got[0].Past(served); past != want {
			t.Errorf("a level of 1.2 past %v = %v, want %v", served, past, want)
		}
	}
	if (Reached{Level: 5}).Past(1) {
		t.Error("a container of no declared condition is past a level")
	}
}

// A capped container is past the level a pass saw only when it is capped at
// a limit more than 10% above it, which every raise is: one that stays capped
// at the limit a pass already saw, held by the ceiling or ignored by its
// Policy, starts no other, nor does one whose limit the guard moved by a
// millicore.
func TestReached_ACapIsPastALimitMoreThanATenthLower(t *testing.T) {
	answer := &watchAnswer{series: map[string]float64{"prod|Deployment|web|app|cpu|capped": 1.2}}
	got, err := ReadWatch(context.Background(), answer)
	if err != nil || len(got) != 1 {
		t.Fatalf("ReadWatch = %v, %v, want one container", got, err)
	}
	for served, want := range map[float64]bool{1: true, 1.09: true, 1.1: false, 1.199: false, 1.2: false, 1.44: false} {
		if past := got[0].Past(served); past != want {
			t.Errorf("capped at 1.2, past %v = %v, want %v", served, past, want)
		}
	}
}
