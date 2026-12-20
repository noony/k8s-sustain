// Package oomwatch implements an active Pod-status watcher that detects
// OOM kills as they happen and exposes them as a fast in-memory signal source
// to the recommender. It complements the Prometheus-based 24h OOM rule path
// by closing the multi-minute latency window between an OOM kill and the next
// Policy reconcile.
package oomwatch

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/types"

	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

// Key identifies an OOM record by identity and container.
type Key struct {
	promclient.WorkloadIdentity
	Container string
	// NodeSize is empty for the record of the identity's kills on every
	// node. A DaemonSet's kill is recorded a second time under the size of
	// the node it happened on, for the variant of that size
	// (docs/adr/0016).
	NodeSize string
}

// OOMRecord is the in-memory representation of an observed OOM kill.
type OOMRecord struct {
	// Container is the container name within the pod that was OOM-killed.
	Container string
	// PolicyName is the Policy governing the source pod (see
	// governance.Decide) — not necessarily the pod's own annotation. Never
	// empty on a recorded event: a pod no Policy governs is never recorded.
	PolicyName string
	// ObservedAt is the wall-clock time at which the watcher first saw the
	// kill. Distinct from TerminatedAt because the watcher may lag a few
	// scrape intervals behind the actual kill.
	ObservedAt time.Time
	// TerminatedAt is the kill's FinishedAt — the kernel-reported time the
	// container exited — from its last termination, or from its current one
	// for a container that will not restart.
	TerminatedAt time.Time
	// RestartCount is the container restart count at the moment we observed
	// the OOM. Used together with TerminatedAt as a dedup key so we only emit
	// one record per distinct kill.
	RestartCount int32
	// PodName / PodUID identify the most-recent source pod. The watcher only
	// keeps the latest pod that contributed to this record.
	PodName string
	PodUID  string
	// OOMLimitBytes is the container's memory limit at the time of the kill:
	// the one the kubelet applied, else the source pod spec's. Zero when the
	// container had no memory limit (uncommon for OOMKilled but possible if
	// the kill was triggered by the node-level cgroup).
	OOMLimitBytes int64
}

// Source is the read-only API consumed by the recommender, which decides
// which of the observations it returns are still recent.
type Source interface {
	// ByWorkload returns an identity's per-container records, none older than
	// the source's retention. Returns an empty map when there is nothing.
	ByWorkload(id promclient.WorkloadIdentity) map[string]*OOMRecord
	// BySize returns, per node size, the per-container records of an
	// identity's kills on nodes of that size, as ByWorkload returns those on
	// every node. Only a DaemonSet has any.
	BySize(id promclient.WorkloadIdentity) map[string]map[string]*OOMRecord
}

// Sink is the write-only API used by the watcher to persist observations.
// The Cache type implements both Sink and Source; keeping them separate lets
// the watcher be unit-tested against a fake sink without importing the cache.
type Sink interface {
	// Record stores an OOM observation. Returns true when the record is new
	// (i.e. distinct from any existing entry for the same Key by
	// RestartCount + TerminatedAt). Returns false for duplicates so the
	// watcher can skip notifying downstream subscribers.
	//
	// Concurrent reconciles of several pods of one workload share a Key, so
	// the slot holds a per-field merge, not the last write: identity and
	// timestamps come from the newest observation by (TerminatedAt,
	// RestartCount), while OOMLimitBytes is the max across every writer — the
	// largest limit that still got OOM-killed is the only useful memory-floor
	// anchor. See Cache.Record.
	Record(key Key, record OOMRecord) bool

	// AlreadyResolved reports whether this exact container termination —
	// identified by pod UID + container name + restart count + terminated-at,
	// all readable straight off the Pod object with zero apiserver calls —
	// has already been fully resolved by an earlier Reconcile pass, whether
	// or not that pass found a managing Policy.
	//
	// It lets Reconcile skip the owner/Namespace walk on repeat status events:
	// Pod status updates fire on every unrelated field change, but a kill's
	// restart count and terminated-at only change with a new kill. It cannot
	// reuse Record's Key-based dedup, because that Key names the resolved
	// workload the owner walk would first have to produce.
	//
	// Checking and marking are deliberately two calls: MarkResolved runs only
	// after the owner/Namespace reads succeed, so a transient read failure is
	// retried with backoff instead of being permanently suppressed.
	AlreadyResolved(podUID types.UID, container string, restartCount int32, terminatedAt time.Time) bool

	// MarkResolved records that this exact container termination (see
	// AlreadyResolved) has now been resolved. Called once per fresh
	// termination, only after the owner and Namespace reads that resolution
	// needed have returned without error — see AlreadyResolved's doc for why
	// that ordering is load-bearing.
	MarkResolved(podUID types.UID, container string, restartCount int32, terminatedAt time.Time)
}

// EventHandler is invoked by the watcher whenever a new (deduped) OOM record
// is added to the cache. The controller wires this to a source.Channel that
// enqueues the owning Policy for immediate reconciliation.
//
// Implementations must not block; the watcher calls this synchronously from
// its reconcile path.
type EventHandler interface {
	OnOOMDetected(ctx context.Context, key Key, record OOMRecord)
}

// EventHandlerFunc adapts an ordinary function to EventHandler.
type EventHandlerFunc func(ctx context.Context, key Key, record OOMRecord)

// OnOOMDetected implements EventHandler.
func (f EventHandlerFunc) OnOOMDetected(ctx context.Context, key Key, record OOMRecord) {
	f(ctx, key, record)
}
