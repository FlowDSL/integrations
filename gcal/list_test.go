package gcal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flowdsl/integrations/calendar"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// fakeEvents is Google's events.list for a few calendars: each has an
// accessRole and pages of items. Anything else fails the test.
type fakeEvents struct {
	t     *testing.T
	mu    sync.Mutex
	cals  map[string]fakeCal
	calls []string
}

type fakeCal struct {
	role, zone string
	pages      [][]map[string]any
	status     int // answer this status instead
}

func (f *fakeEvents) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
	if r.Header.Get("Authorization") != "Bearer secret-token" {
		f.t.Errorf("auth header %q", r.Header.Get("Authorization"))
	}
	id, ok := strings.CutPrefix(r.URL.Path, "/calendars/")
	id, ok2 := strings.CutSuffix(id, "/events")
	if r.Method != http.MethodGet || !ok || !ok2 {
		f.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected", http.StatusInternalServerError)
		return
	}
	q := r.URL.Query()
	if q.Get("singleEvents") != "true" || q.Get("orderBy") != "startTime" || q.Get("timeMin") == "" || q.Get("timeMax") == "" {
		f.t.Errorf("query %s", r.URL.RawQuery)
	}
	cal, ok := f.cals[id]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":{"code":404,"message":"Not Found","errors":[{"reason":"notFound"}]}}`))
		return
	}
	if cal.status != 0 {
		w.WriteHeader(cal.status)
		w.Write([]byte(`{"error":{"code":401,"message":"Invalid Credentials","errors":[{"reason":"authError"}]}}`))
		return
	}
	page := 0
	if tok := q.Get("pageToken"); tok != "" {
		page = int(tok[len(tok)-1] - '0')
	}
	body := map[string]any{"accessRole": cal.role, "timeZone": cal.zone, "items": cal.pages[page]}
	if page+1 < len(cal.pages) {
		body["nextPageToken"] = "p" + string(rune('0'+page+1))
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}

func listClient(t *testing.T, cals map[string]fakeCal) (*Client, *fakeEvents) {
	t.Helper()
	f := &fakeEvents{t: t, cals: cals}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := New(connect.Account{Provider: connect.Google, Address: "me@mail.example", AccessToken: "secret-token"}, WithBaseURL(srv.URL), WithRetry(0, time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return c, f
}

func day(t *testing.T, zone string) calendar.ListOptions {
	t.Helper()
	var o calendar.ListOptions
	loc, _ := time.LoadLocation(zone)
	s := time.Date(2026, 12, 14, 0, 0, 0, 0, loc)
	if err := o.Range(s, s.AddDate(0, 0, 1), zone); err != nil {
		t.Fatal(err)
	}
	o.MaxEvents, o.MaxDescription = 250, 2000
	return o
}

var meeting = map[string]any{
	"id": "ev1", "status": "confirmed", "htmlLink": "https://calendar.google.com/event?eid=ev1",
	"summary": "Plan Q1 with Ada", "description": "<p>Agenda: <b>budget</b></p>", "location": "Room 2",
	"start":       map[string]any{"dateTime": "2026-12-14T10:00:00+01:00", "timeZone": "Europe/Warsaw"},
	"end":         map[string]any{"dateTime": "2026-12-14T11:00:00+01:00", "timeZone": "Europe/Warsaw"},
	"organizer":   map[string]any{"email": "ada@mail.example", "displayName": "Ada"},
	"hangoutLink": "https://meet.google.com/abc-defg-hij",
	"attendees": []map[string]any{
		{"email": "ada@mail.example", "displayName": "Ada", "organizer": true, "responseStatus": "accepted"},
		{"email": "me@mail.example", "self": true, "responseStatus": "tentative"},
		{"email": "room2@resource.calendar.google.com", "resource": true, "responseStatus": "accepted"},
		{"email": "bo@mail.example", "optional": true, "responseStatus": "needsAction"},
	},
	"recurringEventId": "series1",
}

func TestListEventsReadsADayOfTheOwnersCalendar(t *testing.T) {
	private := map[string]any{
		"id": "ev2", "status": "confirmed", "visibility": "private", "summary": "Doctor", "location": "Clinic",
		"start": map[string]any{"dateTime": "2026-12-14T08:00:00+01:00"}, "end": map[string]any{"dateTime": "2026-12-14T09:00:00+01:00"},
		"organizer": map[string]any{"email": "me@mail.example", "self": true},
	}
	allDay := map[string]any{
		"id": "ev3", "status": "confirmed", "summary": "Conference", "transparency": "transparent",
		"start": map[string]any{"date": "2026-12-14"}, "end": map[string]any{"date": "2026-12-15"},
		"organizer": map[string]any{"email": "me@mail.example", "self": true},
	}
	ooo := map[string]any{
		"id": "ev4", "status": "confirmed", "eventType": "outOfOffice", "summary": "Away",
		"start": map[string]any{"dateTime": "2026-12-14T15:00:00+01:00"}, "end": map[string]any{"dateTime": "2026-12-14T18:00:00+01:00"},
		"organizer": map[string]any{"email": "me@mail.example", "self": true},
	}
	cancelled := map[string]any{"id": "ev5", "status": "cancelled", "start": map[string]any{"dateTime": "2026-12-14T12:00:00Z"}, "end": map[string]any{"dateTime": "2026-12-14T13:00:00Z"}}
	c, f := listClient(t, map[string]fakeCal{"primary": {role: "owner", zone: "Europe/Warsaw", pages: [][]map[string]any{{allDay, private, meeting}, {cancelled, ooo}}}})

	got, err := c.ListEvents(context.Background(), day(t, "Europe/Warsaw"))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 2 || !strings.Contains(f.calls[1], "pageToken=p1") {
		t.Errorf("calls %v", f.calls)
	}
	if len(got.Calendars) != 1 || got.Calendars[0] != "primary" || got.TimeZone != "Europe/Warsaw" || got.Truncated {
		t.Errorf("result %+v", got)
	}
	ids := []string{}
	for _, e := range got.Events {
		ids = append(ids, e.EventID)
	}
	if strings.Join(ids, ",") != "ev3,ev2,ev1,ev4" {
		t.Fatalf("events %v (cancelled left out, earliest first)", ids)
	}
	ad, pv, m, away := got.Events[0], got.Events[1], got.Events[2], got.Events[3]
	if !ad.AllDay || ad.StartDate != "2026-12-14" || ad.EndDate != "2026-12-15" || ad.Start != time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC) || ad.ShowAs != "free" || ad.MyResponse != "organizer" {
		t.Errorf("all day %+v", ad)
	}
	if !pv.Private || pv.Title != "" || pv.Location != "" || pv.Organizer != nil || pv.WebLink != "" || pv.ShowAs != "busy" {
		t.Errorf("private event shows more than times: %+v", pv)
	}
	if m.Title != "Plan Q1 with Ada" || m.Location != "Room 2" || m.MyResponse != "tentative" || m.ShowAs != "tentative" ||
		!m.OnlineMeeting || !m.Recurring || m.SeriesID != "series1" || m.Description != "" || m.Organizer.Address != "ada@mail.example" ||
		m.Start != time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC) {
		t.Errorf("meeting %+v", m)
	}
	if len(m.Attendees) != 2 || m.AttendeeCount != 2 || m.Attendees[0].Address != "ada@mail.example" || m.Attendees[1] != (packet.Attendee{Address: "bo@mail.example", Response: "none", Optional: true}) {
		t.Errorf("guests (no owner, no room) %+v", m.Attendees)
	}
	if away.ShowAs != "outOfOffice" {
		t.Errorf("out of office %+v", away)
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), "meet.google.com") {
		t.Error("the join link reached the packet")
	}
}

func TestListEventsDescriptionOnlyWhenAsked(t *testing.T) {
	c, _ := listClient(t, map[string]fakeCal{"primary": {role: "owner", pages: [][]map[string]any{{meeting}}}})
	o := day(t, "Europe/Warsaw")
	o.IncludeDescription, o.MaxDescription = true, 12
	got, err := c.ListEvents(context.Background(), o)
	if err != nil || got.Events[0].Description != "Agenda: budg" {
		t.Errorf("description %q, %v", got.Events[0].Description, err)
	}
}

func TestListEventsRefusesASharedCalendar(t *testing.T) {
	c, _ := listClient(t, map[string]fakeCal{
		"primary":              {role: "owner", pages: [][]map[string]any{{meeting}}},
		"team@group.example":   {role: "reader", pages: [][]map[string]any{{meeting}}},
		"family@group.example": {role: "writer", pages: [][]map[string]any{{meeting}}},
	})
	for _, id := range []string{"team@group.example", "family@group.example"} {
		o := day(t, "UTC")
		o.Calendars = []string{"primary", id}
		_, err := c.ListEvents(context.Background(), o)
		var no *calendar.NotOwnedError
		if !errors.As(err, &no) || no.CalendarID != id {
			t.Errorf("%s: %v", id, err)
		}
	}
}

func TestListEventsSeveralOwnedCalendarsMergeAndTruncate(t *testing.T) {
	work := map[string]any{
		"id": "w1", "status": "confirmed", "summary": "Standup",
		"start": map[string]any{"dateTime": "2026-12-14T08:30:00Z"}, "end": map[string]any{"dateTime": "2026-12-14T08:45:00Z"},
	}
	c, f := listClient(t, map[string]fakeCal{
		"primary":              {role: "owner", pages: [][]map[string]any{{meeting}}},
		"work#x@group.example": {role: "owner", pages: [][]map[string]any{{work}}},
	})
	o := day(t, "UTC")
	o.Calendars, o.MaxEvents = []string{"primary", "work#x@group.example"}, 1
	got, err := c.ListEvents(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Events) != 1 || got.Events[0].EventID != "w1" || got.Events[0].CalendarID != "work#x@group.example" || !got.Truncated || len(got.Calendars) != 2 {
		t.Errorf("merged %+v", got)
	}
	if !strings.Contains(f.calls[1], "/calendars/work#x@group.example/events") {
		t.Errorf("calendar id path %v", f.calls)
	}
}

func TestListEventsAllOwnedAndBadIDsNeverCallGoogle(t *testing.T) {
	c, f := listClient(t, nil)
	o := day(t, "UTC")
	o.AllOwned = true
	if _, err := c.ListEvents(context.Background(), o); !errors.Is(err, ErrNoCalendarList) {
		t.Errorf("all owned: %v", err)
	}
	o.AllOwned, o.Calendars = false, []string{"../users/me"}
	if _, err := c.ListEvents(context.Background(), o); !errors.As(err, new(*calendar.InvalidError)) {
		t.Errorf("bad id: %v", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("called Google: %v", f.calls)
	}
}

func TestListEventsRevokedTokenNeedsReconnect(t *testing.T) {
	c, _ := listClient(t, map[string]fakeCal{"primary": {status: http.StatusUnauthorized}})
	_, err := c.ListEvents(context.Background(), day(t, "UTC"))
	if !errors.Is(err, connect.ErrNeedsReconnect) || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("revoked: %v", err)
	}
}
