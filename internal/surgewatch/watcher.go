// Package surgewatch starts a Policy's pass when one of its containers has
// reached a level its pods do not run for, instead of leaving the rise to the
// reconcile interval: a surge above the request, or a cap at the limit, read
// from Prometheus once a minute. It reads no Policy and no workload, only the
// identity's WorkloadRecommendation to find the Policy to send.
package surgewatch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/noony/k8s-sustain/internal/cache"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/recommender"
	"github.com/noony/k8s-sustain/internal/wlrcache"
)

const (
	// period is how often the watcher asks: as often as the rules it reads
	// are evaluated.
	period = time.Minute

	// cooldown is the least time between two sends of one Policy. A sent
	// pass covers every identity of its Policy, so the containers that rise
	// meanwhile wait for the next one rather than each start a pass.
	cooldown = 2 * time.Minute

	// tickSlack is how much earlier than cooldown a tick may begin and still
	// send: ticks are a period apart give or take the scheduler, and without
	// it the tick two periods after a send would be held back whenever it
	// began a moment early.
	tickSlack = period / 2

	// servedFor is how long a level stays recorded once its container has
	// left its condition: one that comes back within it starts no pass
	// unless it comes back higher.
	servedFor = time.Hour

	// maxServed bounds the records. Past it the least recently seen are
	// forgotten, which costs their Policies one more pass each.
	maxServed = 1 << 16
)

// subject is what a level is recorded for.
type subject struct {
	identity  promclient.WorkloadIdentity
	container string
	resource  string
	condition string
}

// Watcher is a manager Runnable that asks Prometheus once a minute for the
// containers in a watched condition (recommender.ReadWatch) and sends the
// Policy governing each on Trigger.
//
// A pass cannot help every such container: its kind may never be resized, its
// request may be held by a bound, its resize may stay deferred, its limit may
// be raised as far as it goes. So a container starts a pass once per level,
// not once per tick: the watcher records the level each was at when its
// Policy was sent, and sends again only for a container with no record or one
// past its recorded level (recommender.Reached.Past). The records live in
// memory: after a restart each Policy with such a container gets one pass.
type Watcher struct {
	// Querier runs the watch query. Required.
	Querier recommender.WatchQuerier
	// Reader reads the WorkloadRecommendation that names an identity's
	// Policy. Required.
	Reader client.Reader
	// Clock times the ticks, the cooldown and the records. Required.
	Clock clock.WithTicker
	// Trigger asks for a pass of a Policy and reports whether it was asked.
	// It must not wait: a trigger it could not take is asked again at the
	// next tick. Required.
	Trigger func(policy string) bool
	// Triggered is told the resource of each rise a sent pass was started
	// for, once per resource per send. Optional.
	Triggered func(resource string)
	// Failed is told each tick that failed: its query could not be read.
	// Optional.
	Failed func()

	served *cache.LRU[subject, float64]
	sent   map[string]time.Time
}

// NeedLeaderElection keeps the watcher to the replica that reconciles.
func (w *Watcher) NeedLeaderElection() bool { return true }

// Start asks once a period until ctx ends. Only a missing dependency is an
// error: nothing a tick meets stops the manager.
func (w *Watcher) Start(ctx context.Context) error {
	if w.Querier == nil || w.Reader == nil || w.Clock == nil || w.Trigger == nil {
		return errors.New("surge watcher: querier, reader, clock and trigger are all required")
	}
	ticker := w.Clock.NewTicker(period)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C():
			w.tick(ctx)
		}
	}
}

// standing is one container in a watched condition, with the level its
// Policy's last sent pass saw it at, if any.
type standing struct {
	reached recommender.Reached
	subject subject
	served  float64
	known   bool
}

func (s standing) rose() bool { return !s.known || s.reached.Past(s.served) }

// tick asks once and sends the Policies it finds a reason to. A failure is
// logged, counted and left to the next tick; a panic is a failure too, since
// the manager does not recover a Runnable's.
func (w *Watcher) tick(ctx context.Context) {
	logger := log.FromContext(ctx).WithName("surgewatch")
	defer func() {
		if r := recover(); r != nil {
			logger.Error(fmt.Errorf("panic: %v", r), "Surge watch tick panicked")
			w.failed()
		}
	}()
	if w.served == nil {
		w.served = cache.NewLRU[subject, float64](maxServed, servedFor, w.Clock)
		w.sent = map[string]time.Time{}
	}
	at := w.Clock.Now()
	maps.DeleteFunc(w.sent, func(_ string, last time.Time) bool { return at.Sub(last) >= cooldown })

	reached, err := recommender.ReadWatch(ctx, w.Querier)
	if err != nil {
		logger.Error(err, "Surge watch query failed, asking again at the next tick")
		w.failed()
		return
	}

	byPolicy := map[string][]standing{}
	governing := map[promclient.WorkloadIdentity]string{}
	for _, r := range reached {
		s := standing{reached: r, subject: subject{r.Identity, r.Container, r.Resource, r.Condition}}
		if s.served, s.known = w.served.Get(s.subject); s.known {
			w.served.Set(s.subject, s.served)
		}
		policy, seen := governing[r.Identity]
		if !seen {
			var governed bool
			policy, governed, err = wlrcache.GoverningPolicy(ctx, w.Reader, r.Identity)
			if err != nil {
				logger.Error(err, "Surge watch could not read the identity's Policy, asking again at the next tick",
					"namespace", r.Identity.Namespace, "kind", r.Identity.OwnerKind, "name", r.Identity.OwnerName)
			}
			if err != nil || !governed {
				policy = ""
			}
			governing[r.Identity] = policy
		}
		if policy != "" {
			byPolicy[policy] = append(byPolicy[policy], s)
		}
	}
	for _, policy := range slices.Sorted(maps.Keys(byPolicy)) {
		w.send(ctx, at, policy, byPolicy[policy])
	}
}

// send starts a pass of policy when one of its containers rose, and then
// records every one of them at its level, the risen or not: the pass covers
// them all. Held back by the cooldown, or dropped by a full channel, it
// records nothing, so the next tick asks again.
func (w *Watcher) send(ctx context.Context, at time.Time, policy string, standings []standing) {
	var rose []string
	for _, s := range standings {
		if s.rose() && !slices.Contains(rose, s.reached.Resource) {
			rose = append(rose, s.reached.Resource)
		}
	}
	if len(rose) == 0 {
		return
	}
	slices.Sort(rose)
	logger := log.FromContext(ctx).WithName("surgewatch").WithValues("policy", policy)
	if last, ok := w.sent[policy]; ok && at.Sub(last) < cooldown-tickSlack {
		logger.V(1).Info("Surge trigger held back: the Policy was sent less than the cooldown ago")
		return
	}
	if !w.Trigger(policy) {
		logger.Info("Surge trigger dropped: no room on the trigger channel")
		return
	}
	w.sent[policy] = at
	// A container in two conditions, or on both resources, is one container.
	containers := map[subject]struct{}{}
	for _, s := range standings {
		// Never lowered: a level a pass already saw starts no other.
		w.served.Set(s.subject, max(s.served, s.reached.Level))
		containers[subject{identity: s.subject.identity, container: s.subject.container}] = struct{}{}
	}
	logger.Info("Surge trigger sent", "containers", len(containers), "resources", rose)
	if w.Triggered != nil {
		for _, resource := range rose {
			w.Triggered(resource)
		}
	}
}

func (w *Watcher) failed() {
	if w.Failed != nil {
		w.Failed()
	}
}
