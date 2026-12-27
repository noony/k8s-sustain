package recommender

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

// watched is one condition a container can be in that a pass of its Policy
// answers, and that is worth starting that pass for ahead of the interval.
// The module of the signal that answers it declares it, next to the rules it
// reads, and lists it in watchedConditions: the surge watcher's query is
// their union, so a new condition is its declaration and its entry there.
type watched struct {
	// name and resource tell the condition's containers apart in the query's
	// answer. Two conditions never share both.
	name     string
	resource resourceKind
	// expr is the PromQL holding one series per identity and container in
	// the condition, by shardLabels alone, valued at the level the container
	// reached.
	expr string
	// past reports whether level is one a pass started at the level served
	// did not see, so that another is worth starting.
	past func(served, level float64) bool
	// contract is what expr reads from Prometheus.
	contract PromContract
}

// watchedConditions is every condition the surge watcher asks for.
var watchedConditions = []watched{
	cpuSurge.aboveRequest(), memorySurge.aboveRequest(),
	cpuCapped.atItsLimit(), memoryCapped.atItsLimit(),
}

const (
	labelWatchedResource  = "resource"
	labelWatchedCondition = "condition"
)

// watchLabels are the labels a series of the watch query is read by, in the
// order QueryByLabels joins them.
var watchLabels = append(slices.Clone(shardLabels), labelWatchedResource, labelWatchedCondition)

// WatchQuery is the one instant query the surge watcher runs: every
// container in a watched condition, cluster-wide, both resources. Each
// condition's series are labelled with its resource and its name, without
// which `or` would drop a container's memory series for its CPU one: it
// matches on every label but the metric name.
func WatchQuery() string {
	parts := make([]string, 0, len(watchedConditions))
	for _, w := range watchedConditions {
		parts = append(parts, fmt.Sprintf(`label_replace(label_replace(%s, %q, %q, "", ""), %q, %q, "", "")`,
			w.expr, labelWatchedResource, string(w.resource), labelWatchedCondition, w.name))
	}
	return strings.Join(parts, " or ")
}

// WatchContracts lists what each watched condition needs from Prometheus.
// hack/signalcontract holds the chart to them as it does to the signals'.
func WatchContracts() []PromContract {
	out := make([]PromContract, 0, len(watchedConditions))
	for _, w := range watchedConditions {
		c := w.contract
		out = append(out, PromContract{
			Signal:           c.Signal,
			Rules:            slices.Clone(c.Rules),
			PodRules:         slices.Clone(c.PodRules),
			Labels:           slices.Clone(c.Labels),
			Interval:         c.Interval,
			CAdvisor:         slices.Clone(c.CAdvisor),
			KubeStateMetrics: slices.Clone(c.KubeStateMetrics),
		})
	}
	return out
}

// Reached is one container in a watched condition, and the level it reached.
type Reached struct {
	Identity  promclient.WorkloadIdentity
	Container string
	// Resource is "cpu" or "memory".
	Resource string
	// Condition names the watched condition: "surge" for a level above the
	// request the pods run with, "capped" for a container capped at the
	// limit its pods run with.
	Condition string
	// Level is what the container reached, in cores or bytes: the level it
	// held for a surge, the limit it is capped at for a cap.
	Level float64

	past func(served, level float64) bool
}

// Past reports whether the container has reached a level that a pass started
// when it was at served did not see: what a new pass is started for. Each
// condition has its own step between two levels.
func (r Reached) Past(served float64) bool {
	return r.past != nil && r.past(served, r.Level)
}

// WatchQuerier is the part of the Prometheus client the watch query runs
// through: one instant query, under the client's in-flight limit and breaker.
type WatchQuerier interface {
	QueryByLabels(ctx context.Context, query string, labels ...string) (map[string]float64, error)
}

// ReadWatch runs WatchQuery and returns every container in a watched
// condition, ordered by identity, container, resource and condition. A series
// of a condition this build does not declare is left out.
func ReadWatch(ctx context.Context, q WatchQuerier) ([]Reached, error) {
	byKey, err := q.QueryByLabels(ctx, WatchQuery(), watchLabels...)
	if err != nil {
		return nil, err
	}
	out := make([]Reached, 0, len(byKey))
	for key, level := range byKey {
		parts := strings.Split(key, "|")
		if len(parts) != len(watchLabels) {
			continue
		}
		r := Reached{
			Identity:  promclient.WorkloadIdentity{Namespace: parts[0], OwnerKind: parts[1], OwnerName: parts[2]},
			Container: parts[3],
			Resource:  parts[4],
			Condition: parts[5],
			Level:     level,
		}
		for _, w := range watchedConditions {
			if w.name == r.Condition && string(w.resource) == r.Resource {
				r.past = w.past
			}
		}
		if r.past == nil {
			continue
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b Reached) int {
		return cmp.Or(
			promclient.CompareIdentity(a.Identity, b.Identity),
			strings.Compare(a.Container, b.Container),
			strings.Compare(a.Resource, b.Resource),
			strings.Compare(a.Condition, b.Condition),
		)
	})
	return out, nil
}
