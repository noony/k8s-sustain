// Package recommendertest provides an in-memory recommender.InputsFetcher,
// recommender.Capacity and recommender.Bounds for tests of the packages that
// assemble recommendations.
package recommendertest

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/capacity"
	"github.com/noony/k8s-sustain/internal/limitrange"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/recommender"
)

// StaticInputs serves canned inputs per identity, whatever the instant, span
// or settings it is asked to fetch at and under. An identity given signal
// values with Set gets inputs holding them, one given a history with
// SetHistory gets that history, one given an error with Fail gets the error,
// and any other identity gets empty inputs, at every instant of a history, as
// Prometheus answers for an identity with no samples. An identity given values
// for a node size with SetForSize gets them as that size's inputs, when a
// request asks for its inputs per node size. Inputs are built with
// recommender.NewInputs, so they read exactly as PromInputs' do. Every call is
// recorded so a test can assert on what was fetched, as of which instant or
// over which span, and under which settings.
type StaticInputs struct {
	mu           sync.Mutex
	inputs       map[promclient.WorkloadIdentity]*recommender.WorkloadInputs
	bySize       map[promclient.WorkloadIdentity]map[string]*recommender.WorkloadInputs
	histories    map[promclient.WorkloadIdentity]*recommender.History
	errs         map[promclient.WorkloadIdentity]error
	historyErrs  map[promclient.WorkloadIdentity]error
	calls        []Call
	historyCalls []HistoryCall
}

// Call is one FetchInputs call: the instant it fetched as of, the settings it
// fetched under and the requests it made.
type Call struct {
	At        time.Time
	Resources sustainv1alpha1.ResourcesConfigs
	Requests  []recommender.InputsRequest
}

// HistoryCall is one FetchHistory call: the span it fetched over, the
// settings it fetched under and the requests it made.
type HistoryCall struct {
	Span      recommender.Span
	Resources sustainv1alpha1.ResourcesConfigs
	Requests  []recommender.InputsRequest
}

var _ recommender.InputsFetcher = (*StaticInputs)(nil)

// NewStaticInputs returns a StaticInputs that knows no identity yet.
func NewStaticInputs() *StaticInputs {
	return &StaticInputs{
		inputs:      make(map[promclient.WorkloadIdentity]*recommender.WorkloadInputs),
		bySize:      make(map[promclient.WorkloadIdentity]map[string]*recommender.WorkloadInputs),
		histories:   make(map[promclient.WorkloadIdentity]*recommender.History),
		errs:        make(map[promclient.WorkloadIdentity]error),
		historyErrs: make(map[promclient.WorkloadIdentity]error),
	}
}

// Set serves id inputs holding values, each set by a signal's option
// (recommender.WithCPUUsage, …), and every other signal's empty values.
func (s *StaticInputs) Set(id promclient.WorkloadIdentity, values ...recommender.InputsOption) *StaticInputs {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inputs[id] = recommender.NewInputs(values...)
	delete(s.errs, id)
	return s
}

// SetForSize serves id, for the node size named size, inputs holding values,
// as Set serves its inputs over all nodes. Only a request asking for inputs
// per node size gets them.
func (s *StaticInputs) SetForSize(id promclient.WorkloadIdentity, size string, values ...recommender.InputsOption) *StaticInputs {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bySize[id] == nil {
		s.bySize[id] = make(map[string]*recommender.WorkloadInputs)
	}
	s.bySize[id][size] = recommender.NewInputs(values...)
	delete(s.errs, id)
	return s
}

// SetHistory serves id the history h, built with recommender.NewHistory, on
// every FetchHistory.
func (s *StaticInputs) SetHistory(id promclient.WorkloadIdentity, h *recommender.History) *StaticInputs {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.histories[id] = h
	delete(s.errs, id)
	delete(s.historyErrs, id)
	return s
}

// Fail makes every fetch of id return err.
func (s *StaticInputs) Fail(id promclient.WorkloadIdentity, err error) *StaticInputs {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errs[id] = err
	delete(s.inputs, id)
	delete(s.bySize, id)
	delete(s.histories, id)
	return s
}

// FailHistory makes every FetchHistory of id return err, leaving FetchInputs
// as it was.
func (s *StaticInputs) FailHistory(id promclient.WorkloadIdentity, err error) *StaticInputs {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.historyErrs[id] = err
	delete(s.histories, id)
	return s
}

// FetchInputs answers every request from what Set, SetForSize and Fail
// configured.
func (s *StaticInputs) FetchInputs(
	_ context.Context,
	at time.Time,
	cfg sustainv1alpha1.ResourcesConfigs,
	reqs []recommender.InputsRequest,
) map[promclient.WorkloadIdentity]recommender.InputsResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, Call{At: at, Resources: *cfg.DeepCopy(), Requests: slices.Clone(reqs)})
	out := make(map[promclient.WorkloadIdentity]recommender.InputsResult, len(reqs))
	for _, r := range reqs {
		if err, ok := s.errs[r.Identity]; ok {
			out[r.Identity] = recommender.InputsResult{Err: err}
			continue
		}
		in := s.inputs[r.Identity]
		if in == nil {
			in = recommender.NewInputs()
		}
		res := recommender.InputsResult{Inputs: in}
		if r.NodeSizes > 0 {
			res.BySize = maps.Clone(s.bySize[r.Identity])
		}
		out[r.Identity] = res
	}
	return out
}

// FetchHistory answers every request from what SetHistory, Fail and
// FailHistory configured.
func (s *StaticInputs) FetchHistory(
	_ context.Context,
	span recommender.Span,
	cfg sustainv1alpha1.ResourcesConfigs,
	reqs []recommender.InputsRequest,
) map[promclient.WorkloadIdentity]recommender.HistoryResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.historyCalls = append(s.historyCalls, HistoryCall{Span: span, Resources: *cfg.DeepCopy(), Requests: slices.Clone(reqs)})
	out := make(map[promclient.WorkloadIdentity]recommender.HistoryResult, len(reqs))
	for _, r := range reqs {
		if err, ok := s.errs[r.Identity]; ok {
			out[r.Identity] = recommender.HistoryResult{Err: err}
			continue
		}
		if err, ok := s.historyErrs[r.Identity]; ok {
			out[r.Identity] = recommender.HistoryResult{Err: err}
			continue
		}
		h := s.histories[r.Identity]
		if h == nil {
			h = emptyHistory(span)
		}
		out[r.Identity] = recommender.HistoryResult{History: h}
	}
	return out
}

// emptyHistory holds empty inputs at every instant of span.
func emptyHistory(span recommender.Span) *recommender.History {
	var points []recommender.HistoryPoint
	for at := span.Start; span.Step > 0 && !at.After(span.End); at = at.Add(span.Step) {
		points = append(points, recommender.HistoryPoint{At: at, Inputs: recommender.NewInputs()})
	}
	return recommender.NewHistory(points)
}

// Calls returns every FetchInputs call, oldest first.
func (s *StaticInputs) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// HistoryCalls returns every FetchHistory call, oldest first.
func (s *StaticInputs) HistoryCalls() []HistoryCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.historyCalls)
}

// Requested reports whether any FetchInputs call asked for id.
func (s *StaticInputs) Requested(id promclient.WorkloadIdentity) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, call := range s.calls {
		for _, r := range call.Requests {
			if r.Identity == id {
				return true
			}
		}
	}
	return false
}

// StaticCapacity serves every pod, whatever it asks of a node, Offers as the
// nodes it can land on, or one node offering Capacity when that is set (a
// resource Capacity lacks is offered without bound). With neither, the
// candidates are those of Nodes with Pods running on them and Storage, as the
// cluster would answer; Nodes and Pods are always the cluster's sizes. Err fails every read.
// The zero value knows no node, so no identity is fitted to one and the
// cluster has no node size.
type StaticCapacity struct {
	Capacity corev1.ResourceList
	Offers   []capacity.Offer
	Nodes    []corev1.Node
	Pods     []corev1.Pod
	Storage  capacity.Storage
	Err      error
}

var _ recommender.Capacity = StaticCapacity{}

func (c StaticCapacity) Candidates(_ context.Context, at time.Time, pods []capacity.Placement) (capacity.Candidates, error) {
	switch {
	case c.Err != nil:
		return capacity.Candidates{}, c.Err
	case len(c.Offers) > 0:
		return capacity.Candidates{Offers: c.Offers, Nodes: len(c.Offers)}, nil
	case len(c.Capacity) > 0:
		offer := capacity.Offer{CPU: resource.MustParse("1M"), Memory: resource.MustParse("1Ei")}
		if q, ok := c.Capacity[corev1.ResourceCPU]; ok {
			offer.CPU = q
		}
		if q, ok := c.Capacity[corev1.ResourceMemory]; ok {
			offer.Memory = q
		}
		return capacity.Candidates{Offers: []capacity.Offer{offer}, Nodes: 1}, nil
	}
	return capacity.NodesOf(c.Nodes, c.Pods, c.Storage).Candidates(at, pods...), nil
}

func (c StaticCapacity) Sizes(context.Context) (capacity.Sizes, error) {
	if c.Err != nil {
		return capacity.Sizes{}, c.Err
	}
	return capacity.SizesOf(c.Nodes, c.Pods), nil
}

// StaticBounds serves each namespace the bounds ByNamespace holds for it and
// none to any other, or fails every read with Err. The zero value knows no
// LimitRange, so no identity is bounded by one.
type StaticBounds struct {
	ByNamespace map[string]limitrange.Bounds
	Err         error
}

var _ recommender.Bounds = StaticBounds{}

func (b StaticBounds) ForNamespace(_ context.Context, namespace string) (limitrange.Bounds, error) {
	if b.Err != nil {
		return nil, b.Err
	}
	return b.ByNamespace[namespace], nil
}
