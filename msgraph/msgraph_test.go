package msgraph

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/packet"
)

// fakeGraph answers only the routes a test registers. Any other request
// fails the test, so each test also proves what the provider does NOT call
// (no send without approval, no second create on a retry …).
type fakeGraph struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	routes map[string]func(w http.ResponseWriter, r *http.Request, body map[string]any)
	calls  []string
}

func newFake(t *testing.T) *fakeGraph {
	f := &fakeGraph{t: t, routes: map[string]func(http.ResponseWriter, *http.Request, map[string]any){}}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGraph) on(method, path string, h func(w http.ResponseWriter, r *http.Request, body map[string]any)) {
	f.routes[method+" "+path] = h
}

func (f *fakeGraph) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/v1.0")
	f.mu.Lock()
	f.calls = append(f.calls, key)
	f.mu.Unlock()
	if got := r.Header.Get("Authorization"); got != "Bearer tok" {
		f.t.Errorf("%s: Authorization = %q", key, got)
	}
	if !strings.Contains(r.Header.Get("Prefer"), `IdType="ImmutableId"`) {
		f.t.Errorf("%s: missing immutable ids in Prefer: %q", key, r.Header.Get("Prefer"))
	}
	var body map[string]any
	if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			f.t.Errorf("%s: body is not JSON: %v", key, err)
		}
	}
	h, ok := f.routes[key]
	if !ok {
		f.t.Errorf("unexpected request: %s?%s", key, r.URL.RawQuery)
		http.Error(w, "unexpected", http.StatusInternalServerError)
		return
	}
	h(w, r, body)
}

func (f *fakeGraph) count(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == key {
			n++
		}
	}
	return n
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func ok(v any) func(http.ResponseWriter, *http.Request, map[string]any) {
	return func(w http.ResponseWriter, _ *http.Request, _ map[string]any) { reply(w, http.StatusOK, v) }
}

var now = time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)

func client(t *testing.T, f *fakeGraph) *Client {
	t.Helper()
	c, err := New(connect.Account{Provider: connect.Microsoft365, Address: "me@example.com", AccessToken: "tok"},
		WithBaseURL(f.srv.URL+"/v1.0"), WithClock(func() time.Time { return now }), WithRetry(2, time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func approval() packet.Approval { return packet.Approval{By: "user_1", At: now} }

var ctx = context.Background()

func TestRegisteredForMicrosoft365(t *testing.T) {
	m, err := mail.Open(ctx, connect.Account{Provider: connect.Microsoft365, AccessToken: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if _, isClient := m.(*Client); !isClient {
		t.Fatalf("mail.Open returned %T", m)
	}
}

func TestNewRejectsWrongProviderAndMissingToken(t *testing.T) {
	if _, err := New(connect.Account{Provider: connect.Google, AccessToken: "tok"}); err == nil {
		t.Error("accepted a google account")
	}
	if _, err := New(connect.Account{Provider: connect.Microsoft365}); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("missing token: err = %v, want ErrNeedsReconnect", err)
	}
}

func TestNewWithEmptyCursorStartsFromNowWithoutReading(t *testing.T) {
	f := newFake(t) // no routes: any request fails
	msgs, next, err := client(t, f).New(ctx, "", mail.NewOptions{})
	if err != nil || len(msgs) != 0 {
		t.Fatalf("msgs=%d err=%v", len(msgs), err)
	}
	pos, err := decodeCursor(next)
	if err != nil || !pos.Since.Equal(now) {
		t.Fatalf("cursor %+v err %v, want since %v", pos, err, now)
	}
}

func TestNewPagesSkipsSeenAndAdvancesCursor(t *testing.T) {
	f := newFake(t)
	t0 := now.Add(-time.Hour)
	msg := func(id string, at time.Time) map[string]any {
		return map[string]any{
			"id": id, "conversationId": "conv", "subject": "s " + id, "receivedDateTime": at.Format(time.RFC3339),
			"from":       map[string]any{"emailAddress": map[string]any{"name": "Anna", "address": "anna@example.com"}},
			"body":       map[string]any{"contentType": "text", "content": "Grüße aus Berlin, " + id},
			"categories": []string{"Clients"}, "importance": "High",
		}
	}
	f.on("GET", "/me/mailFolders/inbox", ok(map[string]any{"id": "INBOX"}))
	f.on("GET", "/me/mailFolders/INBOX/messages", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if r.URL.Query().Get("page") == "2" {
			reply(w, 200, map[string]any{"value": []any{msg("m3", t0.Add(time.Minute))}})
			return
		}
		if got := r.URL.Query().Get("$filter"); got != "receivedDateTime ge "+t0.Format(time.RFC3339) {
			t.Errorf("$filter = %q", got)
		}
		if !strings.Contains(r.Header.Get("Prefer"), preferText) {
			t.Errorf("body requested without text Prefer")
		}
		reply(w, 200, map[string]any{
			"value":           []any{msg("m1", t0), msg("m2", t0)},
			"@odata.nextLink": f.srv.URL + "/v1.0/me/mailFolders/INBOX/messages?page=2",
		})
	})
	cur := encodeCursor(cursor{Since: t0, IDs: []string{"m1"}}) // m1 was handled last time
	msgs, next, err := client(t, f).New(ctx, cur, mail.NewOptions{Folder: "Inbox", IncludeBody: true, MaxBodyChars: 9})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].MessageID != "m2" || msgs[1].MessageID != "m3" {
		t.Fatalf("got %+v, want m2 then m3", msgs)
	}
	if msgs[0].BodyText != "Grüße aus" { // 9 characters, cut on runes
		t.Errorf("body = %q", msgs[0].BodyText)
	}
	if msgs[0].From.Address != "anna@example.com" || msgs[0].Importance != "high" || msgs[0].Labels[0] != "Clients" {
		t.Errorf("mapped %+v", msgs[0])
	}
	pos, _ := decodeCursor(next)
	if !pos.Since.Equal(t0.Add(time.Minute)) || len(pos.IDs) != 1 || pos.IDs[0] != "m3" {
		t.Errorf("next cursor %+v", pos)
	}
}

func TestNextLinkToAnotherHostIsRefused(t *testing.T) {
	f := newFake(t)
	f.on("GET", "/me/mailFolders/inbox", ok(map[string]any{"id": "INBOX"}))
	f.on("GET", "/me/mailFolders/INBOX/messages", ok(map[string]any{"value": []any{}, "@odata.nextLink": "https://attacker.example/steal"}))
	_, _, err := client(t, f).New(ctx, encodeCursor(cursor{Since: now}), mail.NewOptions{})
	if err == nil || !strings.Contains(err.Error(), "another host") {
		t.Fatalf("err = %v, want refusal", err)
	}
}

func TestThreadSortsTrimsAndMarksOwner(t *testing.T) {
	f := newFake(t)
	f.on("GET", "/me/messages/m9", ok(map[string]any{"conversationId": "c'1"}))
	f.on("GET", "/me/messages", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if got := r.URL.Query().Get("$filter"); got != "conversationId eq 'c''1'" {
			t.Errorf("$filter = %q (quotes must be doubled)", got)
		}
		at := func(h int) string { return now.Add(time.Duration(h) * time.Hour).Format(time.RFC3339) }
		reply(w, 200, map[string]any{"value": []any{
			map[string]any{"id": "c", "sentDateTime": at(3), "from": map[string]any{"emailAddress": map[string]any{"address": "ME@example.com"}}},
			map[string]any{"id": "a", "sentDateTime": at(1), "from": map[string]any{"emailAddress": map[string]any{"address": "x@example.com"}}},
			map[string]any{"id": "b", "sentDateTime": at(2), "from": map[string]any{"emailAddress": map[string]any{"address": "x@example.com"}}},
		}})
	})
	th, err := client(t, f).Thread(ctx, "m9", mail.ThreadOptions{MaxMessages: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(th.Messages) != 2 || th.Messages[0].MessageID != "b" || th.Messages[1].MessageID != "c" {
		t.Fatalf("got %+v, want the newest two in order", th.Messages)
	}
	if th.Messages[0].FromOwner || !th.Messages[1].FromOwner {
		t.Errorf("fromOwner wrong: %+v", th.Messages)
	}
}

func TestLabelAddsCategoryOnce(t *testing.T) {
	f := newFake(t)
	cats := []string{"Clients"}
	f.on("GET", "/me/messages/m1", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		reply(w, 200, map[string]any{"categories": cats})
	})
	f.on("PATCH", "/me/messages/m1", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		got, _ := json.Marshal(body["categories"])
		if string(got) != `["Clients","Boss"]` {
			t.Errorf("categories = %s", got)
		}
		cats = []string{"Clients", "Boss"}
		reply(w, 200, nil)
	})
	c := client(t, f)
	req := packet.MailChangeRequested{MessageID: "m1", Label: "Boss", IdempotencyKey: "inst:m1:label"}
	if ch, err := c.Label(ctx, req, true); err != nil || ch.Change != "labelled" {
		t.Fatalf("first: %+v %v", ch, err)
	}
	if ch, err := c.Label(ctx, req, true); err != nil || ch.Change != "unchanged" {
		t.Fatalf("retry: %+v %v", ch, err)
	}
	if n := f.count("PATCH /me/messages/m1"); n != 1 {
		t.Errorf("PATCH sent %d times, want 1", n)
	}
}

func TestMoveCreatesFolderAndIsIdempotent(t *testing.T) {
	f := newFake(t)
	parent := "INBOX"
	f.on("GET", "/me/mailFolders", ok(map[string]any{"value": []any{}}))
	f.on("POST", "/me/mailFolders", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		if body["displayName"] != "Receipts" {
			t.Errorf("displayName = %v", body["displayName"])
		}
		reply(w, 201, map[string]any{"id": "RCPT"})
	})
	f.on("GET", "/me/messages/m1", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		reply(w, 200, map[string]any{"parentFolderId": parent})
	})
	f.on("POST", "/me/messages/m1/move", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		if body["destinationId"] != "RCPT" {
			t.Errorf("destinationId = %v", body["destinationId"])
		}
		parent = "RCPT" // immutable id: the message keeps m1
		reply(w, 201, map[string]any{"id": "m1"})
	})
	c := client(t, f)
	req := packet.MailChangeRequested{MessageID: "m1", Folder: "Receipts", IdempotencyKey: "inst:m1:move"}
	if ch, err := c.Move(ctx, req, true); err != nil || ch.Change != "moved" {
		t.Fatalf("first: %+v %v", ch, err)
	}
	if ch, err := c.Move(ctx, req, true); err != nil || ch.Change != "unchanged" {
		t.Fatalf("retry: %+v %v", ch, err)
	}
	if n := f.count("POST /me/messages/m1/move"); n != 1 {
		t.Errorf("moved %d times, want 1", n)
	}
}

func TestDraftReplyIsStampedAndNotDuplicated(t *testing.T) {
	f := newFake(t)
	var stamped string
	f.on("GET", "/me/messages", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if !strings.Contains(r.URL.Query().Get("$filter"), "singleValueExtendedProperties/Any") {
			t.Errorf("lookup is not by idempotency key: %s", r.URL.Query().Get("$filter"))
		}
		if stamped == "" {
			reply(w, 200, map[string]any{"value": []any{}})
			return
		}
		reply(w, 200, map[string]any{"value": []any{map[string]any{"id": "d1", "conversationId": "conv", "isDraft": true}}})
	})
	f.on("POST", "/me/messages/m1/createReply", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		if body["comment"] != "Danke, Dienstag passt." {
			t.Errorf("comment = %v", body["comment"])
		}
		msg, _ := body["message"].(map[string]any)
		props, _ := msg["singleValueExtendedProperties"].([]any)
		if len(props) != 1 {
			t.Fatalf("draft not stamped: %v", msg)
		}
		p := props[0].(map[string]any)
		if p["id"] != IdempotencyProperty {
			t.Errorf("property id = %v", p["id"])
		}
		stamped = p["value"].(string)
		reply(w, 201, map[string]any{"id": "d1", "conversationId": "conv", "webLink": "https://outlook.office.com/d1"})
	})
	c := client(t, f)
	req := packet.DraftRequested{InReplyTo: "m1", To: []packet.Address{{Address: "anna@example.com"}}, Subject: "Re: Termin", BodyText: "Danke, Dienstag passt.", Language: "de", IdempotencyKey: "inst:m1:draft"}
	d, err := c.Draft(ctx, req)
	if err != nil || d.DraftID != "d1" || stamped != "inst:m1:draft" {
		t.Fatalf("first: %+v %v stamped=%q", d, err, stamped)
	}
	if d2, err := c.Draft(ctx, req); err != nil || d2.DraftID != "d1" {
		t.Fatalf("retry: %+v %v", d2, err)
	}
	if n := f.count("POST /me/messages/m1/createReply"); n != 1 {
		t.Errorf("createReply called %d times, want 1", n)
	}
}

func TestSendNeedsApprovalAndDoesNotResend(t *testing.T) {
	f := newFake(t)
	c := client(t, f)
	if _, err := c.Send(ctx, packet.DraftApproved{DraftID: "d1", IdempotencyKey: "k"}); !errors.Is(err, connect.ErrNotApproved) {
		t.Fatalf("no approval: err = %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("called Graph without approval: %v", f.calls)
	}
	isDraft := true
	f.on("GET", "/me/messages/d1", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		reply(w, 200, map[string]any{"id": "d1", "isDraft": isDraft, "sentDateTime": now.Format(time.RFC3339)})
	})
	f.on("POST", "/me/messages/d1/send", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		isDraft = false
		reply(w, 202, nil)
	})
	req := packet.DraftApproved{DraftID: "d1", Approval: approval(), IdempotencyKey: "k"}
	if _, err := c.Send(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(ctx, req); err != nil {
		t.Fatal(err)
	}
	if n := f.count("POST /me/messages/d1/send"); n != 1 {
		t.Errorf("sent %d times, want 1", n)
	}
}

func TestForwardDraftsThenSendsOnce(t *testing.T) {
	f := newFake(t)
	state := "none" // none → draft → sent
	f.on("GET", "/me/messages", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		switch state {
		case "none":
			reply(w, 200, map[string]any{"value": []any{}})
		default:
			reply(w, 200, map[string]any{"value": []any{map[string]any{"id": "fw1", "isDraft": state == "draft", "sentDateTime": now.Format(time.RFC3339)}}})
		}
	})
	f.on("POST", "/me/messages/m1/createForward", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		to, _ := json.Marshal(body["toRecipients"])
		if !strings.Contains(string(to), "accountant@example.com") {
			t.Errorf("toRecipients = %s", to)
		}
		state = "draft"
		reply(w, 201, map[string]any{"id": "fw1", "isDraft": true})
	})
	f.on("POST", "/me/messages/fw1/send", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		state = "sent"
		reply(w, 202, nil)
	})
	c := client(t, f)
	req := packet.ForwardApproved{MessageID: "m1", To: []packet.Address{{Address: "accountant@example.com"}}, Approval: approval(), IdempotencyKey: "inst:m1:fwd"}
	if _, err := c.Forward(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Forward(ctx, req); err != nil {
		t.Fatal(err)
	}
	if f.count("POST /me/messages/m1/createForward") != 1 || f.count("POST /me/messages/fw1/send") != 1 {
		t.Errorf("calls %v, want one createForward and one send", f.calls)
	}
	if _, err := c.Forward(ctx, packet.ForwardApproved{MessageID: "m1", To: req.To, IdempotencyKey: "x"}); !errors.Is(err, connect.ErrNotApproved) {
		t.Errorf("forward without approval: err = %v", err)
	}
}

func TestFreeBusyKeepsOnlyTimesAndStatus(t *testing.T) {
	f := newFake(t)
	f.on("POST", "/me/calendar/getSchedule", func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if !strings.Contains(r.Header.Get("Prefer"), preferUTC) {
			t.Errorf("missing UTC Prefer")
		}
		if s, _ := json.Marshal(body["schedules"]); string(s) != `["me@example.com"]` {
			t.Errorf("schedules = %s", s)
		}
		reply(w, 200, map[string]any{"value": []any{map[string]any{"scheduleItems": []any{
			map[string]any{"status": "busy", "subject": "Salary review with HR", "start": map[string]any{"dateTime": "2026-12-08T09:00:00.0000000", "timeZone": "UTC"}, "end": map[string]any{"dateTime": "2026-12-08T10:00:00.0000000", "timeZone": "UTC"}},
			map[string]any{"status": "free", "start": map[string]any{"dateTime": "2026-12-08T10:00:00.0000000", "timeZone": "UTC"}, "end": map[string]any{"dateTime": "2026-12-08T11:00:00.0000000", "timeZone": "UTC"}},
			map[string]any{"status": "oof", "start": map[string]any{"dateTime": "2026-12-08T13:00:00.0000000", "timeZone": "UTC"}, "end": map[string]any{"dateTime": "2026-12-08T17:00:00.0000000", "timeZone": "UTC"}},
		}}}})
	})
	start := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	got, err := client(t, f).FreeBusy(ctx, packet.TimeRange{Start: start, End: start.Add(10 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Busy) != 2 || got.Busy[0].Status != "busy" || got.Busy[1].Status != "outOfOffice" {
		t.Fatalf("busy = %+v", got.Busy)
	}
	if !got.Busy[0].Start.Equal(time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("start = %v", got.Busy[0].Start)
	}
	if raw, _ := json.Marshal(got); strings.Contains(string(raw), "Salary") {
		t.Errorf("a subject leaked into the packet: %s", raw)
	}
}

func TestCreateEventInvitesOnceAndIsIdempotent(t *testing.T) {
	f := newFake(t)
	var made map[string]any
	f.on("GET", "/me/events", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if !strings.Contains(r.URL.Query().Get("$filter"), "'inst:m1:event'") {
			t.Errorf("lookup filter = %q", r.URL.Query().Get("$filter"))
		}
		if made == nil {
			reply(w, 200, map[string]any{"value": []any{}})
			return
		}
		reply(w, 200, map[string]any{"value": []any{made}})
	})
	f.on("POST", "/me/events", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		if body["transactionId"] != "inst:m1:event" {
			t.Errorf("transactionId = %v", body["transactionId"])
		}
		att, _ := body["attendees"].([]any)
		if len(att) != 1 {
			t.Fatalf("attendees = %v (the owner and the duplicate must be dropped)", body["attendees"])
		}
		a := att[0].(map[string]any)
		if a["type"] != "required" || a["emailAddress"].(map[string]any)["address"] != "anna@example.com" {
			t.Errorf("attendee = %v", a)
		}
		// 15:00 in Warsaw (CET, +01:00) is 14:00Z: sent as Warsaw wall clock.
		if st := body["start"].(map[string]any); st["dateTime"] != "2026-12-08T15:00:00" || st["timeZone"] != "Europe/Warsaw" {
			t.Errorf("start = %v", st)
		}
		if body["body"].(map[string]any)["content"] != "About the offer" {
			t.Errorf("body = %v", body["body"])
		}
		made = map[string]any{"id": "e1", "webLink": "https://outlook.office.com/e1",
			"start":     map[string]any{"dateTime": "2026-12-08T14:00:00.0000000", "timeZone": "UTC"},
			"end":       map[string]any{"dateTime": "2026-12-08T15:00:00.0000000", "timeZone": "UTC"},
			"attendees": []any{map[string]any{"emailAddress": map[string]any{"address": "anna@example.com"}}}}
		reply(w, 201, made)
	})
	c := client(t, f)
	start := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	req := packet.EventApproved{Title: "Call with Anna", Start: start, End: start.Add(time.Hour), TimeZone: "Europe/Warsaw", Notes: "About the offer",
		Attendees: []packet.Address{{Name: "Anna", Address: "anna@example.com"}, {Address: "ANNA@example.com"}, {Address: "me@example.com"}},
		Approval:  approval(), IdempotencyKey: "inst:m1:event"}
	if _, err := c.CreateEvent(ctx, "", packet.EventApproved{Title: "x", Start: start, End: start.Add(time.Hour), IdempotencyKey: "inst:m1:event"}); !errors.Is(err, connect.ErrNotApproved) {
		t.Fatalf("no approval: %v", err)
	}
	if f.count("GET /me/events")+f.count("POST /me/events") != 0 {
		t.Fatal("an unapproved event reached Graph")
	}
	ev, err := c.CreateEvent(ctx, "", req)
	if err != nil || ev.EventID != "e1" || !ev.Start.Equal(start) || len(ev.Invited) != 1 {
		t.Fatalf("first: %+v %v", ev, err)
	}
	if ev2, err := c.CreateEvent(ctx, "", req); err != nil || ev2.EventID != "e1" {
		t.Fatalf("retry: %+v %v", ev2, err)
	}
	if n := f.count("POST /me/events"); n != 1 {
		t.Errorf("created %d events, want 1 (invitations would go out twice)", n)
	}
}

func TestCreateAllDayEventOnAnotherCalendar(t *testing.T) {
	f := newFake(t)
	path := "/me/calendars/AAMkAGI2-cal/events"
	f.on("GET", path, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		reply(w, 200, map[string]any{"value": []any{}})
	})
	f.on("POST", path, func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		if body["isAllDay"] != true {
			t.Errorf("isAllDay = %v", body["isAllDay"])
		}
		// Sunday 2027-03-28 is the day clocks go forward in Warsaw: still midnight to midnight.
		st, en := body["start"].(map[string]any), body["end"].(map[string]any)
		if st["dateTime"] != "2027-03-28T00:00:00" || en["dateTime"] != "2027-03-29T00:00:00" || st["timeZone"] != "Europe/Warsaw" {
			t.Errorf("days = %v .. %v", st, en)
		}
		if _, has := body["attendees"]; has {
			t.Error("attendees sent without any")
		}
		reply(w, 201, map[string]any{"id": "e2", "isAllDay": true,
			"start": map[string]any{"dateTime": "2027-03-27T23:00:00.0000000", "timeZone": "UTC"},
			"end":   map[string]any{"dateTime": "2027-03-28T22:00:00.0000000", "timeZone": "UTC"}})
	})
	waw, _ := time.LoadLocation("Europe/Warsaw")
	start := time.Date(2027, 3, 28, 0, 0, 0, 0, waw)
	end := time.Date(2027, 3, 29, 0, 0, 0, 0, waw) // 23 hours later
	ev, err := client(t, f).CreateEvent(ctx, "AAMkAGI2-cal", packet.EventApproved{Title: "Invoice due", Start: start, End: end, AllDay: true, TimeZone: "Europe/Warsaw", Approval: approval(), IdempotencyKey: "inst:m2:deadline"})
	if err != nil || !ev.AllDay || !ev.Start.Equal(start) || !ev.End.Equal(end) || ev.Invited != nil {
		t.Fatalf("%+v %v", ev, err)
	}
}

func TestRespondNeedsApprovalAndSkipsSameAnswer(t *testing.T) {
	f := newFake(t)
	resp := "notResponded"
	f.on("GET", "/me/events/e1", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		reply(w, 200, map[string]any{"responseStatus": map[string]any{"response": resp, "time": now.Format(time.RFC3339)}})
	})
	f.on("POST", "/me/events/e1/accept", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		if body["sendResponse"] != true {
			t.Errorf("sendResponse = %v", body["sendResponse"])
		}
		resp = "accepted"
		reply(w, 202, nil)
	})
	c := client(t, f)
	if _, err := c.Respond(ctx, packet.EventResponseApproved{EventID: "e1", Response: "accept", IdempotencyKey: "k"}); !errors.Is(err, connect.ErrNotApproved) {
		t.Fatalf("no approval: err = %v", err)
	}
	req := packet.EventResponseApproved{EventID: "e1", Response: "accept", Approval: approval(), IdempotencyKey: "k"}
	for i := 0; i < 2; i++ {
		if _, err := c.Respond(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.count("POST /me/events/e1/accept"); n != 1 {
		t.Errorf("answered %d times, want 1", n)
	}
}

func TestUnauthorizedMeansReconnect(t *testing.T) {
	f := newFake(t)
	f.on("GET", "/me/messages/m1", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		reply(w, 401, map[string]any{"error": map[string]any{"code": "InvalidAuthenticationToken", "message": "expired"}})
	})
	_, err := client(t, f).Label(ctx, packet.MailChangeRequested{MessageID: "m1", Label: "x", IdempotencyKey: "k"}, false)
	if !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Fatalf("err = %v, want ErrNeedsReconnect", err)
	}
	if strings.Contains(err.Error(), "tok") {
		t.Errorf("error message contains the token: %v", err)
	}
}

func TestThrottledRequestIsRetried(t *testing.T) {
	f := newFake(t)
	n := 0
	f.on("GET", "/me/messages/m1", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		n++
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			reply(w, 429, map[string]any{"error": map[string]any{"code": "TooManyRequests"}})
			return
		}
		reply(w, 200, map[string]any{"categories": []string{"x"}})
	})
	if _, err := client(t, f).Label(ctx, packet.MailChangeRequested{MessageID: "m1", Label: "x", IdempotencyKey: "k"}, false); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("requests = %d, want 2", n)
	}
}
