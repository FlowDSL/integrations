package gcal

import (
	"context"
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

var bg = context.Background()

func TestRegisteredForGoogle(t *testing.T) {
	c, err := calendar.Open(bg, connect.Account{Provider: connect.Google, AccessToken: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.(*Client); !ok {
		t.Fatalf("calendar.Open gave %T", c)
	}
	if _, err := New(connect.Account{Provider: connect.Google}); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("no token: %v", err)
	}
	if _, err := New(connect.Account{Provider: connect.Microsoft365, AccessToken: "x"}); err == nil {
		t.Error("wrong provider accepted")
	}
}

func client(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(connect.Account{Provider: connect.Google, AccessToken: "secret-token"}, WithBaseURL(srv.URL), WithRetry(1, time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestFreeBusyAsksForThePrimaryCalendarInUTC(t *testing.T) {
	warsaw, _ := time.LoadLocation("Europe/Warsaw")
	start := time.Date(2026, 12, 8, 9, 0, 0, 0, warsaw) // 08:00Z
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/freeBusy" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer secret-token" {
			t.Errorf("auth header %q", r.Header.Get("Authorization"))
		}
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		if body["timeMin"] != "2026-12-08T08:00:00Z" || body["timeMax"] != "2026-12-08T18:00:00Z" || body["timeZone"] != "UTC" {
			t.Errorf("window = %s", raw)
		}
		if items, _ := json.Marshal(body["items"]); string(items) != `[{"id":"primary"}]` {
			t.Errorf("items = %s", items)
		}
		w.Write([]byte(`{"kind":"calendar#freeBusy","timeMin":"2026-12-08T08:00:00.000Z","timeMax":"2026-12-08T18:00:00.000Z",
			"calendars":{"primary":{"busy":[
				{"start":"2026-12-08T13:00:00Z","end":"2026-12-08T14:30:00Z"},
				{"start":"2026-12-08T10:00:00+01:00","end":"2026-12-08T10:30:00+01:00"},
				{"start":"2026-12-08T07:00:00Z","end":"2026-12-08T08:30:00Z"},
				{"start":"2026-12-08T17:30:00Z","end":"2026-12-08T19:00:00Z"}
			]}}}`))
	})
	got, err := c.FreeBusy(bg, packet.TimeRange{Start: start, End: start.Add(10 * time.Hour), TimeZone: "Europe/Warsaw"})
	if err != nil {
		t.Fatal(err)
	}
	at := func(h, m int) time.Time { return time.Date(2026, 12, 8, h, m, 0, 0, time.UTC) }
	want := []packet.BusySlot{
		{Start: at(8, 0), End: at(8, 30), Status: "busy"}, // clipped to the window
		{Start: at(9, 0), End: at(9, 30), Status: "busy"}, // offset normalised to UTC
		{Start: at(13, 0), End: at(14, 30), Status: "busy"},
		{Start: at(17, 30), End: at(18, 0), Status: "busy"},
	}
	if len(got.Busy) != len(want) {
		t.Fatalf("busy = %+v", got.Busy)
	}
	for i, w := range want {
		g := got.Busy[i]
		if !g.Start.Equal(w.Start) || !g.End.Equal(w.End) || g.Status != w.Status || g.Start.Location() != time.UTC {
			t.Errorf("busy[%d] = %+v, want %+v", i, g, w)
		}
	}
	if !got.Start.Equal(at(8, 0)) || !got.End.Equal(at(18, 0)) {
		t.Errorf("window = %v – %v", got.Start, got.End)
	}
}

func TestFreeBusyKeepsOnlyTimes(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, _ *http.Request) {
		// Fields Google does not send today: the packet must not carry them
		// even if it ever does.
		w.Write([]byte(`{"calendars":{"primary":{"busy":[{"start":"2026-12-08T09:00:00Z","end":"2026-12-08T10:00:00Z","summary":"Salary review with HR","attendees":["hr@example.com"]}]}}}`))
	})
	start := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	got, err := c.FreeBusy(bg, packet.TimeRange{Start: start, End: start.Add(4 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), "Salary") || strings.Contains(string(raw), "hr@") {
		t.Errorf("event details leaked into the packet: %s", raw)
	}
}

func TestFreeBusyEmptyDayIsAnEmptyList(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"calendars":{"primary":{"busy":[]}}}`))
	})
	start := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	got, err := c.FreeBusy(bg, packet.TimeRange{Start: start, End: start.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(got.Busy); string(raw) != "[]" {
		t.Errorf("busy = %s, want [] (not null)", raw)
	}
}

func TestFreeBusyRejectsAnEmptyWindowWithoutCalling(t *testing.T) {
	c := client(t, func(http.ResponseWriter, *http.Request) { t.Error("called the API") })
	start := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	if _, err := c.FreeBusy(bg, packet.TimeRange{Start: start, End: start}); err == nil {
		t.Error("an empty window was accepted")
	}
}

func TestFreeBusyCalendarErrors(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"calendars":{"primary":{"errors":[{"domain":"global","reason":"notFound"}]}}}`))
	})
	start := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	_, err := c.FreeBusy(bg, packet.TimeRange{Start: start, End: start.Add(time.Hour)})
	var ge *Error
	if !errors.As(err, &ge) || ge.Reason != "notFound" || ge.Temporary() {
		t.Errorf("notFound: %v", err)
	}
	c = client(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"calendars":{"primary":{"errors":[{"domain":"global","reason":"backendError"}]}}}`))
	})
	_, err = c.FreeBusy(bg, packet.TimeRange{Start: start, End: start.Add(time.Hour)})
	if !errors.As(err, &ge) || !ge.Temporary() {
		t.Errorf("backendError should be temporary: %v", err)
	}
}

func TestErrorsMapForTheNodes(t *testing.T) {
	status, body, hits := 401, `{"error":{"code":401,"message":"Invalid Credentials","errors":[{"reason":"authError"}]}}`, 0
	c := client(t, func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(status)
		w.Write([]byte(body))
	})
	start := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	r := packet.TimeRange{Start: start, End: start.Add(time.Hour)}
	_, err := c.FreeBusy(bg, r)
	if !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("401: %v", err)
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Error("the error contains the token")
	}

	// The owner unticked calendar access on Google's consent screen, or removed it later.
	status, body = 403, `{"error":{"code":403,"message":"Request had insufficient authentication scopes.","errors":[{"reason":"insufficientPermissions"}],"status":"PERMISSION_DENIED"}}`
	if _, err = c.FreeBusy(bg, r); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("403 insufficientPermissions: %v", err)
	}

	status, body, hits = 403, `{"error":{"code":403,"message":"slow down","errors":[{"reason":"rateLimitExceeded"}]}}`, 0
	_, err = c.FreeBusy(bg, r)
	var ge *Error
	if !errors.As(err, &ge) || !ge.RateLimited() {
		t.Errorf("rate limit: %v", err)
	}
	if hits != 2 {
		t.Errorf("rate limited request tried %d times, want 2 (one retry)", hits)
	}

	status, body = 500, `{}`
	if _, err = c.FreeBusy(bg, r); !errors.As(err, &ge) || !ge.Temporary() {
		t.Errorf("500: %v", err)
	}
}

func TestUnbuiltMethods(t *testing.T) {
	c := client(t, func(http.ResponseWriter, *http.Request) { t.Error("called the API") })
	start := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	if _, err := c.CreateEvent(bg, "", packet.EventApproved{Title: "x", Start: start, End: start.Add(time.Hour), IdempotencyKey: "k"}); !errors.Is(err, connect.ErrNotApproved) {
		t.Errorf("CreateEvent without approval: %v", err)
	}
	if _, err := c.Respond(bg, packet.EventResponseApproved{EventID: "e", Response: "accept"}); !errors.Is(err, connect.ErrNotApproved) {
		t.Errorf("Respond without approval: %v", err)
	}
	ok := packet.EventResponseApproved{EventID: "e", Response: "accept", Approval: packet.Approval{By: "owner", At: start}}
	if _, err := c.Respond(bg, ok); !errors.Is(err, ErrNotBuilt) {
		t.Errorf("Respond: %v", err)
	}
}
