package maintenance_test

import (
	"testing"
	"time"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	"github.com/noony/k8s-sustain/internal/maintenance"
)

type windows = []sustainv1alpha1.MaintenanceWindow

var weekdays = []sustainv1alpha1.Weekday{"Mon", "Tue", "Wed", "Thu", "Fri"}

func scheduleOf(t *testing.T, zone string, ws windows) maintenance.Schedule {
	t.Helper()
	s, err := maintenance.Of(&sustainv1alpha1.Maintenance{TimeZone: zone, Windows: ws})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func at(t *testing.T, zone, local string) time.Time {
	t.Helper()
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	out, err := time.ParseInLocation("2006-01-02 15:04:05", local, loc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// 2027-01-04 is a Monday. Paris changes its clocks on 2027-03-28 and
// 2027-10-31, both Sundays, and New York on 2027-03-14.
func TestScheduleAt(t *testing.T) {
	const paris, newYork = "Europe/Paris", "America/New_York"
	skipped := windows{{Start: "02:30", Duration: "2h"}}
	endSkipped := windows{{Start: "01:00", Duration: "90m"}}
	day := windows{{Start: "09:00", Duration: "2h"}}
	night := windows{{Days: []sustainv1alpha1.Weekday{"Mon"}, Start: "22:00", Duration: "8h"}}
	weekend := windows{{Days: []sustainv1alpha1.Weekday{"Sat"}, Start: "00:00", Duration: "48h"}}
	week := windows{{Days: []sustainv1alpha1.Weekday{"Wed"}, Start: "12:00", Duration: "168h"}}
	allDay := windows{{Start: "00:00", Duration: "24h"}}
	layered := windows{
		{Start: "00:00", Duration: "24h", Allow: sustainv1alpha1.MaintenanceAllowIncreaseInPlace},
		{Start: "10:00", Duration: "4h", Allow: sustainv1alpha1.MaintenanceAllowResizeInPlace},
		{Start: "12:00", Duration: "1h", Allow: sustainv1alpha1.MaintenanceAllowEverything},
	}
	touching := windows{
		{Start: "08:00", Duration: "2h", Allow: sustainv1alpha1.MaintenanceAllowIncreaseInPlace},
		{Start: "10:00", Duration: "2h", Allow: sustainv1alpha1.MaintenanceAllowEverything},
	}
	for _, tc := range []struct {
		name    string
		zone    string
		windows windows
		at      string
		want    maintenance.Level
	}{
		{"within a day, before", "UTC", day, "2027-01-04 08:59:59", maintenance.Nothing},
		{"within a day, as it opens", "UTC", day, "2027-01-04 09:00:00", maintenance.Everything},
		{"within a day, the last second", "UTC", day, "2027-01-04 10:59:59", maintenance.Everything},
		{"within a day, as it closes", "UTC", day, "2027-01-04 11:00:00", maintenance.Nothing},
		{"past midnight, in its own day", "UTC", night, "2027-01-04 23:00:00", maintenance.Everything},
		{"past midnight, in the next day", "UTC", night, "2027-01-05 05:59:59", maintenance.Everything},
		{"past midnight, closed", "UTC", night, "2027-01-05 06:00:00", maintenance.Nothing},
		{"past midnight, the morning of its own day", "UTC", night, "2027-01-04 03:00:00", maintenance.Nothing},
		{"48h from Saturday, on Sunday", "UTC", weekend, "2027-01-10 23:59:59", maintenance.Everything},
		{"48h from Saturday, on Monday", "UTC", weekend, "2027-01-11 00:00:00", maintenance.Nothing},
		{"a whole week, before it opens again", "UTC", week, "2027-01-06 11:59:59", maintenance.Everything},
		{"overlapping, the base", "UTC", layered, "2027-01-04 09:00:00", maintenance.IncreaseInPlace},
		{"overlapping, a wider one", "UTC", layered, "2027-01-04 11:00:00", maintenance.ResizeInPlace},
		{"overlapping, the widest", "UTC", layered, "2027-01-04 12:30:00", maintenance.Everything},
		{"overlapping, the wider one again", "UTC", layered, "2027-01-04 13:00:00", maintenance.ResizeInPlace},
		{"touching, the first", "UTC", touching, "2027-01-04 09:59:59", maintenance.IncreaseInPlace},
		{"touching, the second", "UTC", touching, "2027-01-04 10:00:00", maintenance.Everything},
		{"no zone reads as UTC", "", day, "2027-01-04 09:00:00", maintenance.Everything},
		{"hours of its zone in winter", paris, day, "2027-01-04 09:00:00", maintenance.Everything},
		{"hours of its zone in summer", paris, day, "2027-07-05 10:59:59", maintenance.Everything},
		{"a start the clocks skip, before", paris, skipped, "2027-03-28 01:59:59", maintenance.Nothing},
		{"a start the clocks skip, as they do", paris, skipped, "2027-03-28 03:00:00", maintenance.Everything},
		{"a start the clocks skip, its end", paris, skipped, "2027-03-28 04:30:00", maintenance.Nothing},
		{"a start the clocks skip, before, west", newYork, skipped, "2027-03-14 01:59:59", maintenance.Nothing},
		{"a start the clocks skip, as they do, west", newYork, skipped, "2027-03-14 03:00:00", maintenance.Everything},
		{"an end the clocks skip", newYork, endSkipped, "2027-03-14 01:59:59", maintenance.Everything},
		{"an end the clocks skip, closed", newYork, endSkipped, "2027-03-14 03:00:00", maintenance.Nothing},
		{"all day, the day of 23 hours", paris, allDay, "2027-03-28 23:59:59", maintenance.Everything},
		{"all day, the day of 25 hours", paris, allDay, "2027-10-31 23:59:59", maintenance.Everything},
	} {
		t.Run(tc.name, func(t *testing.T) {
			zone := tc.zone
			if zone == "" {
				zone = "UTC"
			}
			if got := scheduleOf(t, tc.zone, tc.windows).At(at(t, zone, tc.at)); got != tc.want {
				t.Errorf("at %s: %v, want %v", tc.at, got, tc.want)
			}
		})
	}
}

// A window that is open all day has no gap and no overlap on the days the
// clocks change, minute by minute.
func TestScheduleAllDayHasNoGap(t *testing.T) {
	s := scheduleOf(t, "Europe/Paris", windows{{Start: "00:00", Duration: "24h"}})
	for _, day := range []string{"2027-03-27", "2027-10-30"} {
		from := at(t, "Europe/Paris", day+" 00:00:00")
		for m := range 3 * 24 * 60 {
			if now := from.Add(time.Duration(m) * time.Minute); s.At(now) != maintenance.Everything {
				t.Fatalf("closed at %s", now)
			}
		}
		if when, to, ok := s.Next(from); ok {
			t.Errorf("changes to %v at %s, want never", to, when)
		}
	}
}

// A window whose every hour the clocks skip does not open that day, whichever
// way the zone resolves them.
func TestScheduleWindowTheClocksSkipWhole(t *testing.T) {
	for zone, day := range map[string]string{"Europe/Paris": "2027-03-28", "America/New_York": "2027-03-14"} {
		s := scheduleOf(t, zone, windows{{Start: "02:15", Duration: "30m"}})
		from := at(t, zone, day+" 00:00:00")
		for m := range 23 * 60 {
			if now := from.Add(time.Duration(m) * time.Minute); s.At(now) != maintenance.Nothing {
				t.Fatalf("%s: open at %s", zone, now)
			}
		}
	}
}

func TestScheduleNext(t *testing.T) {
	weekly := windows{
		{Days: weekdays, Start: "22:00", Duration: "8h"},
		{Days: weekdays, Start: "06:00", Duration: "16h", Allow: sustainv1alpha1.MaintenanceAllowIncreaseInPlace},
	}
	onceAWeek := windows{{Days: []sustainv1alpha1.Weekday{"Mon"}, Start: "10:00", Duration: "1h"}}
	for _, tc := range []struct {
		name      string
		windows   windows
		at        string
		want      string
		wantTo    maintenance.Level
		wantWider string
	}{
		{"by day, the night", weekly, "2027-01-05 12:00:00", "2027-01-05 22:00:00", maintenance.Everything, "2027-01-05 22:00:00"},
		{"by night, less is allowed next", weekly, "2027-01-05 23:00:00", "2027-01-06 06:00:00", maintenance.IncreaseInPlace, "2027-01-06 22:00:00"},
		{"at the weekend, Monday", weekly, "2027-01-09 12:00:00", "2027-01-11 06:00:00", maintenance.IncreaseInPlace, "2027-01-11 06:00:00"},
		{"as it opens, its end", onceAWeek, "2027-01-04 10:00:00", "2027-01-04 11:00:00", maintenance.Nothing, "2027-01-11 10:00:00"},
		{"as it closes, a week later", onceAWeek, "2027-01-04 11:00:00", "2027-01-11 10:00:00", maintenance.Everything, "2027-01-11 10:00:00"},
		{"always open", windows{{Start: "00:00", Duration: "24h", Allow: sustainv1alpha1.MaintenanceAllowResizeInPlace}}, "2027-01-04 11:00:00", "", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, now := scheduleOf(t, "Europe/Paris", tc.windows), at(t, "Europe/Paris", tc.at)
			when, to, ok := s.Next(now)
			if ok != (tc.want != "") || (ok && (!when.Equal(at(t, "Europe/Paris", tc.want)) || to != tc.wantTo)) {
				t.Errorf("Next = %s %v %v, want %s %v", when, to, ok, tc.want, tc.wantTo)
			}
			wider, ok := s.NextWider(now)
			if ok != (tc.wantWider != "") || (ok && !wider.Equal(at(t, "Europe/Paris", tc.wantWider))) {
				t.Errorf("NextWider = %s %v, want %s", wider, ok, tc.wantWider)
			}
		})
	}
}

func TestScheduleWithoutWindowsAllowsEverything(t *testing.T) {
	for name, m := range map[string]*sustainv1alpha1.Maintenance{"no maintenance": nil, "no window": {}} {
		s, err := maintenance.Of(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := s.NextWider(time.Now()); ok || s.Restricted() || s.At(time.Now()) != maintenance.Everything {
			t.Errorf("%s: want everything at any time", name)
		}
	}
}

func TestScheduleThatCannotBeReadNeverOpens(t *testing.T) {
	always := sustainv1alpha1.MaintenanceWindow{Start: "00:00", Duration: "24h"}
	for name, m := range map[string]sustainv1alpha1.Maintenance{
		"unknown zone":  {TimeZone: "Europe/Atlantis", Windows: windows{always}},
		"bad start":     {Windows: windows{always, {Start: "25:00", Duration: "1h"}}},
		"bad duration":  {Windows: windows{always, {Start: "01:00", Duration: "soon"}}},
		"over a week":   {Windows: windows{always, {Start: "01:00", Duration: "169h"}}},
		"unknown day":   {Windows: windows{always, {Days: []sustainv1alpha1.Weekday{"Noday"}, Start: "01:00", Duration: "1h"}}},
		"zero duration": {Windows: windows{always, {Start: "01:00", Duration: "0m"}}},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := maintenance.Of(&m)
			if err == nil {
				t.Error("want an error")
			}
			now := time.Now()
			if _, ok := s.NextWider(now); ok || !s.Restricted() || s.At(now) != maintenance.Nothing {
				t.Error("want nothing allowed at any time")
			}
		})
	}
}
