package recommender

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	"sigs.k8s.io/controller-runtime/pkg/log"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

// shardFetchConcurrency bounds concurrent shard queries within one signal. It
// is a goroutine bound only; the client's in-flight semaphore throttles
// Prometheus.
const shardFetchConcurrency = 8

// fallbackFetchConcurrency bounds the one-identity re-queries of one failed
// shard. A shard can hold ~1000 identities and the over-budget failure that
// triggers the fallback is deterministic, so a serial walk could outlast the
// reconcile interval. Kept below shardFetchConcurrency because the two
// multiply.
const fallbackFetchConcurrency = 4

// PromInputs is the InputsFetcher backed by Prometheus. It reads every signal,
// packing identities into sharded batch queries sized by that signal's own
// cost and retrying a failed shard once. A shard that still fails is
// re-queried one identity at a time, so one sick shard cannot deny its healthy
// shard-mates their inputs (docs/adr/0001).
type PromInputs struct {
	client     *promclient.Client
	maxSamples int
}

var _ InputsFetcher = (*PromInputs)(nil)

// NewPromInputs returns a PromInputs whose shards stay within maxSamples,
// counted as each signal's samples per container times containers. A
// non-positive budget puts every identity in a shard of its own.
func NewPromInputs(c *promclient.Client, maxSamples int) *PromInputs {
	return &PromInputs{client: c, maxSamples: maxSamples}
}

// FetchInputs fetches every signal as of at, one after the other. An identity
// whose query for a required signal fails even on its own gets that error. A
// failed best-effort signal leaves it holding that signal's empty values. An
// identity asked for per node size gets, from the same queries, one more set
// of inputs per size any signal returned a sample of, each holding the empty
// values of a signal that returned none for the size.
func (p *PromInputs) FetchInputs(
	ctx context.Context,
	at time.Time,
	cfg sustainv1alpha1.ResourcesConfigs,
	reqs []InputsRequest,
) map[promclient.WorkloadIdentity]InputsResult {
	inputs := make(map[promclient.WorkloadIdentity]*WorkloadInputs, len(reqs))
	for _, r := range reqs {
		if inputs[r.Identity] == nil {
			inputs[r.Identity] = emptyInputs()
		}
	}
	bySize := make(map[promclient.WorkloadIdentity]map[string]*WorkloadInputs)

	failed := p.fetchSignals(ctx, cfg, reqs, 1, func(s signal, query string, shard promclient.Shard, perNodeSize bool) (func(), error) {
		samples, err := p.client.QueryShard(ctx, query, at)
		if err != nil {
			return nil, err
		}
		type sized struct {
			id   promclient.WorkloadIdentity
			size string
		}
		grouped := make(map[sized][]promclient.ShardSample, len(shard.Names))
		for _, smp := range samples {
			if smp.NodeSize != "" && !perNodeSize {
				continue
			}
			k := sized{id: smp.Identity, size: smp.NodeSize}
			grouped[k] = append(grouped[k], smp)
		}
		return func() {
			for _, id := range shard.Identities() {
				inputs[id].set(s, s.collect(grouped[sized{id: id}]))
			}
			for k, smp := range grouped {
				if k.size == "" || inputs[k.id] == nil {
					continue
				}
				if bySize[k.id] == nil {
					bySize[k.id] = make(map[string]*WorkloadInputs)
				}
				if bySize[k.id][k.size] == nil {
					bySize[k.id][k.size] = emptyInputs()
				}
				bySize[k.id][k.size].set(s, s.collect(smp))
			}
		}, nil
	})

	out := make(map[promclient.WorkloadIdentity]InputsResult, len(inputs))
	for id, in := range inputs {
		if err := failed[id]; err != nil {
			out[id] = InputsResult{Err: err}
			continue
		}
		out[id] = InputsResult{Inputs: in, BySize: bySize[id]}
	}
	return out
}

// FetchHistory fetches every signal over span, one after the other: each
// signal's own shard query, the one FetchInputs runs, run as a range query
// under the same sharding, its cost counted at every instant, with its
// history query beside it in the same shard. A failed signal fails an
// identity's history as FetchInputs fails its inputs. No per-size rule is
// read, whatever reqs ask.
func (p *PromInputs) FetchHistory(
	ctx context.Context,
	span Span,
	cfg sustainv1alpha1.ResourcesConfigs,
	reqs []InputsRequest,
) map[promclient.WorkloadIdentity]HistoryResult {
	reqs = slices.Clone(reqs)
	for i := range reqs {
		reqs[i].NodeSizes = 0
	}
	instants := span.instants()
	histories := make(map[promclient.WorkloadIdentity][]*WorkloadInputs, len(reqs))
	for _, r := range reqs {
		if histories[r.Identity] != nil {
			continue
		}
		inputs := make([]*WorkloadInputs, instants)
		for i := range inputs {
			inputs[i] = emptyInputs()
		}
		histories[r.Identity] = inputs
	}

	failed := p.fetchSignals(ctx, cfg, reqs, instants, func(s signal, query string, shard promclient.Shard, _ bool) (func(), error) {
		series, err := p.client.QueryShardRange(ctx, query, span.timeRange(), span.Step)
		if err != nil {
			return nil, err
		}
		if q := s.historyQuery(shard, span.Step); q != "" {
			more, err := p.client.QueryShardRange(ctx, q, span.timeRange(), span.Step)
			if err != nil {
				return nil, err
			}
			series = append(series, more...)
		}
		samplesAt := make(map[promclient.WorkloadIdentity][][]promclient.ShardSample, len(shard.Names))
		for _, sr := range series {
			byInstant := samplesAt[sr.Identity]
			if byInstant == nil {
				byInstant = make([][]promclient.ShardSample, instants)
				samplesAt[sr.Identity] = byInstant
			}
			for _, pt := range sr.Points {
				if i, ok := span.index(pt.Timestamp); ok {
					byInstant[i] = append(byInstant[i], promclient.ShardSample{Identity: sr.Identity, Container: sr.Container, Metric: sr.Metric, Value: pt.Value})
				}
			}
		}
		return func() {
			for _, id := range shard.Identities() {
				byInstant := samplesAt[id]
				for i, in := range histories[id] {
					var samples []promclient.ShardSample
					if byInstant != nil {
						samples = byInstant[i]
					}
					in.set(s, s.collect(samples))
				}
			}
		}, nil
	})

	out := make(map[promclient.WorkloadIdentity]HistoryResult, len(histories))
	for id, inputs := range histories {
		if err := failed[id]; err != nil {
			out[id] = HistoryResult{Err: err}
			continue
		}
		h := &History{points: make([]HistoryPoint, len(inputs))}
		for i, in := range inputs {
			h.points[i] = HistoryPoint{At: span.instant(i), Inputs: in}
		}
		out[id] = HistoryResult{History: h}
	}
	return out
}

// fetchSignals reads every signal, one after the other, over shards planned
// at its samples per container times points. The identities asked for per
// node size are planned apart from the others, in shards of their own read
// with perNodeSize, at one more set of samples per node size: the per-size
// rules hold as many series again for each. read runs a signal's query over
// one shard and returns what applies its answer, which runs under a lock; a
// signal the settings turn off, whose query is empty, is not read. The result
// holds the identities a required signal could not be read for even on their
// own, with the error; a failed best-effort signal is only logged.
func (p *PromInputs) fetchSignals(
	ctx context.Context,
	cfg sustainv1alpha1.ResourcesConfigs,
	reqs []InputsRequest,
	points int,
	read func(s signal, query string, shard promclient.Shard, perNodeSize bool) (apply func(), err error),
) map[promclient.WorkloadIdentity]error {
	logger := log.FromContext(ctx)
	failed := make(map[promclient.WorkloadIdentity]error)
	dropped := make(map[promclient.WorkloadIdentity]bool)
	groups := byNodeSizes(reqs)
	for _, s := range signals {
		for _, g := range groups {
			shards, d := p.plan(g.reqs, s.samplesPerContainer(cfg)*points*(1+g.nodeSizes))
			for _, id := range d {
				dropped[id] = true
			}
			errs := eachShard(ctx, s.name(), shards, func(shard promclient.Shard) (func(), error) {
				query := s.query(cfg, shard, g.nodeSizes > 0)
				if query == "" {
					return func() {}, nil
				}
				return read(s, query, shard, g.nodeSizes > 0)
			})
			for id, err := range errs {
				if !s.required() {
					logger.V(1).Info(s.name()+" inputs unavailable; computing without them",
						"namespace", id.Namespace, "ownerKind", id.OwnerKind, "ownerName", id.OwnerName, "err", err)
					continue
				}
				if failed[id] == nil {
					failed[id] = fmt.Errorf("%s inputs: %w", s.name(), err)
				}
			}
		}
	}
	for id := range dropped {
		logger.V(1).Info("identity with an empty namespace, kind or name cannot be queried; treating it as having no samples",
			"namespace", id.Namespace, "ownerKind", id.OwnerKind, "ownerName", id.OwnerName)
	}
	return failed
}

// sizeGroup is the requests asking for the same number of node sizes, zero
// for those asking for none.
type sizeGroup struct {
	nodeSizes int
	reqs      []InputsRequest
}

// byNodeSizes groups reqs by the node sizes they ask for, fewest first, each
// identity in the group of its first request.
func byNodeSizes(reqs []InputsRequest) []sizeGroup {
	seen := make(map[promclient.WorkloadIdentity]bool, len(reqs))
	grouped := map[int][]InputsRequest{}
	for _, r := range reqs {
		if seen[r.Identity] {
			continue
		}
		seen[r.Identity] = true
		n := max(r.NodeSizes, 0)
		grouped[n] = append(grouped[n], r)
	}
	out := make([]sizeGroup, 0, len(grouped))
	for _, n := range slices.Sorted(maps.Keys(grouped)) {
		out = append(out, sizeGroup{nodeSizes: n, reqs: grouped[n]})
	}
	return out
}

// plan partitions reqs into shards at one cost per container. An identity of
// unknown size gets a shard of its own, since packing it blind could push a
// shard past the sample budget. Malformed identities are returned in dropped.
func (p *PromInputs) plan(reqs []InputsRequest, samplesPerContainer int) (shards []promclient.Shard, dropped []promclient.WorkloadIdentity) {
	seen := make(map[promclient.WorkloadIdentity]bool, len(reqs))
	var sized []promclient.ShardCandidate
	var unsized []promclient.ShardCandidate
	for _, r := range reqs {
		if seen[r.Identity] {
			continue
		}
		seen[r.Identity] = true
		c := promclient.ShardCandidate{Identity: r.Identity, Containers: r.Containers}
		if r.Containers > 0 {
			sized = append(sized, c)
		} else {
			unsized = append(unsized, c)
		}
	}

	collect := func(cands []promclient.ShardCandidate) {
		s, d := promclient.BuildShards(cands, samplesPerContainer, p.maxSamples)
		shards = append(shards, s...)
		for _, c := range d {
			dropped = append(dropped, c.Identity)
		}
	}
	collect(sized)
	for _, c := range unsized {
		collect([]promclient.ShardCandidate{c})
	}
	return shards, dropped
}

// eachShard runs query over every shard, retrying each once, and applies
// each answer under one lock. A shard that still fails is re-queried as
// one-identity shards, each retried once too, so errs holds only identities
// whose query failed on its own. name labels the read in logs.
func eachShard(
	ctx context.Context,
	name string,
	shards []promclient.Shard,
	query func(promclient.Shard) (apply func(), err error),
) (errs map[promclient.WorkloadIdentity]error) {
	logger := log.FromContext(ctx)
	errs = make(map[promclient.WorkloadIdentity]error)
	var mu sync.Mutex

	run := func(shard promclient.Shard) error {
		apply, err := query(shard)
		if err != nil && ctx.Err() == nil {
			apply, err = query(shard)
		}
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		apply()
		return nil
	}
	fail := func(id promclient.WorkloadIdentity, err error) {
		logger.V(1).Info(name+" query failed after retry",
			"namespace", id.Namespace, "ownerKind", id.OwnerKind, "ownerName", id.OwnerName, "err", err)
		mu.Lock()
		errs[id] = err
		mu.Unlock()
	}

	var g errgroup.Group
	g.SetLimit(shardFetchConcurrency)
	for _, shard := range shards {
		g.Go(func() error {
			err := run(shard)
			if err == nil {
				return nil
			}
			// A cancelled context fails every re-query too, so shutdown does not
			// fan a doomed shard out into one query per identity.
			if len(shard.Names) == 1 || ctx.Err() != nil {
				for _, id := range shard.Identities() {
					fail(id, err)
				}
				return nil
			}
			logger.V(1).Info(name+" shard query failed after retry; re-querying its identities one at a time",
				"namespace", shard.Namespace, "ownerKind", shard.OwnerKind, "names", len(shard.Names), "err", err)
			var fg errgroup.Group
			fg.SetLimit(fallbackFetchConcurrency)
			for _, id := range shard.Identities() {
				fg.Go(func() error {
					single := promclient.Shard{Namespace: id.Namespace, OwnerKind: id.OwnerKind, Names: []string{id.OwnerName}}
					if err := run(single); err != nil {
						fail(id, err)
					}
					return nil
				})
			}
			_ = fg.Wait()
			return nil
		})
	}
	_ = g.Wait()
	return errs
}
