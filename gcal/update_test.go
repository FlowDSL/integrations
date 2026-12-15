package gcal

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/calendar"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

const (
	tripKey = "trp_0123456789abcdef01234567"
	legKey  = "trv_aaaaaaaaaaaaaaaaaaaaaaaa"
	stayKey = "trv_bbbbbbbbbbbbbbbbbbbbbbbb"
)

// fakeStamped adds events.list (with privateExtendedProperty and
// showDeleted, as Google filters) and events.patch to fakeCalendar.
type fakeStamped struct {
	*fakeCalendar
	lists   []string
	patches []map[string]any
	// rogue is returned by every list, whatever the filter: the client must
	// check the stamp itself.
	rogue map[string]any
}

func (f *fakeStamped) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/calendars/"), "/")
	switch {
	case r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "events":
		f.mu.Lock()
		defer f.mu.Unlock()
		f.lists = append(f.lists, r.URL.RawQuery)
		q := r.URL.Query()
		name, value, _ := strings.Cut(q.Get("privateExtendedProperty"), "=")
		items := []any{}
		for _, ev := range f.events {
			p, _ := ev["extendedProperties"].(map[string]any)["private"].(map[string]any)
			if p[name] != value || ev["status"] == "cancelled" && q.Get("showDeleted") != "true" {
				continue
			}
			items = append(items, ev)
		}
		if f.rogue != nil {
			items = append(items, f.rogue)
		}
		json.NewEncoder(w).Encode(map[string]any{"accessRole": "owner", "timeZone": "Europe/Lisbon", "items": items})
	case r.Method == http.MethodPatch && len(parts) == 3:
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.RawQuery != "sendUpdates=none" {
			f.t.Errorf("patch query %q", r.URL.RawQuery)
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			f.t.Fatal(err)
		}
		f.patches = append(f.patches, body)
		ev, has := f.events[parts[2]]
		if !has {
			f.t.Errorf("patch of an unknown event %s", parts[2])
			w.WriteHeader(http.StatusNotFound)
			return
		}
		for k, v := range body {
			if m, isMap := v.(map[string]any); isMap {
				old, _ := ev[k].(map[string]any)
				if old == nil {
					old = map[string]any{}
				}
				for kk, vv := range m {
					if vv == nil {
						delete(old, kk)
					} else {
						old[kk] = vv
					}
				}
				ev[k] = old
				continue
			}
			ev[k] = v
		}
		json.NewEncoder(w).Encode(ev)
	default:
		f.fakeCalendar.ServeHTTP(w, r)
	}
}

func eventsClient(t *testing.T) (*Client, *fakeStamped) {
	t.Helper()
	f := &fakeStamped{fakeCalendar: &fakeCalendar{t: t, events: map[string]map[string]any{}}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := New(connect.Account{Provider: connect.Google, Address: "me@example.com", AccessToken: "secret-token"}, WithBaseURL(srv.URL), WithRetry(0, time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return c, f
}

// trip adds a flight (timed, Warsaw) and a hotel stay (all-day, Lisbon) of
// one booking, and an event of another flow without a group key.
func trip(t *testing.T, c *Client) {
	t.Helper()
	waw, _ := time.LoadLocation("Europe/Warsaw")
	lis, _ := time.LoadLocation("Europe/Lisbon")
	dep := time.Date(2027, 1, 10, 7, 5, 0, 0, waw)
	for _, req := range []packet.EventApproved{
		{Title: "Hotel: Hotel Amber", Start: time.Date(2027, 1, 10, 0, 0, 0, 0, lis), End: time.Date(2027, 1, 14, 0, 0, 0, 0, lis), AllDay: true,
			TimeZone: "Europe/Lisbon", Location: "Rua X 1, Lisboa", GroupKey: tripKey, Approval: ok, IdempotencyKey: stayKey},
		{Title: "Flight LO 281 WAW → LHR", Start: dep, End: dep.Add(170 * time.Minute), TimeZone: "Europe/Warsaw",
			Location: "Warsaw Chopin (WAW)", GroupKey: tripKey, Approval: ok, IdempotencyKey: legKey},
		{Title: "Dentist", Start: dep, End: dep.Add(time.Hour), Approval: ok, IdempotencyKey: "deadline:m1:due"},
	} {
		if _, err := c.CreateEvent(bg, "", req); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCreateEventStampsTheGroupKey(t *testing.T) {
	c, f := eventsClient(t)
	trip(t, c)
	for key, group := range map[string]string{legKey: tripKey, "deadline:m1:due": ""} {
		p := f.events[EventID("primary", key)]["extendedProperties"].(map[string]any)["private"].(map[string]any)
		if p[IdempotencyProperty] != key {
			t.Errorf("%s: stamps %v", key, p)
		}
		if v, has := p[GroupProperty]; group == "" && has || group != "" && v != group {
			t.Errorf("%s: group stamp %v", key, p)
		}
	}
}

func TestFindEventsByGroupKey(t *testing.T) {
	c, f := eventsClient(t)
	trip(t, c)
	// The owner deleted a third event of the trip; Google keeps it.
	gone := EventID("primary", "trv_dddddddddddddddddddddddd")
	f.events[gone] = map[string]any{"id": gone, "status": "cancelled",
		"start":              map[string]any{"dateTime": "2027-01-13T18:00:00Z"},
		"end":                map[string]any{"dateTime": "2027-01-13T21:00:00Z"},
		"extendedProperties": map[string]any{"private": map[string]any{IdempotencyProperty: "trv_dddddddddddddddddddddddd", GroupProperty: tripKey}}}
	// Someone else's event, returned whatever the filter says.
	f.rogue = map[string]any{"id": "rogue1", "summary": "Not ours", "start": map[string]any{"dateTime": "2027-01-09T07:00:00Z"},
		"end": map[string]any{"dateTime": "2027-01-09T08:00:00Z"}, "description": "secret"}
	// A guest added by the owner in Google Calendar.
	fl := f.events[EventID("primary", legKey)]
	fl["attendees"] = []any{map[string]any{"email": "me@example.com", "self": true}, map[string]any{"email": "ada@mail.example"}}

	evs, err := c.FindEvents(bg, "", []string{tripKey})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.lists) != 1 {
		t.Fatalf("lists %v", f.lists)
	}
	for _, want := range []string{"privateExtendedProperty=" + GroupProperty + "%3D" + tripKey, "showDeleted=true", "singleEvents=false", "maxResults=50"} {
		if !strings.Contains(f.lists[0], want) {
			t.Errorf("query %q lacks %q", f.lists[0], want)
		}
	}
	if len(evs) != 3 {
		t.Fatalf("events %+v", evs)
	}
	lis, _ := time.LoadLocation("Europe/Lisbon")
	h, flight, removed := evs[0], evs[1], evs[2]
	if h.EventKey != stayKey || h.GroupKey != tripKey || !h.AllDay || h.TimeZone != "Europe/Lisbon" || h.HasGuests || h.Removed ||
		!h.Start.Equal(time.Date(2027, 1, 10, 0, 0, 0, 0, lis)) || !h.End.Equal(time.Date(2027, 1, 14, 0, 0, 0, 0, lis)) || h.Location != "Rua X 1, Lisboa" {
		t.Errorf("hotel %+v", h)
	}
	if flight.EventKey != legKey || flight.AllDay || flight.TimeZone != "Europe/Warsaw" || !flight.HasGuests || flight.ShowAs != "busy" ||
		!flight.Start.Equal(time.Date(2027, 1, 10, 6, 5, 0, 0, time.UTC)) || !strings.HasPrefix(flight.WebLink, "https://calendar.google.com/") {
		t.Errorf("flight %+v", flight)
	}
	if !removed.Removed || removed.EventID != gone {
		t.Errorf("removed %+v", removed)
	}
	if _, err := c.FindEvents(bg, "", nil); !errors.As(err, new(*calendar.InvalidError)) {
		t.Errorf("no keys: %v", err)
	}
}

func change(start, end time.Time) packet.EventUpdateApproved {
	return packet.EventUpdateApproved{EventKey: legKey, Title: "Flight LO 283 WAW → LHR", Start: start, End: end, TimeZone: "Europe/Warsaw",
		Location: "Warsaw Chopin (WAW)", Approval: ok, IdempotencyKey: legKey + ":update:0123456789ab"}
}

func TestUpdateEventChangesTheStampedEvent(t *testing.T) {
	c, f := eventsClient(t)
	trip(t, c)
	start := time.Date(2027, 1, 10, 9, 5, 0, 0, time.UTC)
	if _, err := c.UpdateEvent(bg, "", packet.EventUpdateApproved{EventKey: legKey, Title: "x", Start: start, End: start.Add(time.Hour), IdempotencyKey: legKey}); !errors.Is(err, connect.ErrNotApproved) {
		t.Fatalf("no approval: %v", err)
	}
	if len(f.patches) != 0 {
		t.Fatal("an unapproved change reached Google")
	}
	for i := 0; i < 2; i++ { // the same change twice leaves the same event
		res, err := c.UpdateEvent(bg, "", change(start, start.Add(170*time.Minute)))
		if err != nil || !res.Updated || res.EventID != EventID("primary", legKey) || !res.Start.Equal(start) || res.AllDay {
			t.Fatalf("update %d: %+v %v", i, res, err)
		}
	}
	b := f.patches[0]
	st := b["start"].(map[string]any)
	if st["dateTime"] != "2027-01-10T10:05:00+01:00" || st["timeZone"] != "Europe/Warsaw" || st["date"] != nil {
		t.Errorf("start %v", st)
	}
	if _, has := st["date"]; !has {
		t.Error("date not cleared with null")
	}
	if b["summary"] != "Flight LO 283 WAW → LHR" || b["transparency"] != "opaque" || b["description"] != "" || b["location"] != "Warsaw Chopin (WAW)" {
		t.Errorf("patch %v", b)
	}
	if _, has := b["attendees"]; has {
		t.Error("attendees sent")
	}
	ev := f.events[EventID("primary", legKey)]
	if ev["extendedProperties"].(map[string]any)["private"].(map[string]any)[GroupProperty] != tripKey {
		t.Error("the stamps were lost")
	}
}

func TestUpdateEventToAllDayFree(t *testing.T) {
	c, f := eventsClient(t)
	trip(t, c)
	lis, _ := time.LoadLocation("Europe/Lisbon")
	start, end := time.Date(2027, 1, 10, 0, 0, 0, 0, lis), time.Date(2027, 1, 14, 0, 0, 0, 0, lis)
	req := packet.EventUpdateApproved{EventKey: legKey, Title: "Cancelled: Flight", Start: start, End: end, AllDay: true, TimeZone: "Europe/Lisbon",
		ShowAs: "free", Approval: ok, IdempotencyKey: legKey + ":cancel:x"}
	res, err := c.UpdateEvent(bg, "", req)
	if err != nil || !res.Updated || !res.AllDay || !res.Start.Equal(start) || !res.End.Equal(end) {
		t.Fatalf("%+v %v", res, err)
	}
	b := f.patches[0]
	if st := b["start"].(map[string]any); st["date"] != "2027-01-10" || st["dateTime"] != nil || b["transparency"] != "transparent" {
		t.Errorf("patch %v", b)
	}
	if st := f.events[EventID("primary", legKey)]["start"].(map[string]any); st["dateTime"] != nil {
		t.Errorf("stored start %v: still timed", st)
	}
}

func TestUpdateEventNotFoundRemovedOrWithGuestsWritesNothing(t *testing.T) {
	start := time.Date(2027, 1, 10, 9, 5, 0, 0, time.UTC)
	cases := []struct {
		name  string
		setup func(f *fakeStamped)
		guest bool
	}{
		{"not found", func(f *fakeStamped) { delete(f.events, EventID("primary", legKey)) }, false},
		{"removed", func(f *fakeStamped) { f.events[EventID("primary", legKey)]["status"] = "cancelled" }, false},
		{"another key's event", func(f *fakeStamped) {
			f.events[EventID("primary", legKey)]["extendedProperties"] = map[string]any{"private": map[string]any{IdempotencyProperty: "other-key-123"}}
		}, false},
		{"guests", func(f *fakeStamped) {
			f.events[EventID("primary", legKey)]["attendees"] = []any{map[string]any{"email": "ada@mail.example"}}
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, f := eventsClient(t)
			trip(t, c)
			tc.setup(f)
			res, err := c.UpdateEvent(bg, "", change(start, start.Add(time.Hour)))
			if tc.guest {
				if !errors.Is(err, calendar.ErrHasGuests) {
					t.Fatalf("%+v %v", res, err)
				}
			} else if err != nil || res.Updated || res.Start != nil {
				t.Fatalf("%+v %v", res, err)
			}
			if len(f.patches) != 0 {
				t.Errorf("written: %v", f.patches)
			}
		})
	}
}
