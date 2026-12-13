package calendar

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/packet"
)

var t0 = time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

func TestRangeChecksBoundsAndZone(t *testing.T) {
	var o ListOptions
	cases := []struct {
		start, end time.Time
		zone       string
		ok         bool
	}{
		{t0, t0.Add(24 * time.Hour), "Europe/Warsaw", true},
		{t0, t0.Add(MaxRange), "", true},
		{t0, t0.Add(MaxRange + time.Minute), "", false},
		{t0, t0, "", false},
		{time.Time{}, t0, "", false},
		{t0, t0.Add(time.Hour), "Mars/Base", false},
		{t0, t0.Add(time.Hour), "Local", false},
	}
	for _, c := range cases {
		err := o.Range(c.start, c.end, c.zone)
		if (err == nil) != c.ok {
			t.Errorf("Range(%v, %v, %q) = %v, want ok=%v", c.start, c.end, c.zone, err, c.ok)
		}
		if err != nil && !errors.As(err, new(*InvalidError)) {
			t.Errorf("Range error %T is not an InvalidError", err)
		}
	}
	if err := o.Range(t0, t0.Add(time.Hour), ""); err != nil || o.Zone != time.UTC || o.ZoneName != "" {
		t.Errorf("no zone: %v %v %q", err, o.Zone, o.ZoneName)
	}
}

func TestCalendarIDsDefaultsDedupesAndCaps(t *testing.T) {
	if ids, _ := (ListOptions{}).CalendarIDs(); len(ids) != 1 || ids[0] != Primary {
		t.Errorf("default %v", ids)
	}
	if ids, _ := (ListOptions{Calendars: []string{" work ", "work", "", "primary"}}).CalendarIDs(); strings.Join(ids, ",") != "work,primary" {
		t.Errorf("dedupe %v", ids)
	}
	var many []string
	for i := 0; i <= MaxCalendars; i++ {
		many = append(many, fmt.Sprint("c", i))
	}
	if _, err := (ListOptions{Calendars: many}).CalendarIDs(); err == nil {
		t.Errorf("%d calendars accepted", len(many))
	}
}

func TestTidyKeepsOnlyTimesOfAPrivateEvent(t *testing.T) {
	e := packet.CalendarEvent{
		EventID: "e1", CalendarID: "primary", Start: t0, End: t0.Add(time.Hour), Private: true, ShowAs: "busy", MyResponse: "organizer",
		Title: "Doctor", Location: "Clinic", Description: "bring results", WebLink: "https://calendar.example/e1",
		Organizer: &packet.Address{Address: "me@mail.example"}, Attendees: []packet.Attendee{{Address: "dr@mail.example", Response: "accepted"}},
		OnlineMeeting: true,
	}
	(ListOptions{IncludeDescription: true, MaxDescription: 100}).Tidy(&e, "me@mail.example")
	want := packet.CalendarEvent{EventID: "e1", CalendarID: "primary", Start: t0, End: t0.Add(time.Hour), Private: true, ShowAs: "busy", MyResponse: "organizer"}
	if fmt.Sprintf("%+v", e) != fmt.Sprintf("%+v", want) {
		t.Errorf("private event kept more than its times:\n%+v", e)
	}
}

func TestTidyDropsDescriptionOwnerAndCapsGuests(t *testing.T) {
	e := packet.CalendarEvent{Title: "  Plan  ", Description: "agenda", Attendees: []packet.Attendee{{Address: "ME@mail.example"}}}
	for i := 0; i < MaxAttendees+5; i++ {
		e.Attendees = append(e.Attendees, packet.Attendee{Address: fmt.Sprintf("g%d@mail.example", i), Response: "none"})
	}
	(ListOptions{}).Tidy(&e, "me@mail.example")
	if e.Description != "" || e.Title != "Plan" {
		t.Errorf("description %q title %q", e.Description, e.Title)
	}
	if len(e.Attendees) != MaxAttendees || e.AttendeeCount != MaxAttendees+5 || e.Attendees[0].Address != "g0@mail.example" {
		t.Errorf("guests %d count %d first %v", len(e.Attendees), e.AttendeeCount, e.Attendees[0])
	}
	d := packet.CalendarEvent{Description: strings.Repeat("é", 50)}
	(ListOptions{IncludeDescription: true, MaxDescription: 10}).Tidy(&d, "")
	if d.Description != strings.Repeat("é", 10) || d.Attendees != nil {
		t.Errorf("cut %q attendees %v", d.Description, d.Attendees)
	}
}

func TestResultSortsAndTruncates(t *testing.T) {
	evs := []packet.CalendarEvent{
		{EventID: "c", Start: t0.Add(2 * time.Hour), End: t0.Add(3 * time.Hour)},
		{EventID: "b", CalendarID: "work", Start: t0, End: t0.Add(time.Hour)},
		{EventID: "a", CalendarID: "primary", Start: t0, End: t0.Add(time.Hour)},
	}
	r := (ListOptions{MaxEvents: 2, ZoneName: "Europe/Warsaw"}).Result([]string{"primary", "work"}, evs)
	if len(r.Events) != 2 || !r.Truncated || r.Events[0].EventID != "a" || r.Events[1].EventID != "b" || r.TimeZone != "Europe/Warsaw" {
		t.Errorf("result %+v", r)
	}
	if e := (ListOptions{}).Result(nil, nil); e.Events == nil || e.Truncated {
		t.Errorf("empty %+v", e)
	}
}

func TestNearestDayAndAllDayTimes(t *testing.T) {
	waw, _ := time.LoadLocation("Europe/Warsaw")
	la, _ := time.LoadLocation("America/Los_Angeles")
	// 2026-12-20 in Warsaw, sent shifted into UTC.
	shifted := time.Date(2026, 12, 19, 23, 0, 0, 0, time.UTC)
	for _, loc := range []*time.Location{waw, time.UTC, la} {
		if d := NearestDay(shifted, loc); d != "2026-12-20" && loc != la {
			t.Errorf("%v: %s", loc, d)
		}
	}
	if d := NearestDay(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), la); d != "2026-12-20" {
		t.Errorf("unshifted midnight read in LA: %s", d)
	}
	var e packet.CalendarEvent
	if err := AllDayTimes(&e, "2026-12-20", "2026-12-21", waw); err != nil {
		t.Fatal(err)
	}
	if !e.AllDay || e.Start != time.Date(2026, 12, 19, 23, 0, 0, 0, time.UTC) || e.End != time.Date(2026, 12, 20, 23, 0, 0, 0, time.UTC) || e.EndDate != "2026-12-21" {
		t.Errorf("all day %+v", e)
	}
	if err := AllDayTimes(&e, "20-12-2026", "2026-12-21", waw); err == nil {
		t.Error("bad date accepted")
	}
}

func TestPlainText(t *testing.T) {
	in := `<p>Agenda:</p><ul><li>Q1 &amp; Q2</li></ul><script>x()</script><br>Join <a href="https://meet.example/x">here</a>`
	if got := PlainText(in); got != "Agenda:\nQ1 & Q2\n\nJoin here" {
		t.Errorf("%q", got)
	}
	if PlainText("plain text") != "plain text" {
		t.Error("plain text changed")
	}
}
