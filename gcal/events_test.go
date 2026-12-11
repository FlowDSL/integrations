package gcal

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flowdsl/integrations/calendar"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// fakeCalendar is the part of the Calendar API events.insert and events.get
// touch: it keeps inserted events by id and answers 409 for an id it has,
// as Google does (also for an event deleted since, which keeps its id).
type fakeCalendar struct {
	t       *testing.T
	mu      sync.Mutex
	events  map[string]map[string]any
	inserts int // successful inserts
	posts   int // every POST
	queries []string
	// loseFirstAnswer makes the first successful insert answer 503, as if
	// the answer was lost after Google stored the event.
	loseFirstAnswer bool
}

var googleID = regexp.MustCompile(`^[a-v0-9]{5,}$`)

func (f *fakeCalendar) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer secret-token" {
		f.t.Errorf("auth header %q", r.Header.Get("Authorization"))
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/calendars/"), "/")
	switch {
	case r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "events":
		f.posts++
		f.queries = append(f.queries, r.URL.RawQuery)
		raw, _ := io.ReadAll(r.Body)
		var ev map[string]any
		if err := json.Unmarshal(raw, &ev); err != nil {
			f.t.Fatalf("body: %v", err)
		}
		id, _ := ev["id"].(string)
		if !googleID.MatchString(id) {
			f.t.Errorf("event id %q is not a Google event id", id)
		}
		if _, has := f.events[id]; has {
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`{"error":{"code":409,"message":"The requested identifier already exists.","errors":[{"reason":"duplicate"}]}}`))
			return
		}
		ev["htmlLink"] = "https://calendar.google.com/event?eid=" + id
		ev["status"] = "confirmed"
		if att, ok := ev["attendees"].([]any); ok {
			for _, a := range att {
				a.(map[string]any)["responseStatus"] = "needsAction"
			}
		}
		f.events[id] = ev
		f.inserts++
		if f.loseFirstAnswer {
			f.loseFirstAnswer = false
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"error":{"code":503,"message":"backend","errors":[{"reason":"backendError"}]}}`))
			return
		}
		json.NewEncoder(w).Encode(ev)
	case r.Method == http.MethodGet && len(parts) == 3 && parts[1] == "events":
		ev, ok := f.events[parts[2]]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":{"code":404,"errors":[{"reason":"notFound"}]}}`))
			return
		}
		json.NewEncoder(w).Encode(ev)
	default:
		f.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func fakeClient(t *testing.T, f *fakeCalendar, retries int) *Client {
	t.Helper()
	f.t, f.events = t, map[string]map[string]any{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := New(connect.Account{Provider: connect.Google, Address: "me@example.com", AccessToken: "secret-token"}, WithBaseURL(srv.URL), WithRetry(retries, time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var ok = packet.Approval{By: "owner", At: time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC), Ref: "apr_1"}

func TestCreateEventInvitesTheAttendeesOnce(t *testing.T) {
	f := &fakeCalendar{}
	c := fakeClient(t, f, 0)
	start := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	req := packet.EventApproved{Title: " Call with Anna ", Start: start, End: start.Add(time.Hour), TimeZone: "Europe/Warsaw",
		Location: "Teams", Notes: "About the offer",
		Attendees: []packet.Address{{Name: "Anna", Address: "anna@example.com"}, {Address: "Anna@Example.com"}, {Address: "ME@example.com"}},
		Approval:  ok, IdempotencyKey: "inst_1:msg_1:event"}
	ev, err := c.CreateEvent(bg, "", req)
	if err != nil {
		t.Fatal(err)
	}
	if f.queries[0] != "sendUpdates=all" {
		t.Errorf("query = %q, want sendUpdates=all", f.queries[0])
	}
	stored := f.events[ev.EventID]
	if stored == nil || ev.EventID != EventID("primary", req.IdempotencyKey) {
		t.Fatalf("event %q not stored under its key's id", ev.EventID)
	}
	if stored["summary"] != "Call with Anna" || stored["location"] != "Teams" || stored["description"] != "About the offer" {
		t.Errorf("stored = %v", stored)
	}
	st := stored["start"].(map[string]any)
	if st["dateTime"] != "2026-12-08T15:00:00+01:00" || st["timeZone"] != "Europe/Warsaw" {
		t.Errorf("start = %v, want Warsaw wall clock with its offset", st)
	}
	if p := stored["extendedProperties"].(map[string]any)["private"].(map[string]any); p[IdempotencyProperty] != req.IdempotencyKey {
		t.Errorf("extended property = %v", p)
	}
	att := stored["attendees"].([]any)
	if len(att) != 1 || att[0].(map[string]any)["email"] != "anna@example.com" || att[0].(map[string]any)["displayName"] != "Anna" {
		t.Errorf("attendees = %v (duplicate and owner must be dropped)", att)
	}
	if !ev.Start.Equal(start) || !ev.End.Equal(start.Add(time.Hour)) || ev.AllDay || len(ev.Invited) != 1 || !strings.HasPrefix(ev.WebLink, "https://calendar.google.com/") {
		t.Errorf("created = %+v", ev)
	}

	again, err := c.CreateEvent(bg, "", req)
	if err != nil || again.EventID != ev.EventID || !again.Start.Equal(ev.Start) {
		t.Fatalf("retry: %+v %v", again, err)
	}
	if f.inserts != 1 {
		t.Errorf("%d events stored, want 1", f.inserts)
	}
}

func TestCreateEventSurvivesALostAnswer(t *testing.T) {
	f := &fakeCalendar{loseFirstAnswer: true}
	c := fakeClient(t, f, 2) // the client retries the 503 itself
	start := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	ev, err := c.CreateEvent(bg, "work@group.calendar.google.com", packet.EventApproved{Title: "Call", Start: start, End: start.Add(30 * time.Minute),
		Attendees: []packet.Address{{Address: "anna@example.com"}}, Approval: ok, IdempotencyKey: "inst_1:msg_2:event"})
	if err != nil || ev.EventID != EventID("work@group.calendar.google.com", "inst_1:msg_2:event") {
		t.Fatalf("%+v %v", ev, err)
	}
	if f.inserts != 1 || f.posts != 2 {
		t.Errorf("inserts %d posts %d: want the retry to find the stored event", f.inserts, f.posts)
	}
}

func TestCreateEventWithoutAttendeesTellsNobody(t *testing.T) {
	f := &fakeCalendar{}
	c := fakeClient(t, f, 0)
	start := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	ev, err := c.CreateEvent(bg, "", packet.EventApproved{Title: "Focus", Start: start, End: start.Add(time.Hour), Approval: ok, IdempotencyKey: "inst_1:msg_3:event"})
	if err != nil || ev.Invited != nil {
		t.Fatalf("%+v %v", ev, err)
	}
	if f.queries[0] != "sendUpdates=none" {
		t.Errorf("query = %q", f.queries[0])
	}
	st := f.events[ev.EventID]["start"].(map[string]any)
	if st["dateTime"] != "2026-12-08T14:00:00Z" || st["timeZone"] != nil {
		t.Errorf("start = %v: no zone given, so UTC and Google's calendar zone", st)
	}
}

func TestCreateAllDayEventsAcrossDaylightSaving(t *testing.T) {
	cases := []struct {
		zone               string
		y                  int
		m                  time.Month
		d, days            int
		startDate, endDate string
	}{
		{"Europe/Warsaw", 2027, time.March, 28, 1, "2027-03-28", "2027-03-29"},       // 23-hour day
		{"Europe/Warsaw", 2026, time.October, 25, 1, "2026-10-25", "2026-10-26"},     // 25-hour day
		{"America/New_York", 2027, time.March, 13, 3, "2027-03-13", "2027-03-16"},    // spans the change
		{"Australia/Sydney", 2026, time.December, 31, 1, "2026-12-31", "2027-01-01"}, // ahead of UTC
	}
	for _, tc := range cases {
		f := &fakeCalendar{}
		c := fakeClient(t, f, 0)
		loc, _ := time.LoadLocation(tc.zone)
		start := time.Date(tc.y, tc.m, tc.d, 0, 0, 0, 0, loc)
		end := time.Date(tc.y, tc.m, tc.d+tc.days, 0, 0, 0, 0, loc)
		ev, err := c.CreateEvent(bg, "", packet.EventApproved{Title: "Invoice due", Start: start, End: end, AllDay: true, TimeZone: tc.zone, Approval: ok, IdempotencyKey: "inst_1:" + tc.startDate})
		if err != nil {
			t.Fatalf("%s %s: %v", tc.zone, tc.startDate, err)
		}
		stored := f.events[ev.EventID]
		st, en := stored["start"].(map[string]any), stored["end"].(map[string]any)
		if st["date"] != tc.startDate || en["date"] != tc.endDate || st["dateTime"] != nil {
			t.Errorf("%s: sent %v .. %v, want %s .. %s", tc.zone, st, en, tc.startDate, tc.endDate)
		}
		if !ev.AllDay || !ev.Start.Equal(start) || !ev.End.Equal(end) {
			t.Errorf("%s: created %v .. %v, want %v .. %v", tc.zone, ev.Start, ev.End, start, end)
		}
	}
}

func TestCreateEventChecksTheIDIsOurs(t *testing.T) {
	f := &fakeCalendar{}
	c := fakeClient(t, f, 0)
	start := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	id := EventID("primary", "inst_1:msg_4:event")
	f.events[id] = map[string]any{"id": id, "start": map[string]any{"dateTime": "2026-12-08T14:00:00Z"}, "end": map[string]any{"dateTime": "2026-12-08T15:00:00Z"}}
	_, err := c.CreateEvent(bg, "", packet.EventApproved{Title: "Call", Start: start, End: start.Add(time.Hour), Approval: ok, IdempotencyKey: "inst_1:msg_4:event"})
	if err == nil || !strings.Contains(err.Error(), "taken") {
		t.Fatalf("err = %v", err)
	}
}

func TestCreateEventRefusesBeforeCallingGoogle(t *testing.T) {
	f := &fakeCalendar{}
	c := fakeClient(t, f, 0)
	start := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	var inv *calendar.InvalidError
	bad := []packet.EventApproved{
		{Title: "Call", Start: start, End: start.Add(time.Hour), IdempotencyKey: "k1234567"}, // no approval
		{Title: "Call", Start: start, End: start, Approval: ok, IdempotencyKey: "k1234567"},
		{Title: "Call", Start: start, End: start.Add(time.Hour), TimeZone: "Europe/Nowhere", Approval: ok, IdempotencyKey: "k1234567"},
		{Title: "Due", Start: start, End: start.Add(24 * time.Hour), AllDay: true, TimeZone: "Europe/Warsaw", Approval: ok, IdempotencyKey: "k1234567"}, // UTC midnight is 01:00 in Warsaw
	}
	many := make([]packet.Address, calendar.MaxGuests+1)
	for i := range many {
		many[i] = packet.Address{Address: "guest" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + "@example.com"}
	}
	bad = append(bad, packet.EventApproved{Title: "Party", Start: start, End: start.Add(time.Hour), Attendees: many, Approval: ok, IdempotencyKey: "k1234567"})
	for i, req := range bad {
		_, err := c.CreateEvent(bg, "", req)
		if i == 0 {
			if !errors.Is(err, connect.ErrNotApproved) {
				t.Errorf("no approval: %v", err)
			}
			continue
		}
		if !errors.As(err, &inv) {
			t.Errorf("case %d: %v, want an InvalidError", i, err)
		}
	}
	if f.posts != 0 {
		t.Fatalf("%d requests reached Google", f.posts)
	}
}

func TestCreateEventWithoutTheScopeMeansReconnect(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"error":{"code":403,"message":"Request had insufficient authentication scopes.","errors":[{"reason":"insufficientPermissions"}],"status":"PERMISSION_DENIED"}}`))
	})
	start := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	_, err := c.CreateEvent(bg, "", packet.EventApproved{Title: "Call", Start: start, End: start.Add(time.Hour), Approval: ok, IdempotencyKey: "k1234567"})
	if !errors.Is(err, connect.ErrNeedsReconnect) || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("err = %v", err)
	}
}

func TestEventIDIsStableAndGoogleShaped(t *testing.T) {
	a, b := EventID("primary", "k1"), EventID("primary", "k1")
	if a != b || !googleID.MatchString(a) || EventID("primary", "k2") == a || EventID("other", "k1") == a {
		t.Fatalf("ids %q %q", a, b)
	}
}
