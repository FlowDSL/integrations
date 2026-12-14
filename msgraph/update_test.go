package msgraph

import (
	"errors"
	"net/http"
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
)

func props(key, group string) []map[string]any {
	var out []map[string]any
	if key != "" {
		out = append(out, map[string]any{"id": IdempotencyProperty, "value": key})
	}
	if group != "" {
		out = append(out, map[string]any{"id": GroupProperty, "value": group})
	}
	return out
}

func TestCreateEventStampsTheGroupKey(t *testing.T) {
	for _, group := range []string{tripKey, ""} {
		f := newFake(t)
		f.on("GET", "/me/events", ok(map[string]any{"value": []any{}}))
		f.on("POST", "/me/events", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
			sv, _ := body["singleValueExtendedProperties"].([]any)
			got := map[string]any{}
			for _, p := range sv {
				m := p.(map[string]any)
				got[m["id"].(string)] = m["value"]
			}
			if got[IdempotencyProperty] != legKey {
				t.Errorf("idempotency stamp %v", got)
			}
			if v, has := got[GroupProperty]; group == "" && has || group != "" && v != group {
				t.Errorf("group %q: stamps %v", group, got)
			}
			if len(got) != len(sv) {
				t.Errorf("duplicate stamps %v", sv)
			}
			reply(w, 201, map[string]any{"id": "e1",
				"start": map[string]any{"dateTime": "2027-01-10T06:05:00.0000000", "timeZone": "UTC"},
				"end":   map[string]any{"dateTime": "2027-01-10T08:55:00.0000000", "timeZone": "UTC"}})
		})
		start := time.Date(2027, 1, 10, 6, 5, 0, 0, time.UTC)
		_, err := client(t, f).CreateEvent(ctx, "", packet.EventApproved{Title: "Flight LO 281 WAW → LHR", Start: start, End: start.Add(170 * time.Minute),
			TimeZone: "Europe/Warsaw", GroupKey: group, Approval: approval(), IdempotencyKey: legKey})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestFindEventsByGroupKey(t *testing.T) {
	f := newFake(t)
	f.on("GET", "/me/calendars/cal-1/events", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		q := r.URL.Query()
		if !strings.Contains(q.Get("$filter"), "'"+GroupProperty+"'") || !strings.Contains(q.Get("$filter"), "'"+tripKey+"'") {
			t.Errorf("$filter %q", q.Get("$filter"))
		}
		if x := q.Get("$expand"); !strings.Contains(x, IdempotencyProperty) || !strings.Contains(x, GroupProperty) {
			t.Errorf("$expand %q", x)
		}
		if sel := q.Get("$select"); strings.Contains(sel, "body") || !strings.Contains(sel, "originalStartTimeZone") {
			t.Errorf("$select %q", sel)
		}
		if q.Get("$top") != "50" || !strings.Contains(r.Header.Get("Prefer"), `outlook.timezone="UTC"`) {
			t.Errorf("$top %q, Prefer %q", q.Get("$top"), r.Header.Get("Prefer"))
		}
		hotel := graphEvent("h1", "Hotel: Hotel Amber", "2027-01-10T00:00:00.0000000", "2027-01-14T00:00:00.0000000", map[string]any{
			"isAllDay": true, "showAs": "free", "originalStartTimeZone": "Europe/Lisbon",
			"location":                      map[string]any{"displayName": "Rua X 1, Lisboa"},
			"singleValueExtendedProperties": props("trv_bbbbbbbbbbbbbbbbbbbbbbbb", tripKey),
		})
		flight := graphEvent("f1", "Flight LO 281 WAW → LHR", "2027-01-10T06:05:00.0000000", "2027-01-10T08:55:00.0000000", map[string]any{
			"originalStartTimeZone":         "Europe/Warsaw",
			"singleValueExtendedProperties": props(legKey, tripKey),
			"attendees": []map[string]any{
				{"type": "required", "emailAddress": map[string]any{"address": "me@example.com"}},
				{"type": "required", "emailAddress": map[string]any{"address": "ada@mail.example"}},
			},
		})
		// Not ours: another group's stamp (a filter Graph got wrong), and one
		// without an idempotency stamp.
		other := graphEvent("x1", "Someone else's", "2027-01-09T06:00:00.0000000", "2027-01-09T07:00:00.0000000", map[string]any{
			"singleValueExtendedProperties": props("trv_cccccccccccccccccccccccc", "trp_other000000000000000000"),
		})
		bare := graphEvent("x2", "No key", "2027-01-09T06:00:00.0000000", "2027-01-09T07:00:00.0000000", map[string]any{
			"originalStartTimeZone":         "W. Europe Standard Time",
			"singleValueExtendedProperties": props("", tripKey),
		})
		reply(w, 200, map[string]any{"value": []any{hotel, other, flight, bare}})
	})
	evs, err := client(t, f).FindEvents(ctx, "cal-1", []string{tripKey, tripKey})
	if err != nil {
		t.Fatal(err)
	}
	// Earliest first: the stay starts at midnight in Lisbon (00:00Z), the
	// flight at 06:05Z.
	if len(evs) != 2 || evs[0].EventID != "h1" || evs[1].EventID != "f1" {
		t.Fatalf("events %+v", evs)
	}
	if f.count("GET /me/calendars/cal-1/events") != 1 {
		t.Errorf("a duplicate key was asked twice")
	}
	h, fl := evs[0], evs[1]
	if fl.EventKey != legKey || fl.GroupKey != tripKey || !fl.HasGuests || fl.AllDay || fl.TimeZone != "Europe/Warsaw" ||
		!fl.Start.Equal(time.Date(2027, 1, 10, 6, 5, 0, 0, time.UTC)) || fl.ShowAs != "busy" || fl.Removed {
		t.Errorf("flight %+v", fl)
	}
	lis, _ := time.LoadLocation("Europe/Lisbon")
	if h.EventKey != "trv_bbbbbbbbbbbbbbbbbbbbbbbb" || !h.AllDay || h.HasGuests || h.ShowAs != "free" || h.TimeZone != "Europe/Lisbon" ||
		!h.Start.Equal(time.Date(2027, 1, 10, 0, 0, 0, 0, lis)) || !h.End.Equal(time.Date(2027, 1, 14, 0, 0, 0, 0, lis)) || h.Location != "Rua X 1, Lisboa" {
		t.Errorf("hotel %+v", h)
	}
	if _, err := client(t, f).FindEvents(ctx, "", []string{"short"}); !errors.As(err, new(*calendar.InvalidError)) {
		t.Errorf("short key: %v", err)
	}
}

func updateReq(start, end time.Time) packet.EventUpdateApproved {
	return packet.EventUpdateApproved{EventKey: legKey, Title: "Flight LO 283 WAW → LHR", Start: start, End: end, TimeZone: "Europe/Warsaw",
		Location: "Warsaw Chopin (WAW)", Notes: "Confirmation code ABC123 (LOT).", Approval: approval(), IdempotencyKey: legKey + ":update:0123456789ab"}
}

func TestUpdateEventChangesTheStampedEvent(t *testing.T) {
	f := newFake(t)
	f.on("GET", "/me/events", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if fl := r.URL.Query().Get("$filter"); !strings.Contains(fl, "'"+IdempotencyProperty+"'") || !strings.Contains(fl, "'"+legKey+"'") {
			t.Errorf("$filter %q", fl)
		}
		reply(w, 200, map[string]any{"value": []any{map[string]any{"id": "f1", "attendees": []any{
			map[string]any{"emailAddress": map[string]any{"address": "ME@example.com"}}}}}})
	})
	var patches []map[string]any
	f.on("PATCH", "/me/events/f1", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		patches = append(patches, body)
		reply(w, 200, map[string]any{"id": "f1", "webLink": "https://outlook.office.com/f1",
			"start": map[string]any{"dateTime": "2027-01-10T09:05:00.0000000", "timeZone": "UTC"},
			"end":   map[string]any{"dateTime": "2027-01-10T11:55:00.0000000", "timeZone": "UTC"}})
	})
	c := client(t, f)
	start := time.Date(2027, 1, 10, 9, 5, 0, 0, time.UTC)
	req := updateReq(start, start.Add(170*time.Minute))
	if _, err := c.UpdateEvent(ctx, "", packet.EventUpdateApproved{EventKey: legKey, Title: "x", Start: start, End: start.Add(time.Hour), IdempotencyKey: legKey}); !errors.Is(err, connect.ErrNotApproved) {
		t.Fatalf("no approval: %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("an unapproved change reached Graph: %v", f.calls)
	}
	for i := 0; i < 2; i++ { // the same change twice leaves the same event
		res, err := c.UpdateEvent(ctx, "", req)
		if err != nil || !res.Updated || res.EventID != "f1" || !res.Start.Equal(start) || res.AllDay || res.WebLink == "" {
			t.Fatalf("update %d: %+v %v", i, res, err)
		}
	}
	if len(patches) != 2 {
		t.Fatalf("patches %d", len(patches))
	}
	b := patches[0]
	// 09:05Z is 10:05 in Warsaw (CET): sent as Warsaw wall clock.
	if st := b["start"].(map[string]any); st["dateTime"] != "2027-01-10T10:05:00" || st["timeZone"] != "Europe/Warsaw" {
		t.Errorf("start %v", st)
	}
	if b["subject"] != req.Title || b["showAs"] != "busy" || b["isAllDay"] != false ||
		b["location"].(map[string]any)["displayName"] != req.Location || b["body"].(map[string]any)["content"] != req.Notes {
		t.Errorf("patch %v", b)
	}
	if _, has := b["attendees"]; has {
		t.Error("attendees sent")
	}
}

func TestUpdateEventAllDayFreeOnAnotherCalendar(t *testing.T) {
	f := newFake(t)
	base := "/me/calendars/cal-1/events"
	f.on("GET", base, ok(map[string]any{"value": []any{map[string]any{"id": "h1"}}}))
	f.on("PATCH", base+"/h1", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		st, en := body["start"].(map[string]any), body["end"].(map[string]any)
		if body["isAllDay"] != true || st["dateTime"] != "2027-01-10T00:00:00" || en["dateTime"] != "2027-01-14T00:00:00" || st["timeZone"] != "Europe/Lisbon" {
			t.Errorf("days %v .. %v (all day %v)", st, en, body["isAllDay"])
		}
		if body["showAs"] != "free" || !strings.HasPrefix(body["subject"].(string), "Cancelled: ") {
			t.Errorf("patch %v", body)
		}
		reply(w, 200, map[string]any{"id": "h1", "isAllDay": true,
			"start": map[string]any{"dateTime": "2027-01-10T00:00:00.0000000", "timeZone": "UTC"},
			"end":   map[string]any{"dateTime": "2027-01-14T00:00:00.0000000", "timeZone": "UTC"}})
	})
	lis, _ := time.LoadLocation("Europe/Lisbon")
	start, end := time.Date(2027, 1, 10, 0, 0, 0, 0, lis), time.Date(2027, 1, 14, 0, 0, 0, 0, lis)
	res, err := client(t, f).UpdateEvent(ctx, "cal-1", packet.EventUpdateApproved{EventKey: legKey, Title: "Cancelled: Hotel: Hotel Amber",
		Start: start, End: end, AllDay: true, TimeZone: "Europe/Lisbon", ShowAs: "free", Approval: approval(), IdempotencyKey: legKey + ":cancel"})
	if err != nil || !res.Updated || !res.AllDay || !res.Start.Equal(start) || !res.End.Equal(end) {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestUpdateEventNotFoundOrWithGuestsWritesNothing(t *testing.T) {
	start := time.Date(2027, 1, 10, 9, 5, 0, 0, time.UTC)
	cases := map[string]struct {
		found []any
		err   bool
	}{
		"not found": {found: []any{}},
		"cancelled": {found: []any{map[string]any{"id": "f1", "isCancelled": true}}},
		"guests": {found: []any{map[string]any{"id": "f1", "attendees": []any{
			map[string]any{"emailAddress": map[string]any{"address": "ada@mail.example"}}}}}, err: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFake(t) // no PATCH route: a write fails the test
			f.on("GET", "/me/events", ok(map[string]any{"value": c.found}))
			res, err := client(t, f).UpdateEvent(ctx, "", updateReq(start, start.Add(time.Hour)))
			if c.err {
				if !errors.Is(err, calendar.ErrHasGuests) {
					t.Fatalf("guests: %+v %v", res, err)
				}
				return
			}
			if err != nil || res.Updated || res.Start != nil || res.EventID != "" {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
}

func TestUpdateEventRefusesBadTimesBeforeCallingGraph(t *testing.T) {
	f := newFake(t)
	start := time.Date(2027, 1, 10, 9, 5, 0, 0, time.UTC)
	for _, req := range []packet.EventUpdateApproved{
		updateReq(start, start),
		func() packet.EventUpdateApproved {
			r := updateReq(start, start.Add(24*time.Hour))
			r.AllDay = true
			return r
		}(),
		func() packet.EventUpdateApproved {
			r := updateReq(start, start.Add(time.Hour))
			r.TimeZone = "Mars/Olympus"
			return r
		}(),
		func() packet.EventUpdateApproved {
			r := updateReq(start, start.Add(time.Hour))
			r.ShowAs = "tentative"
			return r
		}(),
	} {
		if _, err := client(t, f).UpdateEvent(ctx, "", req); !errors.As(err, new(*calendar.InvalidError)) {
			t.Errorf("%+v: %v", req, err)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("Graph called: %v", f.calls)
	}
}
