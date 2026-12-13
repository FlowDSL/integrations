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

func listDay(t *testing.T, zone string) calendar.ListOptions {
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

func graphTimes(start, end string) (map[string]string, map[string]string) {
	return map[string]string{"dateTime": start, "timeZone": "UTC"}, map[string]string{"dateTime": end, "timeZone": "UTC"}
}

func graphEvent(id, subject, start, end string, extra map[string]any) map[string]any {
	s, e := graphTimes(start, end)
	ev := map[string]any{
		"id": id, "subject": subject, "start": s, "end": e, "sensitivity": "normal", "showAs": "busy",
		"isOrganizer": true, "responseStatus": map[string]any{"response": "organizer"}, "type": "singleInstance",
		"webLink":   "https://outlook.office365.com/owa/?itemid=" + id,
		"organizer": map[string]any{"emailAddress": map[string]any{"name": "Me", "address": "me@example.com"}},
	}
	for k, v := range extra {
		ev[k] = v
	}
	return ev
}

func checkView(t *testing.T, r *http.Request, wantBody bool) {
	t.Helper()
	q := r.URL.Query()
	if q.Get("startDateTime") != "2026-12-13T23:00:00Z" || q.Get("endDateTime") != "2026-12-14T23:00:00Z" {
		t.Errorf("range %s – %s", q.Get("startDateTime"), q.Get("endDateTime"))
	}
	sel := q.Get("$select")
	if strings.Contains(sel, "onlineMeeting,") || strings.HasSuffix(sel, "onlineMeeting") || strings.Contains(sel, "body") != wantBody {
		t.Errorf("$select %q (body wanted: %v; the join link never)", sel, wantBody)
	}
	p := r.Header.Get("Prefer")
	if !strings.Contains(p, `outlook.timezone="UTC"`) || strings.Contains(p, "body-content-type") != wantBody {
		t.Errorf("Prefer %q", p)
	}
}

func TestListEventsReadsTheDefaultCalendar(t *testing.T) {
	f := newFake(t)
	meeting := graphEvent("m1", "Plan Q1 with Ada", "2026-12-14T09:00:00.0000000", "2026-12-14T10:00:00.0000000", map[string]any{
		"isOrganizer": false, "responseStatus": map[string]any{"response": "tentativelyAccepted"}, "showAs": "tentative",
		"organizer":       map[string]any{"emailAddress": map[string]any{"name": "Ada", "address": "ada@mail.example"}},
		"location":        map[string]any{"displayName": "Room 2"},
		"isOnlineMeeting": true, "type": "occurrence", "seriesMasterId": "s1",
		"attendees": []map[string]any{
			{"type": "required", "status": map[string]any{"response": "organizer"}, "emailAddress": map[string]any{"name": "Ada", "address": "ada@mail.example"}},
			{"type": "required", "status": map[string]any{"response": "tentativelyAccepted"}, "emailAddress": map[string]any{"address": "me@example.com"}},
			{"type": "optional", "status": map[string]any{"response": "notResponded"}, "emailAddress": map[string]any{"address": "bo@mail.example"}},
			{"type": "resource", "status": map[string]any{"response": "accepted"}, "emailAddress": map[string]any{"address": "room2@mail.example"}},
		},
	})
	private := graphEvent("p1", "Doctor", "2026-12-14T07:00:00.0000000", "2026-12-14T08:00:00.0000000", map[string]any{"sensitivity": "private", "location": map[string]any{"displayName": "Clinic"}})
	// An all-day event on 2026-12-14 in Warsaw, sent shifted into UTC.
	allDay := graphEvent("a1", "Conference", "2026-12-13T23:00:00.0000000", "2026-12-14T23:00:00.0000000", map[string]any{"isAllDay": true, "showAs": "free"})
	ooo := graphEvent("o1", "Away", "2026-12-14T14:00:00.0000000", "2026-12-14T17:00:00.0000000", map[string]any{"showAs": "oof"})
	cancelled := graphEvent("c1", "Gone", "2026-12-14T12:00:00.0000000", "2026-12-14T13:00:00.0000000", map[string]any{"isCancelled": true})
	pages := 0
	f.on("GET", "/me/calendar/calendarView", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		pages++
		if pages == 1 {
			checkView(t, r, false)
			reply(w, 200, map[string]any{"value": []any{allDay, private, meeting}, "@odata.nextLink": f.srv.URL + "/v1.0/me/calendar/calendarView?$skip=3"})
			return
		}
		if r.URL.Query().Get("$skip") != "3" {
			t.Errorf("next page %s", r.URL.RawQuery)
		}
		reply(w, 200, map[string]any{"value": []any{cancelled, ooo}})
	})
	got, err := client(t, f).ListEvents(ctx, listDay(t, "Europe/Warsaw"))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range got.Events {
		ids = append(ids, e.EventID)
	}
	if strings.Join(ids, ",") != "a1,p1,m1,o1" || got.Calendars[0] != calendar.Primary {
		t.Fatalf("events %v calendars %v", ids, got.Calendars)
	}
	ad, pv, m, away := got.Events[0], got.Events[1], got.Events[2], got.Events[3]
	if !ad.AllDay || ad.StartDate != "2026-12-14" || ad.EndDate != "2026-12-15" || ad.ShowAs != "free" || ad.MyResponse != "organizer" {
		t.Errorf("all day %+v", ad)
	}
	if !pv.Private || pv.Title != "" || pv.Location != "" || pv.Organizer != nil || pv.WebLink != "" {
		t.Errorf("private event shows more than times: %+v", pv)
	}
	if m.Title != "Plan Q1 with Ada" || m.Location != "Room 2" || m.MyResponse != "tentative" || m.ShowAs != "tentative" || !m.OnlineMeeting ||
		!m.Recurring || m.SeriesID != "s1" || m.Organizer.Address != "ada@mail.example" || m.Start != time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC) {
		t.Errorf("meeting %+v", m)
	}
	want := []packet.Attendee{{Name: "Ada", Address: "ada@mail.example", Response: "accepted"}, {Address: "bo@mail.example", Response: "none", Optional: true}}
	if len(m.Attendees) != 2 || m.Attendees[0] != want[0] || m.Attendees[1] != want[1] || m.AttendeeCount != 2 {
		t.Errorf("guests (no owner, no room) %+v", m.Attendees)
	}
	if away.ShowAs != "outOfOffice" {
		t.Errorf("oof %+v", away)
	}
}

func TestListEventsDescriptionOnlyWhenAsked(t *testing.T) {
	f := newFake(t)
	f.on("GET", "/me/calendar/calendarView", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		checkView(t, r, true)
		reply(w, 200, map[string]any{"value": []any{graphEvent("m1", "Plan", "2026-12-14T09:00:00", "2026-12-14T10:00:00", map[string]any{
			"body": map[string]any{"contentType": "text", "content": "Agenda: budget"},
		})}})
	})
	o := listDay(t, "Europe/Warsaw")
	o.IncludeDescription, o.MaxDescription = true, 6
	got, err := client(t, f).ListEvents(ctx, o)
	if err != nil || got.Events[0].Description != "Agenda" {
		t.Errorf("description %+v %v", got, err)
	}
}

func TestListEventsChecksTheOwnerOfANamedCalendar(t *testing.T) {
	f := newFake(t)
	f.on("GET", "/me/calendars/work", ok(map[string]any{"id": "work", "owner": map[string]any{"address": "ME@example.com"}}))
	f.on("GET", "/me/calendars/work/calendarView", ok(map[string]any{"value": []any{graphEvent("w1", "Standup", "2026-12-14T08:30:00", "2026-12-14T08:45:00", nil)}}))
	f.on("GET", "/me/calendars/team", ok(map[string]any{"id": "team", "owner": map[string]any{"address": "lead@mail.example"}}))
	o := listDay(t, "Europe/Warsaw")
	o.Calendars = []string{"work"}
	got, err := client(t, f).ListEvents(ctx, o)
	if err != nil || len(got.Events) != 1 || got.Events[0].CalendarID != "work" {
		t.Fatalf("owned: %+v %v", got, err)
	}
	o.Calendars = []string{"work", "team"}
	_, err = client(t, f).ListEvents(ctx, o)
	var no *calendar.NotOwnedError
	if !errors.As(err, &no) || no.CalendarID != "team" || !strings.Contains(err.Error(), "lead@mail.example") {
		t.Errorf("shared: %v", err)
	}
	if f.count("GET /me/calendars/team/calendarView") != 0 {
		t.Error("read the events of a calendar shared with the owner")
	}
}

func TestListEventsAllOwnedSkipsSharedCalendars(t *testing.T) {
	f := newFake(t)
	f.on("GET", "/me/calendars", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if r.URL.Query().Get("$skip") == "" {
			reply(w, 200, map[string]any{"value": []any{
				map[string]any{"id": "main", "owner": map[string]any{"address": "me@example.com"}},
				map[string]any{"id": "boss", "owner": map[string]any{"address": "boss@mail.example"}},
			}, "@odata.nextLink": f.srv.URL + "/v1.0/me/calendars?$skip=2"})
			return
		}
		reply(w, 200, map[string]any{"value": []any{map[string]any{"id": "side", "owner": map[string]any{"address": "me@example.com"}}}})
	})
	f.on("GET", "/me/calendars/main/calendarView", ok(map[string]any{"value": []any{graphEvent("m", "A", "2026-12-14T10:00:00", "2026-12-14T11:00:00", nil)}}))
	f.on("GET", "/me/calendars/side/calendarView", ok(map[string]any{"value": []any{graphEvent("s", "B", "2026-12-14T09:00:00", "2026-12-14T09:30:00", nil)}}))
	o := listDay(t, "Europe/Warsaw")
	o.AllOwned = true
	got, err := client(t, f).ListEvents(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Calendars, ",") != "main,side" || len(got.Events) != 2 || got.Events[0].EventID != "s" {
		t.Errorf("all owned %+v", got)
	}
	if f.count("GET /me/calendars/main") != 0 {
		t.Error("checked the owner again for a calendar the list already showed")
	}
}

func TestListEventsRefusesBadIDsAndKeepsTheTokenOut(t *testing.T) {
	f := newFake(t)
	o := listDay(t, "UTC")
	o.Calendars = []string{"../../users/boss/calendar"}
	if _, err := client(t, f).ListEvents(ctx, o); !errors.As(err, new(*calendar.InvalidError)) {
		t.Errorf("bad id: %v", err)
	}
	f.on("GET", "/me/calendar/calendarView", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		reply(w, 401, map[string]any{"error": map[string]any{"code": "InvalidAuthenticationToken", "message": "expired"}})
	})
	o.Calendars = nil
	_, err := client(t, f).ListEvents(ctx, o)
	if !errors.Is(err, connect.ErrNeedsReconnect) || strings.Contains(err.Error(), "Bearer") {
		t.Errorf("401: %v", err)
	}
}
