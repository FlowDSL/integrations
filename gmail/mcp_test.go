package gmail

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/mail/mailtest"
	"github.com/flowdsl/integrations/packet"
)

var ada = packet.Address{Name: "Ada Client", Address: "ada@client.example"}

// mcpSetup returns the fake, its server and a client for it.
func mcpSetup(t *testing.T, opts ...MCPOption) (*fakeMCP, *httptest.Server, *MCPClient) {
	t.Helper()
	f := newFakeMCP(t)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv, newMCPClient(t, f, srv, opts...)
}

// TestMCPConformance runs the shared mail suite against the MCP transport.
// What cannot pass is named with the reason, not hidden.
func TestMCPConformance(t *testing.T) {
	f := newFakeMCP(t)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	mailtest.Run(t, mailtest.Harness{
		Provider: connect.Google,
		Owner:    "me@gmail.example",
		Open:     func(t *testing.T) mail.Mailbox { return newMCPClient(t, f, srv) },
		Deliver:  func(_ *testing.T, in mailtest.Incoming) { f.deliver(in) },
		Sent:     func(_ *testing.T, s string) []mailtest.Outgoing { return f.outgoing(s) },
		Tick:     f.tick,
		// The read tools return no Message-ID header.
		NoInternetMessageID: true,
		Known: map[string]string{
			"MoveIsIdempotent": "Move takes the message out of the inbox and Google asks a person to confirm that on every call (JSON-RPC -32021); the typed error is tested in TestMCPMoveNeedsConfirmation",
		},
	})
}

func TestMCPHeadersOnEveryRequest(t *testing.T) {
	f, srv, c := mcpSetup(t)
	ctx := context.Background()
	if _, err := c.Recent(ctx, mail.RecentOptions{Folder: "Inbox", Limit: 1}); err != nil {
		t.Fatal(err) // the fake answers -32020 when a header is missing or wrong
	}
	f.deliver(mailtest.Incoming{From: ada, Subject: "hello", Body: "b"})
	if _, err := c.Recent(ctx, mail.RecentOptions{Folder: "Inbox", Limit: 5, IncludeBody: true}); err != nil {
		t.Fatal(err)
	}
	if len(f.requests) < 3 {
		t.Fatalf("requests: %+v", f.requests)
	}
	for _, r := range f.requests {
		if r.Method != "tools/call" || r.Name == "" {
			t.Errorf("request %+v", r)
		}
	}

	// A request without the headers is refused the way Google refuses it, and
	// the client surfaces that as a typed error with code -32020.
	req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_labels","arguments":{}}}`))
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("fake accepted a request without Mcp-Method: %d", resp.StatusCode)
	}
	_, err = c.rpc(ctx, "tools/call", "other_tool", map[string]any{"name": "list_labels", "arguments": map[string]any{}})
	var me *MCPError
	if !errors.As(err, &me) || me.Code != CodeHeaderMismatch || me.Status != 400 {
		t.Errorf("header mismatch: %v", err)
	}
}

func TestMCPMoveNeedsConfirmation(t *testing.T) {
	f, _, c := mcpSetup(t)
	ctx := context.Background()
	f.deliver(mailtest.Incoming{From: ada, Subject: "archive me", Body: "b"})
	f.tick()
	recent, err := c.Recent(ctx, mail.RecentOptions{Folder: "Inbox", Limit: 1})
	if err != nil || len(recent) != 1 {
		t.Fatalf("%v %v", err, recent)
	}
	id := recent[0].MessageID

	for _, folder := range []string{"Archive", "Trash", "Receipts"} {
		_, err = c.Move(ctx, packet.MailChangeRequested{MessageID: id, Folder: folder, IdempotencyKey: "k"}, true)
		if !errors.Is(err, ErrConfirmationRequired) {
			t.Fatalf("Move to %s: %v, want ErrConfirmationRequired", folder, err)
		}
		var me *MCPError
		if !errors.As(err, &me) || me.Code != CodeConfirmationRequired || !strings.Contains(string(me.Data), "elicitation") {
			t.Errorf("Move to %s: error does not carry the code and requiredCapabilities: %+v", folder, err)
		}
	}
	if !f.msgs[id].labels["INBOX"] || f.msgs[id].labels["TRASH"] {
		t.Error("a refused move changed the message")
	}

	// A message that is already out of the inbox only needs the label: that
	// works, and is idempotent.
	delete(f.msgs[id].labels, "INBOX")
	ch, err := c.Move(ctx, packet.MailChangeRequested{MessageID: id, Folder: "Receipts", IdempotencyKey: "k"}, true)
	if err != nil || ch.Change != "moved" {
		t.Fatalf("label-only move: %+v %v", ch, err)
	}
	if ch, err = c.Move(ctx, packet.MailChangeRequested{MessageID: id, Folder: "Receipts", IdempotencyKey: "k"}, true); err != nil || ch.Change != "unchanged" {
		t.Fatalf("repeated label-only move: %+v %v", ch, err)
	}
	if ch, err = c.Move(ctx, packet.MailChangeRequested{MessageID: id, Folder: "Archive", IdempotencyKey: "k"}, false); err != nil || ch.Change != "unchanged" {
		t.Fatalf("archive of a message already out of the inbox: %+v %v", ch, err)
	}
	// Back to the inbox adds INBOX, which needs no confirmation.
	if ch, err = c.Move(ctx, packet.MailChangeRequested{MessageID: id, Folder: "Inbox", IdempotencyKey: "k"}, false); err != nil || ch.Change != "moved" {
		t.Fatalf("move to Inbox: %+v %v", ch, err)
	}
	if _, err := c.Move(ctx, packet.MailChangeRequested{MessageID: id, Folder: "Nope", IdempotencyKey: "k"}, false); err == nil {
		t.Error("move to a missing label without createIfMissing must fail")
	}
}

func TestMCPToolErrorIsTyped(t *testing.T) {
	_, _, c := mcpSetup(t)
	_, err := c.Thread(context.Background(), "no-such-message", mail.ThreadOptions{})
	var te *ToolError
	if !errors.As(err, &te) || !errors.Is(err, ErrToolFailed) || !IsToolNotFound(err) || errors.Is(err, ErrConfirmationRequired) {
		t.Fatalf("err = %#v", err)
	}
	if te.Tool != "get_message" || !strings.Contains(te.Text, "not found") {
		t.Errorf("tool error: %+v", te)
	}
}

func TestMCPPagingNewIsOldestFirst(t *testing.T) {
	f, _, c := mcpSetup(t, WithMCPPaging(2, 10))
	ctx := context.Background()
	_, cur, err := c.New(ctx, "", mail.NewOptions{Folder: "Inbox"})
	if err != nil {
		t.Fatal(err)
	}
	f.tick()
	var want []string
	for _, s := range []string{"one", "two", "three", "four", "five"} {
		f.deliver(mailtest.Incoming{From: ada, Subject: s, Body: "body " + s})
		want = append(want, s)
		f.tick()
	}
	before := f.count("search_threads")
	got, next, err := c.New(ctx, cur, mail.NewOptions{Folder: "Inbox", IncludeBody: true, MaxBodyChars: 100})
	if err != nil {
		t.Fatal(err)
	}
	if n := f.count("search_threads") - before; n != 3 {
		t.Errorf("5 threads at pageSize 2 need 3 search pages, made %d", n)
	}
	var subjects []string
	for _, m := range got {
		subjects = append(subjects, m.Subject)
	}
	if strings.Join(subjects, ",") != strings.Join(want, ",") {
		t.Fatalf("want %v oldest first, got %v", want, subjects)
	}
	if again, _, _ := c.New(ctx, next, mail.NewOptions{Folder: "Inbox"}); len(again) != 0 {
		t.Errorf("committed cursor repeated %d messages", len(again))
	}

	// More threads than pages allow is an error, never a silent skip.
	small := newMCPClient(t, f, httptest.NewServer(f), WithMCPPaging(1, 2))
	if _, _, err := small.New(ctx, cur, mail.NewOptions{Folder: "Inbox"}); err == nil || !strings.Contains(err.Error(), "WithMCPPaging") {
		t.Errorf("truncated New: %v", err)
	}
}

func TestMCPNewSameSecondIsNotLostNorRepeated(t *testing.T) {
	f, _, c := mcpSetup(t)
	ctx := context.Background()
	f.deliver(mailtest.Incoming{From: ada, Subject: "first", Body: "b"})
	_, cur, _ := c.New(ctx, "", mail.NewOptions{Folder: "Inbox"})
	f.deliver(mailtest.Incoming{From: ada, Subject: "same second", Body: "b"}) // no tick: search is exact to the second only
	got, next, err := c.New(ctx, cur, mail.NewOptions{Folder: "Inbox"})
	if err != nil || len(got) != 1 || got[0].Subject != "same second" {
		t.Fatalf("%v %+v", err, got)
	}
	if again, _, _ := c.New(ctx, next, mail.NewOptions{Folder: "Inbox"}); len(again) != 0 {
		t.Fatalf("repeated: %+v", again)
	}
	if _, _, err := c.New(ctx, encodeCursor(cursor{H: "1", Since: 1}), mail.NewOptions{Folder: "Inbox"}); err == nil {
		t.Error("a REST cursor must not be accepted by the MCP transport")
	}
}

func TestMCPInboxCountCheck(t *testing.T) {
	f, _, c := mcpSetup(t, WithInboxCountCheck(24*time.Hour))
	ctx := context.Background()
	opt := mail.NewOptions{Folder: "Inbox"}
	f.deliver(mailtest.Incoming{From: ada, Subject: "old", Body: "b"})
	f.tick()
	_, cur, err := c.New(ctx, "", opt)
	if err != nil {
		t.Fatal(err)
	}
	f.tick()

	searches := f.count("search_threads")
	got, cur2, err := c.New(ctx, cur, opt)
	if err != nil || len(got) != 0 || cur2 != cur {
		t.Fatalf("idle poll: %v %v same cursor %v", err, got, cur2 == cur)
	}
	if f.count("search_threads") != searches {
		t.Error("an idle poll searched: counts were unchanged")
	}
	if f.count("list_labels") < 2 {
		t.Error("the idle poll should have read the counts")
	}

	f.deliver(mailtest.Incoming{From: ada, Subject: "fresh", Body: "b"})
	got, cur3, err := c.New(ctx, cur2, opt)
	if err != nil || len(got) != 1 || got[0].Subject != "fresh" {
		t.Fatalf("after arrival: %v %+v", err, got)
	}
	if f.count("search_threads") == searches {
		t.Error("changed counts must trigger a search")
	}

	// The safety search: counts equal, but the last full search is old.
	f.advance(25 * time.Hour)
	searches = f.count("search_threads")
	if _, _, err := c.New(ctx, cur3, opt); err != nil {
		t.Fatal(err)
	}
	if f.count("search_threads") == searches {
		t.Error("a poll after the safety interval must search even when counts are unchanged")
	}
}

func TestMCPDraftReplyAndRetry(t *testing.T) {
	f, srv, c := mcpSetup(t)
	ctx := context.Background()
	f.deliver(mailtest.Incoming{From: ada, ReplyTo: []packet.Address{{Address: "books@client.example"}}, Subject: "Invoice 7", Body: "Who pays?"})
	f.tick()
	orig, _ := c.Recent(ctx, mail.RecentOptions{Folder: "Inbox", Limit: 1})
	req := packet.DraftRequested{InReplyTo: orig[0].MessageID, BodyText: "We do.", IdempotencyKey: "draft-1"}
	d1, err := c.Draft(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if d1.ThreadID != orig[0].ThreadID {
		t.Errorf("reply draft thread %q, want the original's %q", d1.ThreadID, orig[0].ThreadID)
	}
	args := f.created[0]
	if args["replyToMessageId"] != orig[0].MessageID || args["subject"] != "Re: Invoice 7" {
		t.Errorf("create_draft arguments: %v", args)
	}
	if to := strList(args["to"]); len(to) != 1 || to[0] != "books@client.example" {
		t.Errorf("reply goes to the original's Reply-To, got %v", to)
	}
	// Same process: the key is remembered.
	if d2, err := c.Draft(ctx, req); err != nil || d2.DraftID != d1.DraftID || len(f.created) != 1 {
		t.Fatalf("retry in process: %+v %v, %d drafts made", d2, err, len(f.created))
	}
	// Another process: no memory of the key, the draft is found by content.
	c2 := newMCPClient(t, f, srv)
	d3, err := c2.Draft(ctx, req)
	if err != nil || len(f.created) != 1 {
		t.Fatalf("retry in a new client: %v, %d drafts made", err, len(f.created))
	}
	if g1, _, _ := splitMCPDraftID(d1.DraftID); func() bool { g3, _, _ := splitMCPDraftID(d3.DraftID); return g1 != g3 }() {
		t.Errorf("retry found another draft: %q vs %q", d1.DraftID, d3.DraftID)
	}
	// With the lookup off a new process cannot tell, and makes a duplicate.
	c3 := newMCPClient(t, f, srv, WithDraftLookup(0))
	if _, err := c3.Draft(ctx, req); err != nil || len(f.created) != 2 {
		t.Fatalf("without lookup: %v, %d drafts made (a duplicate is the documented weaker behaviour)", err, len(f.created))
	}
	// Different content is a different draft.
	if _, err := c2.Draft(ctx, packet.DraftRequested{InReplyTo: orig[0].MessageID, BodyText: "Other text.", IdempotencyKey: "draft-2"}); err != nil || len(f.created) != 3 {
		t.Fatalf("different body: %v %d", err, len(f.created))
	}
	if len(f.outgoing("")) != 0 {
		t.Error("Draft sent something")
	}

	// A reply with no To needs the original's raw headers; when they cannot
	// be read the error says so instead of guessing the sender.
	f.rawFails = true
	_, err = c2.Draft(ctx, packet.DraftRequested{InReplyTo: orig[0].MessageID, BodyText: "x", IdempotencyKey: "draft-3"})
	if !errors.Is(err, ErrNotSupportedOverMCP) {
		t.Fatalf("reply without To when RAW fails: %v", err)
	}
	if _, err := c2.Draft(ctx, packet.DraftRequested{InReplyTo: orig[0].MessageID, To: []packet.Address{ada}, BodyText: "x", IdempotencyKey: "draft-3"}); err != nil {
		t.Errorf("explicit To needs no RAW: %v", err)
	}
}

func TestMCPSendRetryFindsTheSentMail(t *testing.T) {
	f, _, c := mcpSetup(t)
	ctx := context.Background()
	d, err := c.Draft(ctx, packet.DraftRequested{To: []packet.Address{ada}, Subject: "Offer", BodyText: "text", IdempotencyKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	ok := packet.Approval{By: "owner", At: time.Now()}
	first, err := c.Send(ctx, packet.DraftApproved{DraftID: d.DraftID, Approval: ok, IdempotencyKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	f.tick()
	again, err := c.Send(ctx, packet.DraftApproved{DraftID: d.DraftID, Approval: ok, IdempotencyKey: "s"})
	if err != nil || again.MessageID != first.MessageID {
		t.Fatalf("retry: %+v %v, want the first send %+v", again, err, first)
	}
	if n := len(f.outgoing("Offer")); n != 1 {
		t.Fatalf("sent %d times", n)
	}
	// A draft id that was never sent stays an error, and sends nothing.
	d2, _ := c.Draft(ctx, packet.DraftRequested{To: []packet.Address{ada}, Subject: "Never", BodyText: "t", IdempotencyKey: "k2"})
	g, meta, _ := splitMCPDraftID(d2.DraftID)
	f.mu.Lock()
	delete(f.msgs, f.drafts[g])
	delete(f.drafts, g)
	f.mu.Unlock()
	_, err = c.Send(ctx, packet.DraftApproved{DraftID: mcpDraftID(g, meta), Approval: ok, IdempotencyKey: "s2"})
	if !errors.Is(err, ErrToolFailed) || len(f.outgoing("Never")) != 0 {
		t.Fatalf("gone draft: %v", err)
	}
}

func TestMCPForwardIsDeduplicated(t *testing.T) {
	f, srv, c := mcpSetup(t)
	ctx := context.Background()
	f.deliver(mailtest.Incoming{From: ada, Subject: "Invoice 9", Body: "see below"})
	f.tick()
	m, _ := c.Recent(ctx, mail.RecentOptions{Folder: "Inbox", Limit: 1})
	req := packet.ForwardApproved{MessageID: m[0].MessageID, To: []packet.Address{{Address: "books@office.example"}}, Comment: "For the books", Approval: packet.Approval{By: "o", At: time.Now()}, IdempotencyKey: "f1"}
	if _, err := c.Forward(ctx, req); err != nil {
		t.Fatal(err)
	}
	if a := f.requests[len(f.requests)-1]; a.Name != "forward" || a.Args["forwardText"] != "For the books" {
		t.Errorf("last request %+v", a)
	}
	f.tick()
	// same process: key remembered; new process: found in Sent
	if _, err := c.Forward(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := newMCPClient(t, f, srv).Forward(ctx, req); err != nil {
		t.Fatal(err)
	}
	if n := len(f.outgoing("Invoice 9")); n != 1 {
		t.Fatalf("forwarded %d times", n)
	}
	// Past the lookback window, or with the lookup off, a new process can't
	// tell and sends again: the documented weaker behaviour.
	if _, err := newMCPClient(t, f, srv, WithForwardLookup(0)).Forward(ctx, req); err != nil {
		t.Fatal(err)
	}
	if n := len(f.outgoing("Invoice 9")); n != 2 {
		t.Fatalf("with the lookup off a new process should send again, sent %d", n)
	}
	if _, err := c.Forward(ctx, packet.ForwardApproved{MessageID: m[0].MessageID, To: req.To, IdempotencyKey: "f2"}); !errors.Is(err, connect.ErrNotApproved) {
		t.Errorf("no approval: %v", err)
	}
}

func TestMCPReadFieldsAndMissingHeaders(t *testing.T) {
	f, _, c := mcpSetup(t)
	ctx := context.Background()
	f.deliver(mailtest.Incoming{From: ada, ReplyTo: []packet.Address{{Address: "books@client.example"}}, Subject: "Hello", Body: "Hi there"})
	got, err := c.Recent(ctx, mail.RecentOptions{Folder: "Inbox", Limit: 1, IncludeBody: true, MaxBodyChars: 100})
	if err != nil || len(got) != 1 {
		t.Fatalf("%v %v", err, got)
	}
	m := got[0]
	if m.From != ada || m.BodyText != "Hi there" || m.Snippet != "snip & more" || m.IsRead || m.Folder != "Inbox" {
		t.Errorf("%+v", m)
	}
	if m.InternetMessageID != "" || len(m.ReplyTo) != 0 {
		t.Errorf("MCP reads carry no Message-ID or Reply-To, got %q %v", m.InternetMessageID, m.ReplyTo)
	}
}

func TestMCPRetriesAndAuth(t *testing.T) {
	f, srv, c := mcpSetup(t)
	f.throttle = 2
	if _, err := c.Recent(context.Background(), mail.RecentOptions{Folder: "Inbox", Limit: 1}); err != nil {
		t.Fatalf("throttled requests are retried: %v", err)
	}
	f.throttle = 5
	_, err := c.Recent(context.Background(), mail.RecentOptions{Folder: "Inbox", Limit: 1})
	var me *MCPError
	if !errors.As(err, &me) || !me.RateLimited() {
		t.Fatalf("exhausted retries: %v", err)
	}
	f.throttle = 0
	f.httpStatus = 401
	_, err = c.Recent(context.Background(), mail.RecentOptions{Folder: "Inbox", Limit: 1})
	if !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Fatalf("401: %v", err)
	}
	if strings.Contains(err.Error(), "tok") && strings.Contains(err.Error(), "Bearer") {
		t.Errorf("error leaks the token: %v", err)
	}
	if _, err := NewMCP(connect.Account{Provider: connect.Google}); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("no token: %v", err)
	}
	if _, err := NewMCP(connect.Account{Provider: connect.Microsoft365, AccessToken: "x"}); err == nil {
		t.Error("wrong provider accepted")
	}
	_ = srv
}

func TestMCPServerSentEvents(t *testing.T) {
	f, _, c := mcpSetup(t)
	f.sseReply = true
	if _, err := c.Recent(context.Background(), mail.RecentOptions{Folder: "Inbox", Limit: 1}); err != nil {
		t.Fatalf("text/event-stream reply: %v", err)
	}
}

func TestMCPAddressShapes(t *testing.T) {
	var m mcpMessage
	in := `{"id":"m1","sender":"Ada <a@x.example>","toRecipients":[{"name":"B","email":"b@x.example"},"c@x.example"],"ccRecipients":{"address":"d@x.example"},"internalDate":1700000000000}`
	if err := json.Unmarshal([]byte(in), &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Sender) != 1 || m.Sender[0].Address != "a@x.example" || len(m.To) != 2 || m.To[0].Name != "B" || m.To[1].Address != "c@x.example" || len(m.Cc) != 1 {
		t.Errorf("%+v", m)
	}
	if got := m.received(); got.Unix() != 1700000000 {
		t.Errorf("received %v", got)
	}
}

// The REST client stays the default: opting in is explicit and nothing about
// the "google" registration changes.
func TestMCPIsOptIn(t *testing.T) {
	mb, err := mail.Open(context.Background(), connect.Account{Provider: connect.Google, AccessToken: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := mb.(*Client); !ok {
		t.Fatalf("mail.Open(google) gave %T, want the REST *Client", mb)
	}
	opened, err := MCPOpener()(context.Background(), connect.Account{Provider: connect.Google, AccessToken: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := opened.(*MCPClient); !ok {
		t.Fatalf("MCPOpener gave %T", opened)
	}
	c, _ := NewMCP(connect.Account{Provider: connect.Google, AccessToken: "tok"})
	if c.endpoint != DefaultMCPURL {
		t.Errorf("endpoint %q", c.endpoint)
	}
}
