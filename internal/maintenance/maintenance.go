// Package maintenance reads a Policy's maintenance windows: how far applying a
// Recommendation may disturb a running pod at an instant, and when that
// changes.
package maintenance

import (
	"fmt"
	"slices"
	"time"
	// The zones must load in a binary run where the system has no zone database.
	_ "time/tzdata"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
)

// Level is how far a pass may disturb a running pod. Each level allows what
// the one before it does, and more.
type Level int

const (
	// Nothing leaves every running pod as it is.
	Nothing Level = iota
	// IncreaseInPlace allows the in-place increases that restart no container.
	IncreaseInPlace
	// ResizeInPlace allows every in-place resize that restarts no container.
	ResizeInPlace
	// Everything allows evictions and resizes that restart a container too.
	Everything
)

func (l Level) String() string {
	switch l {
	case IncreaseInPlace:
		return string(sustainv1alpha1.MaintenanceAllowIncreaseInPlace)
	case ResizeInPlace:
		return string(sustainv1alpha1.MaintenanceAllowResizeInPlace)
	case Everything:
		return string(sustainv1alpha1.MaintenanceAllowEverything)
	}
	return "Nothing"
}

func levelOf(allow sustainv1alpha1.MaintenanceAllow) Level {
	switch allow {
	case sustainv1alpha1.MaintenanceAllowIncreaseInPlace:
		return IncreaseInPlace
	case sustainv1alpha1.MaintenanceAllowResizeInPlace:
		return ResizeInPlace
	}
	return Everything
}

// Schedule is a Policy's maintenance windows. The zero Schedule has none, and
// allows everything at any time.
type Schedule struct {
	restricted bool
	zone       *time.Location
	windows    []window
}

// window is open from hour:minute on each of its days for length, both read on
// the wall clock: 24h from midnight ends at midnight on the days the clocks
// change too.
type window struct {
	days         [7]bool
	hour, minute int
	length       time.Duration
	allow        Level
}

// maxLength is the longest window the CRD accepts.
const maxLength = 7 * 24 * time.Hour

// Of reads m, nil for a Policy that sets none. Windows that cannot be read, a
// time zone that does not exist above all, come back as an error and a Schedule
// that allows nothing at any time: the hours asked for are unknown, and none of
// them may be taken for an open window.
func Of(m *sustainv1alpha1.Maintenance) (Schedule, error) {
	if m == nil || len(m.Windows) == 0 {
		return Schedule{}, nil
	}
	closed := Schedule{restricted: true, zone: time.UTC}
	zone, err := time.LoadLocation(m.TimeZone)
	if err != nil {
		return closed, fmt.Errorf("maintenance time zone %q: %w", m.TimeZone, err)
	}
	s := Schedule{restricted: true, zone: zone}
	for i, w := range m.Windows {
		parsed, err := parse(w)
		if err != nil {
			return closed, fmt.Errorf("maintenance window %d: %w", i, err)
		}
		s.windows = append(s.windows, parsed)
	}
	return s, nil
}

var weekdays = map[sustainv1alpha1.Weekday]time.Weekday{
	"Mon": time.Monday, "Tue": time.Tuesday, "Wed": time.Wednesday, "Thu": time.Thursday,
	"Fri": time.Friday, "Sat": time.Saturday, "Sun": time.Sunday,
}

func parse(w sustainv1alpha1.MaintenanceWindow) (window, error) {
	start, err := time.Parse("15:04", w.Start)
	if err != nil {
		return window{}, err
	}
	length, err := time.ParseDuration(w.Duration)
	if err != nil {
		return window{}, err
	}
	if length <= 0 || length > maxLength {
		return window{}, fmt.Errorf("duration %s is not within 168h", w.Duration)
	}
	out := window{hour: start.Hour(), minute: start.Minute(), length: length, allow: levelOf(w.Allow)}
	for _, d := range w.Days {
		day, ok := weekdays[d]
		if !ok {
			return window{}, fmt.Errorf("unknown day %q", d)
		}
		out.days[day] = true
	}
	if len(w.Days) == 0 {
		out.days = [7]bool{true, true, true, true, true, true, true}
	}
	return out, nil
}

// Restricted reports whether the Policy has windows at all.
func (s Schedule) Restricted() bool { return s.restricted }

// Zone is the time zone the windows are read in.
func (s Schedule) Zone() *time.Location { return s.zone }

// span is one opening of a window.
type span struct {
	from, to time.Time
	allow    Level
}

// around returns every opening that may hold an instant from t to a week after
// it.
func (s Schedule) around(t time.Time) []span {
	const lookback, lookahead = 8, 8
	y, m, d := t.In(s.zone).Date()
	var out []span
	for _, w := range s.windows {
		for offset := -lookback; offset <= lookahead; offset++ {
			if !w.days[time.Date(y, m, d+offset, 12, 0, 0, 0, s.zone).Weekday()] {
				continue
			}
			from := wallClock(s.zone, y, m, d+offset, w.hour, w.minute)
			to := wallClock(s.zone, y, m, d+offset, w.hour, w.minute+int(w.length/time.Minute))
			out = append(out, span{from: from, to: to, allow: w.allow})
		}
	}
	return out
}

// wallClock is the instant the clocks of zone show the given time. One they
// skip, going forward, is the instant they do: time.Date would give one an
// offset before or after it, whichever the zone makes it pick.
func wallClock(zone *time.Location, year int, month time.Month, day, hour, minute int) time.Time {
	t := time.Date(year, month, day, hour, minute, 0, 0, zone)
	asked := time.Date(year, month, day, hour, minute, 0, 0, time.UTC)
	_, offset := t.Zone()
	shown := t.Add(time.Duration(offset) * time.Second)
	before, after := t.ZoneBounds()
	switch {
	case shown.Before(asked):
		return after
	case shown.After(asked):
		return before
	}
	return t
}

func levelAt(spans []span, t time.Time) Level {
	level := Nothing
	for _, o := range spans {
		if !t.Before(o.from) && t.Before(o.to) {
			level = max(level, o.allow)
		}
	}
	return level
}

// At is what is allowed at t: what the open window allows, the most permissive
// one when several are, and nothing when none is.
func (s Schedule) At(t time.Time) Level {
	if !s.restricted {
		return Everything
	}
	return levelAt(s.around(t), t)
}

// Next is the first instant after t at which what is allowed changes, and what
// it changes to. ok is false when it never does.
func (s Schedule) Next(t time.Time) (at time.Time, to Level, ok bool) {
	return s.first(t, func(before, then Level) bool { return then != before })
}

// NextWider is the first instant after t at which more is allowed than just
// before it, which may be less than at t. ok is false when there is none.
func (s Schedule) NextWider(t time.Time) (at time.Time, ok bool) {
	at, _, ok = s.first(t, func(before, then Level) bool { return then > before })
	return at, ok
}

func (s Schedule) first(t time.Time, is func(before, then Level) bool) (time.Time, Level, bool) {
	if !s.restricted {
		return time.Time{}, Everything, false
	}
	spans := s.around(t)
	before := levelAt(spans, t)
	// The windows repeat every week, so what has not happened in the next one
	// never does. The openings read past it are not all there.
	y, m, d := t.In(s.zone).Date()
	horizon := time.Date(y, m, d+8, 0, 0, 0, 0, s.zone)
	var edges []time.Time
	for _, o := range spans {
		for _, e := range []time.Time{o.from, o.to} {
			if e.After(t) && e.Before(horizon) {
				edges = append(edges, e)
			}
		}
	}
	slices.SortFunc(edges, time.Time.Compare)
	for _, e := range edges {
		then := levelAt(spans, e)
		if is(before, then) {
			return e, then, true
		}
		before = then
	}
	return time.Time{}, before, false
}
