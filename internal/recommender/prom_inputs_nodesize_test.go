package recommender

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

func daemonSetID(name string) promclient.WorkloadIdentity {
	return promclient.WorkloadIdentity{Namespace: "prod", OwnerKind: "DaemonSet", OwnerName: name}
}

// sizedSample renders one vector sample for identity prod/DaemonSet/owner,
// of the node size named size when it is set.
func sizedSample(name, owner, container, size string, v float64) string {
	nodeSize := ""
	if size != "" {
		nodeSize = fmt.Sprintf(`,"node_size":%q`, size)
	}
	return fmt.Sprintf(`{"metric":{"__name__":%q,"namespace":"prod","owner_kind":"DaemonSet","owner_name":%q,"container":%q%s},"value":[0,"%g"]}`,
		name, owner, container, nodeSize, v)
}

// perSizeReqs asks for each of names, a one-container DaemonSet, per node
// size, counted at nodeSizes sizes.
func perSizeReqs(nodeSizes int, names ...string) []InputsRequest {
	out := make([]InputsRequest, 0, len(names))
	for _, n := range names {
		out = append(out, InputsRequest{Identity: daemonSetID(n), Containers: 1, NodeSizes: nodeSizes})
	}
	return out
}

// An identity asked for per node size is read, in the same query per signal,
// through the per-size rules too: each series naming a node size lands in
// that size's inputs, each without in its inputs over all nodes, and a size
// only one signal has a sample of holds the other signals' empty values. An
// identity not asked for per node size is read apart, without them.
func TestPromInputs_ReadsAPerSizeIdentityThroughItsPerSizeRules(t *testing.T) {
	prom, c := startFakeShardProm(t, func(q shardQuery) ([]string, bool) {
		if !strings.Contains(strings.Join(q.names, ","), "agent") {
			return nil, true
		}
		switch q.signal {
		case "cpu":
			return []string{
				sizedSample("", "agent", "app", "", 2),
				sizedSample("", "agent", "app", "8c-32Gi", 0.2),
				sizedSample("", "agent", "app", "64c-256Gi", 2),
				sizedSample("", "agent", "sidecar", "64c-256Gi", 0.1),
			}, true
		case "memory":
			return []string{sizedSample("", "agent", "app", "", 800), sizedSample("", "agent", "app", "8c-32Gi", 100)}, true
		case "cpuSurge":
			return []string{sizedSample("", "agent", "app", "", 3), sizedSample("", "agent", "app", "64c-256Gi", 3)}, true
		case "memorySurge":
			return nil, true
		default:
			return []string{
				sizedSample(promclient.MetricWorkloadOOM24h, "agent", "app", "", 3),
				sizedSample(promclient.MetricWorkloadOOMByNodeSize24h, "agent", "app", "8c-32Gi", 1),
				sizedSample(promclient.MetricContainerOOMLimitByNodeSize24hBytes, "agent", "app", "8c-32Gi", 96*mib),
				sizedSample(promclient.MetricContainerPeakMemoryByNodeSize24hBytes, "agent", "app", "4c-16Gi", 50*mib),
			}, true
		}
	})
	cfg := promInputsCfg()
	reqs := append(perSizeReqs(3, "agent"), InputsRequest{Identity: daemonSetID("logs"), Containers: 1})

	got := NewPromInputs(c, 1_000_000).FetchInputs(context.Background(), now, cfg, reqs)

	for _, q := range prom.queries {
		shard := promclient.Shard{Namespace: "prod", OwnerKind: "DaemonSet", Names: q.names}
		perSize := len(q.names) == 1 && q.names[0] == "agent"
		for _, s := range signals {
			if s.name() == q.signal && q.expr != s.query(cfg, shard, perSize) {
				t.Errorf("%s read %v with %q, want %q", q.signal, q.names, q.expr, s.query(cfg, shard, perSize))
			}
		}
	}
	if shards := prom.shardsFor("cpu"); len(shards) != 2 {
		t.Errorf("cpu shards = %v, want the per-size identity read apart from the other", shards)
	}

	agent := got[daemonSetID("agent")]
	if agent.Err != nil {
		t.Fatalf("agent: %v", agent.Err)
	}
	wantAll := NewInputs(
		WithCPUUsage(promclient.ContainerValues{"app": 2}),
		WithMemoryUsage(promclient.ContainerValues{"app": 800}),
		WithCPUSurge(promclient.ContainerValues{"app": 3}),
		WithOOMKills(map[string]OOM{"app": {Kills: 3}}),
	)
	if !reflect.DeepEqual(agent.Inputs, wantAll) {
		t.Errorf("all-nodes inputs = %+v, want %+v", agent.Inputs, wantAll)
	}
	wantBySize := map[string]*WorkloadInputs{
		"8c-32Gi": NewInputs(
			WithCPUUsage(promclient.ContainerValues{"app": 0.2}),
			WithMemoryUsage(promclient.ContainerValues{"app": 100}),
			WithOOMKills(map[string]OOM{"app": {Kills: 1, LimitBytes: 96 * mib}}),
		),
		"64c-256Gi": NewInputs(WithCPUUsage(promclient.ContainerValues{"app": 2, "sidecar": 0.1}), WithCPUSurge(promclient.ContainerValues{"app": 3})),
		"4c-16Gi":   NewInputs(WithOOMKills(map[string]OOM{"app": {PeakBytes: 50 * mib, HasPeak: true}})),
	}
	if !reflect.DeepEqual(agent.BySize, wantBySize) {
		t.Errorf("inputs by size = %+v, want %+v", agent.BySize, wantBySize)
	}
	if logs := got[daemonSetID("logs")]; logs.Err != nil || len(logs.BySize) != 0 {
		t.Errorf("logs = %+v, want inputs over all nodes only", logs)
	}
}

// A shard of identities read per node size counts one more set of samples per
// node size: at 60 samples a set, a 250-sample budget holds four identities
// read over all nodes, two read with one size, and one read with two.
func TestPromInputs_CountsOneMoreSetOfSamplesPerNodeSize(t *testing.T) {
	names := []string{"a", "b", "c", "d"}
	for nodeSizes, wantShards := range map[int]int{0: 1, 1: 2, 2: 4} {
		t.Run(fmt.Sprintf("%d sizes", nodeSizes), func(t *testing.T) {
			prom, c := startFakeShardProm(t, emptyAnswer)

			NewPromInputs(c, 250).FetchInputs(context.Background(), now, promInputsCfg(), perSizeReqs(nodeSizes, names...))

			if shards := prom.shardsFor("cpu"); len(shards) != wantShards {
				t.Errorf("cpu shards = %v, want %d", shards, wantShards)
			}
			if shards := prom.shardsFor("oom"); len(shards) != 1 {
				t.Errorf("oom shards = %v, want one: its few samples per size fit the budget", shards)
			}
		})
	}
}

// A history is over all nodes: it reads no per-size rule and plans its shards
// without them, whatever the requests ask.
func TestPromInputs_FetchHistoryReadsNoPerSizeRule(t *testing.T) {
	span := SpanOf(now.Add(-time.Minute), now, time.Minute)
	prom, c := startFakeShardProm(t, emptyAnswer)
	cfg := promInputsCfg()

	got := NewPromInputs(c, 250).FetchHistory(context.Background(), span, cfg, perSizeReqs(2, "a", "b"))

	if shards := prom.shardsFor("cpu"); len(shards) != 1 {
		t.Errorf("cpu shards = %v, want one: two instants of 60 samples for each of two identities fit 250", shards)
	}
	for _, q := range prom.queries {
		if strings.Contains(q.expr, "by_node_size") {
			t.Errorf("%s read %q, want no per-size rule", q.signal, q.expr)
		}
	}
	if r := got[daemonSetID("a")]; r.Err != nil || r.History == nil {
		t.Errorf("history = %+v, want one", r)
	}
}
