package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/calendar"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/packet"
)

// ------------------------------------------------------------------ fakes

const fakeProvider = "fake-provider"

type fakeCreds struct {
	accountCalls int
	invalid      []string
	err          error
}

func (f *fakeCreds) Account(_ context.Context, id string) (connect.Account, error) {
	f.accountCalls++
	if f.err != nil {
		return connect.Account{}, f.err
	}
	return connect.Account{ProfileID: id, Provider: fakeProvider, Address: "me@example.com", AccessToken: "tok"}, nil
}

func (f *fakeCreds) Invalid(_ context.Context, id string, _ error) error {
	f.invalid = append(f.invalid, id)
	return nil
}

type fakeCursors struct{ cur string }

func (f *fakeCursors) Get(context.Context, string, string) (string, error) { return f.cur, nil }

// fakeBox records what the handlers asked for and returns canned answers.
type fakeBox struct {
	err      error
	newCur   string
	newOpt   mail.NewOptions
	recent   mail.RecentOptions
	thread   mail.ThreadOptions
	draft    packet.DraftRequested
	label    packet.MailChangeRequested
	create   bool
	sent     packet.DraftApproved
	sendHits int
	event    packet.EventApproved
	calID    string
	creates  int
}

var box = &fakeBox{}

func (b *fakeBox) New(_ context.Context, cur string, o mail.NewOptions) ([]packet.EmailReceived, string, error) {
	b.newCur, b.newOpt = cur, o
	if b.err != nil {
		return nil, "", b.err
	}
	return []packet.EmailReceived{{MessageID: "m1", ThreadID: "t1", Subject: "Hi", From: packet.Address{Address: "a@example.com"}}}, "cur-next", nil
}
func (b *fakeBox) Recent(_ context.Context, o mail.RecentOptions) ([]packet.EmailReceived, error) {
	b.recent = o
	return []packet.EmailReceived{{MessageID: "m2", ThreadID: "t2", Subject: "Newest", From: packet.Address{Address: "a@example.com"}}}, b.err
}
func (b *fakeBox) Thread(_ context.Context, id string, o mail.ThreadOptions) (packet.MailThread, error) {
	b.thread = o
	return packet.MailThread{ThreadID: "t-" + id, Messages: []packet.ThreadMessage{}}, b.err
}
func (b *fakeBox) Label(_ context.Context, r packet.MailChangeRequested, c bool) (packet.MailChanged, error) {
	b.label, b.create = r, c
	return packet.MailChanged{MessageID: r.MessageID, Change: "labelled", Label: r.Label}, b.err
}
func (b *fakeBox) Move(_ context.Context, r packet.MailChangeRequested, c bool) (packet.MailChanged, error) {
	b.label, b.create = r, c
	return packet.MailChanged{MessageID: r.MessageID, Change: "moved", Folder: r.Folder}, b.err
}
func (b *fakeBox) Draft(_ context.Context, r packet.DraftRequested) (packet.DraftSaved, error) {
	b.draft = r
	if b.err != nil {
		return packet.DraftSaved{}, b.err
	}
	return packet.DraftSaved{DraftID: "d1", ThreadID: "t1"}, nil
}
func (b *fakeBox) Send(_ context.Context, r packet.DraftApproved) (packet.MailSent, error) {
	b.sent, b.sendHits = r, b.sendHits+1
	return packet.MailSent{MessageID: r.DraftID, SentAt: now}, b.err
}
func (b *fakeBox) Forward(_ context.Context, r packet.ForwardApproved) (packet.MailSent, error) {
	b.sendHits++
	return packet.MailSent{MessageID: "fw", SentAt: now}, b.err
}
func (b *fakeBox) FreeBusy(_ context.Context, r packet.TimeRange) (packet.BusySlots, error) {
	return packet.BusySlots{Start: r.Start, End: r.End, Busy: []packet.BusySlot{}}, b.err
}
func (b *fakeBox) CreateEvent(_ context.Context, id string, r packet.EventApproved) (packet.EventCreated, error) {
	b.event, b.calID, b.creates = r, id, b.creates+1
	return packet.EventCreated{EventID: "e1", Start: r.Start, End: r.End}, b.err
}
func (b *fakeBox) Respond(_ context.Context, r packet.EventResponseApproved) (packet.EventResponded, error) {
	b.sendHits++
	return packet.EventResponded{EventID: r.EventID, Response: r.Response, SentAt: now}, b.err
}

func init() {
	mail.Register(fakeProvider, func(context.Context, connect.Account) (mail.Mailbox, error) { return box, nil })
	calendar.Register(fakeProvider, func(context.Context, connect.Account) (calendar.Calendar, error) { return box, nil })
}

var (
	now = time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	ctx = context.Background()
)

func setup(t *testing.T) (*fakeCreds, map[string]Handler) {
	t.Helper()
	*box = fakeBox{}
	creds := &fakeCreds{}
	return creds, New(Deps{Credentials: creds, Cursors: &fakeCursors{cur: "cur-1"}})
}

func initH(t *testing.T, h Handler, s node.Settings) Handler {
	t.Helper()
	if s == nil {
		s = node.Settings{}
	}
	if _, ok := s["account"]; !ok {
		s["account"] = "prof_1"
	}
	if err := h.Init(s); err != nil {
		t.Fatalf("%s Init: %v", h.NodeID(), err)
	}
	return h
}

func asMap(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m
}

func code(err error) node.ErrorCode {
	var ne *node.NodeError
	if node.AsNodeError(err, &ne) {
		return ne.Code
	}
	return ""
}

// -------------------------------------------------- manifests ↔ handlers

type manifest struct {
	ID      string `json:"id"`
	Runtime struct {
		Handler string `json:"handler"`
	} `json:"runtime"`
	Inputs, Outputs []struct {
		Name string `json:"name"`
	}
	SettingsSchema struct {
		Properties map[string]struct {
			Type    string   `json:"type"`
			Default any      `json:"default"`
			Minimum *float64 `json:"minimum"`
			Maximum *float64 `json:"maximum"`
		} `json:"properties"`
		Required []string `json:"required"`
	} `json:"settingsSchema"`
}

func manifests(t *testing.T) []manifest {
	t.Helper()
	files, _ := filepath.Glob("*.flowdsl-node.json")
	if len(files) == 0 {
		t.Fatal("no manifests found next to the handlers")
	}
	var out []manifest
	for _, f := range files {
		var m manifest
		raw, _ := os.ReadFile(f)
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		out = append(out, m)
	}
	return out
}

func TestEveryManifestHasItsHandler(t *testing.T) {
	_, hs := setup(t)
	ms := manifests(t)
	for _, m := range ms {
		h, ok := hs[m.ID]
		if !ok {
			t.Errorf("%s: no handler", m.ID)
			continue
		}
		want := "github.com/flowdsl/integrations/nodes." + reflect.TypeOf(h).Elem().Name()
		if m.Runtime.Handler != want {
			t.Errorf("%s: runtime.handler = %s, handler type is %s", m.ID, m.Runtime.Handler, want)
		}
	}
	if len(hs) != len(ms) {
		t.Errorf("%d handlers for %d manifests", len(hs), len(ms))
	}
}

func TestInitNeedsAccountAndKeepsManifestBounds(t *testing.T) {
	_, hs := setup(t)
	for _, m := range manifests(t) {
		h := hs[m.ID]
		if err := h.Init(node.Settings{}); code(err) != node.ErrCodeValidation {
			t.Errorf("%s: Init without account: %v", m.ID, err)
		}
		for name, p := range m.SettingsSchema.Properties {
			if p.Type != "integer" || p.Minimum == nil || p.Maximum == nil {
				continue
			}
			// Other required settings get a value that fits their pattern
			// (the Sheets nodes' spreadsheet and sheet).
			with := func(k string, v any) node.Settings {
				s := node.Settings{"account": "p", k: v}
				for _, r := range m.SettingsSchema.Required {
					if _, set := s[r]; !set {
						s[r] = "x1234567890"
					}
				}
				return s
			}
			for _, v := range []float64{*p.Minimum - 1, *p.Maximum + 1} {
				if err := h.Init(with(name, v)); err == nil {
					t.Errorf("%s: %s=%v accepted, manifest allows %v–%v", m.ID, name, v, *p.Minimum, *p.Maximum)
				}
			}
			if err := h.Init(with(name, p.Default)); err != nil {
				t.Errorf("%s: %s=default %v rejected: %v", m.ID, name, p.Default, err)
			}
		}
	}
}

func TestDefaultsMatchManifests(t *testing.T) {
	_, hs := setup(t)
	def := map[string]map[string]any{}
	for _, m := range manifests(t) {
		def[m.ID] = map[string]any{}
		for k, p := range m.SettingsSchema.Properties {
			def[m.ID][k] = p.Default
		}
	}
	mn := initH(t, hs["flowdsl/mail-new"], nil).(*MailNew)
	d := def["flowdsl/mail-new"]
	if mn.opt.Folder != d["folder"] || mn.opt.IncludeBody != d["includeBody"] || float64(mn.opt.MaxBodyChars) != d["maxBodyChars"] || mn.every.Seconds() != d["pollIntervalSec"] {
		t.Errorf("mail-new defaults %+v every=%v, manifest %v", mn.opt, mn.every, d)
	}
	gt := initH(t, hs["flowdsl/mail-get-thread"], nil).(*MailGetThread)
	d = def["flowdsl/mail-get-thread"]
	if float64(gt.opt.MaxMessages) != d["maxMessages"] || float64(gt.opt.MaxBodyChars) != d["maxBodyChars"] {
		t.Errorf("mail-get-thread defaults %+v, manifest %v", gt.opt, d)
	}
	lr := initH(t, hs["flowdsl/mail-list-recent"], nil).(*MailListRecent)
	d = def["flowdsl/mail-list-recent"]
	if lr.opt.Folder != d["folder"] || float64(lr.opt.Limit) != d["limit"] || lr.opt.IncludeBody != d["includeBody"] || float64(lr.opt.MaxBodyChars) != d["maxBodyChars"] {
		t.Errorf("mail-list-recent defaults %+v, manifest %v", lr.opt, d)
	}
	if l := initH(t, hs["flowdsl/mail-label"], nil).(*MailLabel); l.createIfMissing != def["flowdsl/mail-label"]["createIfMissing"] {
		t.Errorf("mail-label createIfMissing = %v", l.createIfMissing)
	}
	if m := initH(t, hs["flowdsl/mail-move"], nil).(*MailMove); m.createIfMissing != def["flowdsl/mail-move"]["createIfMissing"] {
		t.Errorf("mail-move createIfMissing = %v", m.createIfMissing)
	}
}

// ------------------------------------------------------------- behaviour

func TestMailNewPollsFromStoredCursorAndIsNotAPacketNode(t *testing.T) {
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/mail-new"], node.Settings{"folder": "Clients", "includeBody": false}).(*MailNew)
	msgs, next, err := h.Poll(ctx)
	if err != nil || len(msgs) != 1 || next != "cur-next" {
		t.Fatalf("Poll = %v %q %v", msgs, next, err)
	}
	if box.newCur != "cur-1" || box.newOpt.Folder != "Clients" || box.newOpt.IncludeBody {
		t.Errorf("provider got cursor %q opts %+v", box.newCur, box.newOpt)
	}
	if _, err := h.Handle(ctx, node.NewMockInput("x", nil)); err == nil {
		t.Error("Handle on a source should fail")
	}
}

func TestDraftDecodesPacketAndEmitsDraftSaved(t *testing.T) {
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/mail-draft"], nil)
	in := asMap(t, packet.DraftRequested{InReplyTo: "m1", To: []packet.Address{{Address: "anna@example.com"}}, Subject: "Re: Termin", BodyText: "Danke!", Language: "de", IdempotencyKey: "i:m1:draft"})
	out, err := h.Handle(ctx, node.NewMockInput("DraftRequested", in))
	if err != nil {
		t.Fatal(err)
	}
	if box.draft.Language != "de" || box.draft.InReplyTo != "m1" || box.draft.To[0].Address != "anna@example.com" {
		t.Errorf("provider got %+v", box.draft)
	}
	p := out.Packet("DraftSaved")
	if p == nil || p.GetStringOr("draftId", "") != "d1" {
		t.Fatalf("output %v", out.Packets())
	}
}

func TestDraftReplyMayLeaveRecipientsToTheProvider(t *testing.T) {
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/mail-draft"], nil)
	reply := map[string]any{"inReplyTo": "m1", "bodyText": "Danke!", "idempotencyKey": "i:m1:draft"}
	if _, err := h.Handle(ctx, node.NewMockInput("DraftRequested", reply)); err != nil {
		t.Fatalf("a reply without to or subject: %v", err)
	}
	if len(box.draft.To) != 0 || box.draft.Subject != "" || box.draft.InReplyTo != "m1" {
		t.Errorf("provider got %+v, want to and subject left to it", box.draft)
	}
	for name, in := range map[string]map[string]any{
		"a new message without to":      {"subject": "Hi", "bodyText": "x", "idempotencyKey": "i:new:draft"},
		"a new message without subject": {"to": []any{map[string]any{"address": "anna@example.com"}}, "bodyText": "x", "idempotencyKey": "i:new:draft"},
	} {
		if _, err := h.Handle(ctx, node.NewMockInput("DraftRequested", in)); code(err) != node.ErrCodeValidation {
			t.Errorf("%s: err %v, want a validation error", name, err)
		}
	}
	box.err = fmt.Errorf("provider: %w", mail.ErrNoReplyRecipient)
	if _, err := h.Handle(ctx, node.NewMockInput("DraftRequested", reply)); code(err) != node.ErrCodeValidation {
		t.Errorf("no one to reply to: err %v, want a validation error", err)
	}
}

func TestListRecentUsesSettingsAndPacketOverrides(t *testing.T) {
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/mail-list-recent"], node.Settings{"folder": "Clients", "limit": 5})
	out, err := h.Handle(ctx, node.NewMockInput("RecentMailRequested", map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if box.recent.Folder != "Clients" || box.recent.Limit != 5 {
		t.Errorf("provider got %+v", box.recent)
	}
	p := out.Packet("RecentMail")
	if p == nil || p.GetStringOr("folder", "") != "Clients" {
		t.Fatalf("output %v", out.Packets())
	}
	if _, err := h.Handle(ctx, node.NewMockInput("RecentMailRequested", map[string]any{"limit": 20, "folder": "Inbox"})); err != nil {
		t.Fatal(err)
	}
	if box.recent.Folder != "Inbox" || box.recent.Limit != 20 {
		t.Errorf("packet overrides: provider got %+v", box.recent)
	}
	if _, err := h.Handle(ctx, node.NewMockInput("RecentMailRequested", map[string]any{"limit": 51})); code(err) != node.ErrCodeValidation {
		t.Errorf("limit 51: %v", err)
	}
}

func TestUnknownOrMissingFieldsAreValidationErrors(t *testing.T) {
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/mail-draft"], nil)
	// Go matches JSON names case-insensitively, so a wrong-case name still fills its field;
	// a field the packet doesn't have at all must be rejected.
	typo := map[string]any{"to": []any{map[string]any{"address": "a@example.com"}}, "subject": "s", "body": "x", "idempotencyKey": "k1234567"}
	if _, err := h.Handle(ctx, node.NewMockInput("DraftRequested", typo)); code(err) != node.ErrCodeValidation {
		t.Errorf("typo field: %v", err)
	}
	if _, err := h.Handle(ctx, node.NewMockInput("SomethingElse", typo)); code(err) != node.ErrCodeInputMissing {
		t.Errorf("wrong port: %v", err)
	}
	noKey := map[string]any{"to": []any{map[string]any{"address": "a@example.com"}}, "subject": "s", "bodyText": "x"}
	if _, err := h.Handle(ctx, node.NewMockInput("DraftRequested", noKey)); code(err) != node.ErrCodeValidation {
		t.Errorf("missing idempotencyKey: %v", err)
	}
}

func TestSendsWithoutApprovalNeverReachTheAccount(t *testing.T) {
	creds, hs := setup(t)
	cases := map[string]struct {
		port string
		data any
	}{
		"flowdsl/mail-send":        {"DraftApproved", packet.DraftApproved{DraftID: "d1", IdempotencyKey: "k1234567"}},
		"flowdsl/mail-forward":     {"ForwardApproved", packet.ForwardApproved{MessageID: "m1", To: []packet.Address{{Address: "x@example.com"}}, IdempotencyKey: "k1234567"}},
		"flowdsl/calendar-respond": {"EventResponseApproved", packet.EventResponseApproved{EventID: "e1", Response: "accept", IdempotencyKey: "k1234567"}},
	}
	for id, c := range cases {
		h := initH(t, hs[id], nil)
		if _, err := h.Handle(ctx, node.NewMockInput(c.port, asMap(t, c.data))); code(err) != node.ErrCodePermanent {
			t.Errorf("%s without approval: %v", id, err)
		}
	}
	if creds.accountCalls != 0 || box.sendHits != 0 {
		t.Errorf("credentials resolved %d times, provider sends %d: want 0 and 0", creds.accountCalls, box.sendHits)
	}
	h := initH(t, hs["flowdsl/mail-send"], nil)
	ok := packet.DraftApproved{DraftID: "d1", Approval: packet.Approval{By: "user_1", At: now}, IdempotencyKey: "k1234567"}
	if _, err := h.Handle(ctx, node.NewMockInput("DraftApproved", asMap(t, ok))); err != nil || box.sendHits != 1 {
		t.Errorf("approved send: err=%v sends=%d", err, box.sendHits)
	}
}

func TestLabelMoveAndCalendarPassSettingsThrough(t *testing.T) {
	_, hs := setup(t)
	req := asMap(t, packet.MailChangeRequested{MessageID: "m1", Folder: "Receipts", IdempotencyKey: "k1234567"})
	h := initH(t, hs["flowdsl/mail-move"], node.Settings{"createIfMissing": true})
	if out, err := h.Handle(ctx, node.NewMockInput("MailChangeRequested", req)); err != nil || out.Packet("MailChanged").GetStringOr("change", "") != "moved" || !box.create {
		t.Errorf("move: %v %v create=%v", out.Packets(), err, box.create)
	}
	if _, err := initH(t, hs["flowdsl/mail-label"], nil).Handle(ctx, node.NewMockInput("MailChangeRequested", req)); code(err) != node.ErrCodeValidation {
		t.Errorf("label without a label: %v", err)
	}
	ev := asMap(t, packet.EventApproved{Title: "Call", Start: now, End: now.Add(time.Hour), Approval: packet.Approval{By: "owner", At: now}, IdempotencyKey: "k1234567"})
	ch := initH(t, hs["flowdsl/calendar-create-event"], node.Settings{"calendarId": "work"})
	if _, err := ch.Handle(ctx, node.NewMockInput("EventApproved", ev)); err != nil || box.calID != "work" {
		t.Errorf("create event: %v calendar=%q", err, box.calID)
	}
	bad := asMap(t, packet.TimeRange{Start: now, End: now})
	if _, err := initH(t, hs["flowdsl/calendar-freebusy"], nil).Handle(ctx, node.NewMockInput("TimeRange", bad)); code(err) != node.ErrCodeValidation {
		t.Errorf("empty range: %v", err)
	}
}

func TestReconnectIsReportedToTheHost(t *testing.T) {
	creds, hs := setup(t)
	box.err = connect.ErrNeedsReconnect
	h := initH(t, hs["flowdsl/mail-get-thread"], node.Settings{"account": "prof_9"})
	_, err := h.Handle(ctx, node.NewMockInput("EmailReceived", asMap(t, packet.EmailReceived{MessageID: "m1", ThreadID: "t", Subject: "s", From: packet.Address{Address: "a@example.com"}, ReceivedAt: now})))
	if code(err) != node.ErrCodePermanent || len(creds.invalid) != 1 || creds.invalid[0] != "prof_9" {
		t.Fatalf("err=%v invalid=%v", err, creds.invalid)
	}
}

type provErr struct{ temp, rate bool }

func (e provErr) Error() string     { return "provider error" }
func (e provErr) Temporary() bool   { return e.temp }
func (e provErr) RateLimited() bool { return e.rate }

func TestClassify(t *testing.T) {
	d := Deps{Credentials: &fakeCreds{}}
	refused := &net.OpError{Op: "dial", Err: errors.New("connection refused")}
	cases := []struct {
		err  error
		want node.ErrorCode
	}{
		{provErr{temp: true, rate: true}, node.ErrCodeRateLimited},
		{provErr{temp: true}, node.ErrCodeTemporary},
		{provErr{}, node.ErrCodePermanent},
		{refused, node.ErrCodeTemporary},
		{context.DeadlineExceeded, node.ErrCodeTimeout},
		{connect.ErrNotApproved, node.ErrCodePermanent},
		{&calendar.InvalidError{Reason: "x"}, node.ErrCodeValidation},
		{&calendar.NotOwnedError{CalendarID: "team", Role: "reader"}, node.ErrCodeValidation},
		{errors.New("bug"), node.ErrCodePermanent},
	}
	for _, c := range cases {
		if got := code(classify(ctx, d, "p", c.err)); got != c.want {
			t.Errorf("%v → %s, want %s", c.err, got, c.want)
		}
	}
}

func TestErrorsDoNotLeakTheToken(t *testing.T) {
	_, hs := setup(t)
	box.err = errors.New("boom")
	h := initH(t, hs["flowdsl/mail-draft"], nil)
	_, err := h.Handle(ctx, node.NewMockInput("DraftRequested", asMap(t, packet.DraftRequested{To: []packet.Address{{Address: "a@example.com"}}, Subject: "s", BodyText: "b", IdempotencyKey: "k1234567"})))
	if err == nil || strings.Contains(err.Error(), "tok") {
		t.Fatalf("err = %v", err)
	}
}

func TestCreateEventNeedsApprovalAndAValidEvent(t *testing.T) {
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/calendar-create-event"], nil)
	ok := packet.Approval{By: "owner", At: now}
	warsawMidnight := time.Date(2026, 12, 20, 0, 0, 0, 0, mustZone(t, "Europe/Warsaw"))
	cases := []struct {
		name string
		ev   packet.EventApproved
		want node.ErrorCode
	}{
		{"no approval", packet.EventApproved{Title: "Call", Start: now, End: now.Add(time.Hour), IdempotencyKey: "k1234567"}, node.ErrCodePermanent},
		{"no title", packet.EventApproved{Title: " ", Start: now, End: now.Add(time.Hour), Approval: ok, IdempotencyKey: "k1234567"}, node.ErrCodeValidation},
		{"end before start", packet.EventApproved{Title: "Call", Start: now, End: now, Approval: ok, IdempotencyKey: "k1234567"}, node.ErrCodeValidation},
		{"unknown zone", packet.EventApproved{Title: "Call", Start: now, End: now.Add(time.Hour), TimeZone: "Mars/Olympus", Approval: ok, IdempotencyKey: "k1234567"}, node.ErrCodeValidation},
		{"all day without zone", packet.EventApproved{Title: "Due", Start: warsawMidnight, End: warsawMidnight.AddDate(0, 0, 1), AllDay: true, Approval: ok, IdempotencyKey: "k1234567"}, node.ErrCodeValidation},
		{"all day not at midnight", packet.EventApproved{Title: "Due", Start: warsawMidnight.Add(time.Hour), End: warsawMidnight.AddDate(0, 0, 1), AllDay: true, TimeZone: "Europe/Warsaw", Approval: ok, IdempotencyKey: "k1234567"}, node.ErrCodeValidation},
		{"bad attendee", packet.EventApproved{Title: "Call", Start: now, End: now.Add(time.Hour), Attendees: []packet.Address{{Address: "not an address"}}, Approval: ok, IdempotencyKey: "k1234567"}, node.ErrCodeValidation},
	}
	for _, c := range cases {
		_, err := h.Handle(ctx, node.NewMockInput("EventApproved", asMap(t, c.ev)))
		if code(err) != c.want {
			t.Errorf("%s: %v, want %s", c.name, err, c.want)
		}
	}
	if box.creates != 0 {
		t.Fatalf("a refused event reached the calendar %d times", box.creates)
	}
	day := packet.EventApproved{Title: "Due", Start: warsawMidnight, End: warsawMidnight.AddDate(0, 0, 1), AllDay: true, TimeZone: "Europe/Warsaw", Approval: ok, IdempotencyKey: "k1234567"}
	if _, err := h.Handle(ctx, node.NewMockInput("EventApproved", asMap(t, day))); err != nil || box.creates != 1 || !box.event.AllDay {
		t.Fatalf("all-day event: %v creates=%d", err, box.creates)
	}
	// The proposal packet (no approval field) does not decode as EventApproved
	// once it carries anything the approved packet doesn't know.
	if _, err := h.Handle(ctx, node.NewMockInput("EventApproved", map[string]any{"title": "x", "sendInvites": true})); code(err) != node.ErrCodeValidation {
		t.Errorf("unknown field: %v", err)
	}
}

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	l, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return l
}
