package calendar

import (
	"errors"
	"testing"
	"time"

	"github.com/flowdsl/integrations/packet"
)

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	l, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestTimedEventKeepsItsInstantsInAnyZone(t *testing.T) {
	// 00:30Z-01:30Z on 2027-03-28 crosses Warsaw's switch to summer time
	// (01:00Z): 01:30 CET to 03:30 CEST, still one hour.
	start := time.Date(2027, 3, 28, 0, 30, 0, 0, time.UTC)
	tm, err := TimesOf(start, start.Add(time.Hour), "Europe/Warsaw", false)
	if err != nil {
		t.Fatal(err)
	}
	if tm.Start.Format(time.RFC3339) != "2027-03-28T01:30:00+01:00" || tm.End.Format(time.RFC3339) != "2027-03-28T03:30:00+02:00" {
		t.Errorf("got %s .. %s", tm.Start.Format(time.RFC3339), tm.End.Format(time.RFC3339))
	}
	if !tm.Start.Equal(start) || tm.End.Sub(tm.Start) != time.Hour {
		t.Error("a time zone moved the event")
	}
	if tm, _ := TimesOf(start, start.Add(time.Hour), "", false); tm.Start.Location() != time.UTC || tm.Zone != "" {
		t.Errorf("no zone: %v %q", tm.Start, tm.Zone)
	}
}

func TestAllDayEventsNeedWholeDaysInTheirZone(t *testing.T) {
	waw := zone(t, "Europe/Warsaw")
	start := time.Date(2026, 10, 25, 0, 0, 0, 0, waw) // a 25-hour day
	tm, err := TimesOf(start, time.Date(2026, 10, 26, 0, 0, 0, 0, waw), "Europe/Warsaw", true)
	if err != nil || tm.StartDate != "2026-10-25" || tm.EndDate != "2026-10-26" {
		t.Fatalf("%+v %v", tm, err)
	}
	var inv *InvalidError
	for name, c := range map[string]struct {
		s, e time.Time
		z    string
	}{
		"no zone":         {start, start.AddDate(0, 0, 1), ""},
		"not at midnight": {start.Add(time.Hour), start.AddDate(0, 0, 1), "Europe/Warsaw"},
		"UTC midnight":    {time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), "Europe/Warsaw"},
		"empty":           {start, start, "Europe/Warsaw"},
	} {
		if _, err := TimesOf(c.s, c.e, c.z, true); !errors.As(err, &inv) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, z := range []string{"Local", "Mars/Olympus", "+01:00"} {
		if _, err := TimesOf(start, start.Add(time.Hour), z, false); !errors.As(err, &inv) {
			t.Errorf("zone %q accepted: %v", z, err)
		}
	}
}

func TestStartOfDayWhereMidnightIsSkipped(t *testing.T) {
	// Chile moves its clocks forward at local midnight: 2026-09-06 begins at 01:00.
	scl := zone(t, "America/Santiago")
	noon := time.Date(2026, 9, 6, 12, 0, 0, 0, scl)
	s := StartOfDay(noon)
	if s.Day() != 6 || s.Add(-time.Second).Day() != 5 {
		t.Fatalf("start of day = %s", s.Format(time.RFC3339))
	}
	tm, err := TimesOf(s, StartOfDay(noon.AddDate(0, 0, 1)), "America/Santiago", true)
	if err != nil || tm.StartDate != "2026-09-06" || tm.EndDate != "2026-09-07" {
		t.Fatalf("%+v %v", tm, err)
	}
	d, err := DayStart("2026-09-06", scl)
	if err != nil || !d.Equal(s) {
		t.Errorf("DayStart = %v %v, want %v", d, err, s)
	}
}

func TestGuests(t *testing.T) {
	g, err := Guests([]packet.Address{{Name: " Anna ", Address: "anna@example.com"}, {Address: "ANNA@example.com"}, {Address: "Me@Example.com"}, {Address: "bo@example.com"}}, "me@example.com")
	if err != nil || len(g) != 2 || g[0].Name != "Anna" || g[1].Address != "bo@example.com" {
		t.Fatalf("%+v %v", g, err)
	}
	if got := Addresses(g); len(got) != 2 || got[0] != "anna@example.com" {
		t.Errorf("addresses = %v", got)
	}
	if Addresses(nil) != nil {
		t.Error("no guests must be nil (omitted)")
	}
	for _, bad := range []string{"", "anna", "Anna <anna@example.com>", "a@b, c@d"} {
		if _, err := Guests([]packet.Address{{Address: bad}}, ""); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
