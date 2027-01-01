package surgewatch

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/wlrcache"
)

// levels is what Prometheus answers the watch query with at one tick: the
// level of each container in a watched condition, keyed
// "namespace/kind/name/container/resource" for a surge, and with "/capped"
// after it for a container capped at its limit.
type levels map[string]float64

// prometheus answers the watch query with the levels it was last given, or
// fails it.
type prometheus struct {
	mu      sync.Mutex
	levels  levels
	err     error
	queries int
}

func (p *prometheus) QueryByLabels(context.Context, string, ...string) (map[string]float64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queries++
	if p.err != nil {
		return nil, p.err
	}
	out := make(map[string]float64, len(p.levels))
	for k, v := range p.levels {
		if strings.Count(k, "/") == 4 {
			k += "/surge"
		}
		out[strings.ReplaceAll(k, "/", "|")] = v
	}
	return out, nil
}

func (p *prometheus) asked() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.queries
}

// recommendation is the WorkloadRecommendation of Deployment name in
// namespace prod, governed by policy.
func recommendation(name, policy string) *sustainv1alpha1.WorkloadRecommendation {
	return &sustainv1alpha1.WorkloadRecommendation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: wlrcache.Name("Deployment", name)},
		Spec: sustainv1alpha1.WorkloadRecommendationSpec{
			WorkloadRef: sustainv1alpha1.WorkloadReference{Kind: "Deployment", Namespace: "prod", Name: name},
			Policy:      policy,
		},
		Status: sustainv1alpha1.WorkloadRecommendationStatus{Outcome: sustainv1alpha1.OutcomeComputed},
	}
}

// watch is a Watcher over a fake Prometheus, a fake cluster and a fake clock,
// with what it sent and counted.
type watch struct {
	*Watcher
	t          *testing.T
	clock      *testingclock.FakeClock
	prometheus *prometheus
	cluster    client.Client

	// full makes the trigger channel refuse every Policy.
	full      bool
	sent      []string
	triggered []string
	failures  int
}

func newWatch(t *testing.T, objs ...client.Object) *watch {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := sustainv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	w := &watch{
		t:          t,
		clock:      testingclock.NewFakeClock(time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)),
		prometheus: &prometheus{},
		cluster:    fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build(),
	}
	w.Watcher = w.restarted()
	return w
}

// restarted is a new Watcher over the same Prometheus, cluster and clock: it
// remembers nothing.
func (w *watch) restarted() *Watcher {
	return &Watcher{
		Querier: w.prometheus,
		Reader:  w.cluster,
		Clock:   w.clock,
		Trigger: func(policy string) bool {
			if w.full {
				return false
			}
			w.sent = append(w.sent, policy)
			return true
		},
		Triggered: func(resource string) { w.triggered = append(w.triggered, resource) },
		Failed:    func() { w.failures++ },
	}
}

// minute moves the clock a minute on, has Prometheus answer with at, and runs
// the tick of that minute. It returns the Policies the tick sent.
func (w *watch) minute(at levels) []string {
	w.t.Helper()
	w.clock.Step(period)
	w.prometheus.mu.Lock()
	w.prometheus.levels = at
	w.prometheus.mu.Unlock()
	before := len(w.sent)
	w.tick(context.Background())
	return slices.Clone(w.sent[before:])
}

// minutes runs n ticks answered alike and returns every Policy they sent.
func (w *watch) minutes(n int, at levels) []string {
	w.t.Helper()
	var sent []string
	for range n {
		sent = append(sent, w.minute(at)...)
	}
	return sent
}

func wantSent(t *testing.T, when string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: sent %v, want %v", when, got, want)
	}
}

// A container that stays above its request starts one pass of its Policy,
// however long it stays there.
func TestWatcher_AContainerThatStaysAboveTriggersOnce(t *testing.T) {
	w := newWatch(t, recommendation("web", "p"))
	above := levels{"prod/Deployment/web/app/cpu": 0.7}

	wantSent(t, "the first minute above", w.minute(above), "p")
	wantSent(t, "the next three hours above", w.minutes(180, above))

	if !slices.Equal(w.triggered, []string{"cpu"}) {
		t.Errorf("counted %v, want one trigger for cpu", w.triggered)
	}
}

// A container capped at its limit starts one pass of its Policy, however long
// it stays capped there: one the raise's ceiling holds, or whose Policy
// ignores caps, gets no higher limit from a pass. It starts another only when
// it is capped at a limit more than 10% higher, as after a raise, and none
// when the limit moved by less or is a lower one. A container whose pods
// already run with the raised limit is not in the answer at all: the query
// leaves it out.
func TestWatcher_ACappedContainerTriggersOncePerLimit(t *testing.T) {
	w := newWatch(t, recommendation("web", "p"))
	at := func(cores float64) levels { return levels{"prod/Deployment/web/app/cpu/capped": cores} }

	wantSent(t, "the first minute capped at 1 core", w.minute(at(1)), "p")
	wantSent(t, "the next three hours capped there", w.minutes(180, at(1)))
	wantSent(t, "no longer capped", w.minutes(5, levels{}))
	wantSent(t, "capped at 1 core again", w.minutes(5, at(1)))
	wantSent(t, "capped at the 1.2 it was raised to", w.minute(at(1.2)), "p")
	wantSent(t, "the next hour capped there", w.minutes(60, at(1.2)))
	wantSent(t, "capped at a lower limit", w.minutes(5, at(1)))
	wantSent(t, "capped a millicore higher", w.minutes(5, at(1.201)))
	wantSent(t, "capped at 1.3, less than a tenth higher", w.minutes(5, at(1.3)))
	wantSent(t, "capped at 1.33", w.minute(at(1.33)), "p")

	if !slices.Equal(w.triggered, []string{"cpu", "cpu", "cpu"}) {
		t.Errorf("counted %v, want three triggers for cpu", w.triggered)
	}
}

// A cap and a surge of one container are recorded apart: the level a surge
// was served at says nothing of the limit the container is capped at, on the
// same resource or not.
func TestWatcher_ACapAndASurgeAreServedApart(t *testing.T) {
	w := newWatch(t, recommendation("web", "p"))
	surging := levels{"prod/Deployment/web/app/cpu": 2}
	both := levels{"prod/Deployment/web/app/cpu": 2, "prod/Deployment/web/app/cpu/capped": 1}

	wantSent(t, "above its request at 2 cores", w.minute(surging), "p")
	wantSent(t, "still above", w.minutes(3, surging))
	wantSent(t, "capped at 1 core too", w.minute(both), "p")
	wantSent(t, "the next hour", w.minutes(60, both))
}

// A new level is more than 20% above the one the last sent pass saw: 19% more
// starts nothing, more than 20% starts one pass, and that level is the next
// one to pass.
func TestWatcher_ANewLevelIsMoreThanAFifthAboveTheLastServed(t *testing.T) {
	w := newWatch(t, recommendation("web", "p"))
	at := func(cores float64) levels { return levels{"prod/Deployment/web/app/cpu": cores} }

	wantSent(t, "at 1 core", w.minute(at(1)), "p")
	wantSent(t, "19% above", w.minutes(5, at(1.19)))
	wantSent(t, "21% above", w.minute(at(1.21)), "p")
	wantSent(t, "19% above the new level", w.minutes(5, at(1.21*1.19)))
	wantSent(t, "21% above the new level", w.minute(at(1.21*1.21)), "p")
}

// A pass covers every identity of its Policy: two identities above their
// requests send it once, and both are served, so neither sends it again,
// whichever is read first.
func TestWatcher_OnePassServesEveryContainerOfItsPolicy(t *testing.T) {
	w := newWatch(t, recommendation("web", "p"), recommendation("api", "p"))
	above := levels{
		"prod/Deployment/web/app/cpu":      0.7,
		"prod/Deployment/api/app/memory":   1 << 30,
		"prod/Deployment/api/proxy/memory": 1 << 28,
	}

	wantSent(t, "both above", w.minute(above), "p")
	wantSent(t, "the next ten minutes", w.minutes(10, above))

	if !slices.Equal(w.triggered, []string{"cpu", "memory"}) {
		t.Errorf("counted %v, want the pass counted once under each resource that rose", w.triggered)
	}
}

// A container that was not the one to rise is served by the pass all the
// same, at the level it was at then: it sends its Policy only past that.
func TestWatcher_AContainerServedByAnothersPassIsRecordedAtItsLevel(t *testing.T) {
	w := newWatch(t, recommendation("web", "p"), recommendation("api", "p"))
	web := func(cores float64) levels {
		return levels{"prod/Deployment/web/app/cpu": cores, "prod/Deployment/api/app/cpu": 2}
	}
	wantSent(t, "both above", w.minute(web(1)), "p")
	wantSent(t, "web 10% up", w.minutes(3, web(1.1)))
	rising := web(1.1)
	rising["prod/Deployment/api/app/cpu"] = 3

	wantSent(t, "api 50% up", w.minute(rising), "p")

	rising["prod/Deployment/web/app/cpu"] = 1.3
	wantSent(t, "web 18% above the level the second pass saw", w.minutes(5, rising))
	rising["prod/Deployment/web/app/cpu"] = 1.35
	wantSent(t, "web 23% above it", w.minute(rising), "p")
}

// A level a pass already saw starts no other, even when a later pass of the
// Policy, started for another container, saw the container lower.
func TestWatcher_ARecordedLevelIsNeverLowered(t *testing.T) {
	w := newWatch(t, recommendation("web", "p"), recommendation("api", "p"))
	at := func(web, api float64) levels {
		return levels{"prod/Deployment/web/app/cpu": web, "prod/Deployment/api/app/cpu": api}
	}
	wantSent(t, "both above", w.minute(at(1, 1)), "p")
	wantSent(t, "web lower", w.minutes(3, at(0.6, 1)))
	wantSent(t, "api rises while web is lower", w.minute(at(0.6, 2)), "p")

	wantSent(t, "web back at the level it was served at", w.minutes(5, at(1, 2)))
}

// A Policy is sent at most once per two minutes. A container held back by
// that is not recorded as served: it sends its Policy at the first tick the
// two minutes allow.
func TestWatcher_APolicyIsSentAtMostOncePerTwoMinutes(t *testing.T) {
	w := newWatch(t, recommendation("web", "p"), recommendation("api", "p"), recommendation("jobs", "q"))
	web := levels{"prod/Deployment/web/app/cpu": 0.7}
	both := levels{"prod/Deployment/web/app/cpu": 0.7, "prod/Deployment/api/app/cpu": 0.4}
	wantSent(t, "web above", w.minute(web), "p")

	withJobs := maps.Clone(both)
	withJobs["prod/Deployment/jobs/main/cpu"] = 4
	wantSent(t, "api above a minute later: p held back, q is not", w.minute(withJobs), "q")
	wantSent(t, "two minutes after p was sent", w.minute(withJobs), "p")
	wantSent(t, "afterwards", w.minutes(10, withJobs))
}

// The two minutes are counted between ticks, which the scheduler never spaces
// exactly: a tick that begins a moment early is not held back a whole period
// more.
func TestWatcher_ATickAMomentEarlyIsNotHeldBack(t *testing.T) {
	w := newWatch(t, recommendation("web", "p"), recommendation("api", "p"))
	wantSent(t, "web above", w.minute(levels{"prod/Deployment/web/app/cpu": 0.7}), "p")
	both := levels{"prod/Deployment/web/app/cpu": 0.7, "prod/Deployment/api/app/cpu": 0.4}
	wantSent(t, "a minute later", w.minute(both))

	w.clock.Step(-50 * time.Millisecond)

	wantSent(t, "50ms short of two minutes after", w.minute(both), "p")
}

// A level stays recorded for an hour after its container left its condition:
// back within the hour it sends nothing unless it is back higher, and after
// the hour it sends its Policy again.
func TestWatcher_ALevelIsRememberedForAnHourAfterItsContainerLeft(t *testing.T) {
	above, none := levels{"prod/Deployment/web/app/cpu": 0.7}, levels{}

	w := newWatch(t, recommendation("web", "p"))
	wantSent(t, "above", w.minutes(30, above), "p")
	wantSent(t, "59 minutes below", w.minutes(59, none))
	wantSent(t, "back within the hour", w.minutes(30, above))
	wantSent(t, "59 minutes below again: the hour runs from when it last was above", w.minutes(59, none))
	wantSent(t, "back higher within the hour", w.minute(levels{"prod/Deployment/web/app/cpu": 0.9}), "p")

	w = newWatch(t, recommendation("web", "p"))
	wantSent(t, "above", w.minute(above), "p")
	wantSent(t, "61 minutes below", w.minutes(61, none))
	wantSent(t, "back after the hour", w.minute(above), "p")
}

// The records are in memory: a watcher that restarts sends each Policy with
// a container above its request once more, and once only.
func TestWatcher_ARestartSendsEachPolicyOnce(t *testing.T) {
	w := newWatch(t, recommendation("web", "p"), recommendation("api", "p"), recommendation("jobs", "q"))
	above := levels{
		"prod/Deployment/web/app/cpu":      0.7,
		"prod/Deployment/api/app/cpu":      0.4,
		"prod/Deployment/jobs/main/cpu":    4,
		"prod/Deployment/jobs/main/memory": 1 << 30,
	}
	wantSent(t, "before the restart", w.minutes(10, above), "p", "q")

	w.Watcher = w.restarted()

	wantSent(t, "after the restart", w.minutes(10, above), "p", "q")
}

// An identity with no WorkloadRecommendation, one no Policy has claimed and a
// Conflicted one have no Policy to send. Once one is governed, it sends its
// Policy: nothing was recorded for it meanwhile.
func TestWatcher_AnIdentityNoPolicyGovernsIsSkipped(t *testing.T) {
	conflicted := recommendation("torn", "p")
	conflicted.Status.Outcome = sustainv1alpha1.OutcomeConflicted
	w := newWatch(t, conflicted, recommendation("unclaimed", ""))
	above := levels{
		"prod/Deployment/unknown/app/cpu":   0.7,
		"prod/Deployment/torn/app/cpu":      0.7,
		"prod/Deployment/unclaimed/app/cpu": 0.7,
	}
	wantSent(t, "none governed", w.minutes(5, above))

	if err := w.cluster.Create(context.Background(), recommendation("unknown", "p")); err != nil {
		t.Fatalf("creating the WorkloadRecommendation: %v", err)
	}

	wantSent(t, "one now governed", w.minutes(5, above), "p")
	if w.failures != 0 {
		t.Errorf("%d failures counted, want none: a skipped identity is no failure", w.failures)
	}
}

// A WorkloadRecommendation that cannot be read leaves its identity for the
// next tick, and keeps no other from sending its Policy.
func TestWatcher_AnIdentityWhoseRecommendationCannotBeReadIsAskedAgain(t *testing.T) {
	w := newWatch(t, recommendation("web", "p"), recommendation("api", "q"))
	store, unreadable := w.cluster, true
	w.Reader = interceptor.NewClient(store.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if unreadable && key.Name == wlrcache.Name("Deployment", "web") {
				return errors.New("cache not synced")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	above := levels{"prod/Deployment/web/app/cpu": 0.7, "prod/Deployment/api/app/cpu": 0.7}

	wantSent(t, "web unreadable", w.minutes(3, above), "q")
	unreadable = false
	wantSent(t, "web readable", w.minutes(3, above), "p")
}

// A trigger the channel has no room for is dropped: nothing is recorded as
// served and the Policy's two minutes do not start, so the next tick sends it.
func TestWatcher_AFullChannelDropsWithoutRecording(t *testing.T) {
	w := newWatch(t, recommendation("web", "p"))
	above := levels{"prod/Deployment/web/app/cpu": 0.7}
	w.full = true

	wantSent(t, "no room", w.minutes(3, above))
	if len(w.triggered) != 0 {
		t.Errorf("counted %v, want no trigger counted for a dropped one", w.triggered)
	}
	w.full = false

	wantSent(t, "room at the next tick", w.minute(above), "p")
	wantSent(t, "afterwards", w.minutes(5, above))
}

// A query that fails is counted and asked again at the next tick, where the
// containers above their requests send their Policies as if none had failed.
func TestWatcher_AFailedQueryIsCountedAndAskedAgain(t *testing.T) {
	w := newWatch(t, recommendation("web", "p"))
	above := levels{"prod/Deployment/web/app/cpu": 0.7}
	w.prometheus.err = errors.New("prometheus down")

	wantSent(t, "prometheus down", w.minutes(3, above))
	if w.failures != 3 {
		t.Errorf("%d failures counted, want one per failed tick (3)", w.failures)
	}
	w.prometheus.err = nil

	wantSent(t, "prometheus back", w.minute(above), "p")
	if w.failures != 3 || w.prometheus.asked() != 4 {
		t.Errorf("%d failures and %d queries, want 3 and one query per tick (4)", w.failures, w.prometheus.asked())
	}
}

// A tick that panics is a failed tick: the manager recovers no Runnable's
// panic, so the watcher must not let one out.
func TestWatcher_APanickingTickIsAFailureNotACrash(t *testing.T) {
	w := newWatch(t, recommendation("web", "p"))
	w.Trigger = func(string) bool { panic("trigger gone") }

	w.minute(levels{"prod/Deployment/web/app/cpu": 0.7})

	if w.failures != 1 {
		t.Errorf("%d failures counted, want the panic counted once", w.failures)
	}
}

// Started, the watcher asks once a minute by its clock, on the leader only,
// and returns when its context ends.
func TestWatcher_StartAsksOnceAMinuteUntilItsContextEnds(t *testing.T) {
	w := newWatch(t, recommendation("web", "p"))
	if !w.NeedLeaderElection() {
		t.Error("the watcher must run on the leader only")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Start(ctx) }()
	eventually(t, "the watcher to wait for its first tick", w.clock.HasWaiters)
	if got := w.prometheus.asked(); got != 0 {
		t.Fatalf("%d queries before the first minute, want none", got)
	}

	for minute := 1; minute <= 3; minute++ {
		w.clock.Step(period)
		eventually(t, "the tick of that minute", func() bool { return w.prometheus.asked() == minute })
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Start returned %v, want nil when its context ends", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after its context ended")
	}
}

func TestWatcher_StartFailsWithoutWhatItNeeds(t *testing.T) {
	for name, strip := range map[string]func(*Watcher){
		"querier": func(w *Watcher) { w.Querier = nil },
		"reader":  func(w *Watcher) { w.Reader = nil },
		"clock":   func(w *Watcher) { w.Clock = nil },
		"trigger": func(w *Watcher) { w.Trigger = nil },
	} {
		w := newWatch(t).Watcher
		strip(w)
		if err := w.Start(context.Background()); err == nil {
			t.Errorf("Start without a %s returned no error", name)
		}
	}
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}
