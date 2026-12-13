// Package mailtest is the conformance suite every mail provider must pass.
// Each provider runs the same tests against its own fake or throwaway
// server:
//
//	func TestConformance(t *testing.T) {
//		mailtest.Run(t, mailtest.Harness{Provider: connect.Google, Open: ..., Deliver: ..., Sent: ...})
//	}
//
// The suite checks the rules the nodes rely on, whatever the provider:
// mail-new starts from now and never repeats a message once its cursor is
// committed, writes are idempotent per key, nothing is sent without the
// owner's approval, and a retried send or forward goes out once.
//
// It tests only the capabilities connect.Providers says the provider offers,
// so a provider can't claim a capability it doesn't pass.
package mailtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/packet"
)

// Incoming is a message the harness puts in the owner's inbox, as if it had
// just arrived.
type Incoming struct {
	From    packet.Address
	Subject string
	Body    string
	// InReplyTo is the internetMessageId of a message the suite got from
	// New: the new message is a reply in that thread.
	InReplyTo string
	// ReplyTo, when set, is the message's Reply-To header. The suite uses
	// only addresses the harness's Sent can see.
	ReplyTo []packet.Address
}

// Outgoing is a message the provider sent out.
type Outgoing struct {
	To      []string
	Subject string
}

// Harness connects the suite to one provider.
type Harness struct {
	// Provider is the connect provider name. Its connect.Providers entry
	// says which capabilities to test.
	Provider string
	// Owner is the mailbox owner's address.
	Owner string
	// Open returns a Mailbox for the owner.
	Open func(t *testing.T) mail.Mailbox
	// Deliver puts a new message in the owner's inbox.
	Deliver func(t *testing.T, in Incoming)
	// Sent returns every message the provider has sent so far whose
	// subject contains subject (a forward's subject gets a prefix).
	Sent func(t *testing.T, subject string) []Outgoing
	// Tick, when set, lets time pass between steps, for fakes with a
	// clock. Real servers leave it nil.
	Tick func()
}

func (h Harness) tick() {
	if h.Tick != nil {
		h.Tick()
	}
}

// Run runs the suite.
func Run(t *testing.T, h Harness) {
	t.Helper()
	info, ok := connect.Providers[h.Provider]
	if !ok {
		t.Fatalf("provider %q is not in connect.Providers", h.Provider)
	}
	offers := map[string]bool{}
	for _, c := range info.Offers[connect.KindMail] {
		offers[c] = true
	}
	if len(offers) == 0 {
		t.Fatalf("provider %q offers no mail capabilities", h.Provider)
	}
	if h.Open == nil || h.Deliver == nil || h.Sent == nil || h.Owner == "" {
		t.Fatal("mailtest: Harness needs Owner, Open, Deliver and Sent")
	}
	need := func(t *testing.T, caps ...string) {
		t.Helper()
		for _, c := range caps {
			if !offers[c] {
				t.Skipf("%s does not offer %q", h.Provider, c)
			}
		}
	}
	t.Run("NewStartsFromNowAndNeverRepeats", func(t *testing.T) { need(t, connect.CapRead); testNew(t, h) })
	t.Run("RecentIsNewestFirstAndMovesNothing", func(t *testing.T) { need(t, connect.CapRead); testRecent(t, h) })
	t.Run("ListKeepsTheWindowTheOrderAndTheExclusions", func(t *testing.T) { need(t, connect.CapRead, connect.CapLabel); testList(t, h) })
	t.Run("ThreadHasTheConversation", func(t *testing.T) { need(t, connect.CapRead); testThread(t, h) })
	t.Run("LabelIsIdempotent", func(t *testing.T) { need(t, connect.CapRead, connect.CapLabel); testLabel(t, h) })
	t.Run("MoveIsIdempotent", func(t *testing.T) { need(t, connect.CapRead, connect.CapMove); testMove(t, h) })
	t.Run("DraftIsIdempotent", func(t *testing.T) { need(t, connect.CapRead, connect.CapDraft); testDraft(t, h) })
	t.Run("ReplyDraftGoesToReplyToElseSender", func(t *testing.T) { need(t, connect.CapRead, connect.CapDraft, connect.CapSend); testReplyDraft(t, h) })
	t.Run("SendNeedsApprovalAndSendsOnce", func(t *testing.T) { need(t, connect.CapDraft, connect.CapSend); testSend(t, h) })
	t.Run("ForwardNeedsApprovalAndSendsOnce", func(t *testing.T) { need(t, connect.CapRead, connect.CapSend); testForward(t, h) })
	t.Run("UnknownMessageIsAnError", func(t *testing.T) { need(t, connect.CapLabel); testUnknown(t, h) })
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return c
}

// unique returns a subject no other test or earlier run uses.
func unique(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return prefix + " " + hex.EncodeToString(b)
}

func key(t *testing.T) string { return "idem-" + unique(t.Name())[len(t.Name())+1:] }

var sender = packet.Address{Name: "Ada Client", Address: "ada@client.example"}

// receive delivers the messages and returns them as New reports them,
// starting from a fresh cursor, matched by subject.
func receive(t *testing.T, h Harness, mb mail.Mailbox, ins ...Incoming) []packet.EmailReceived {
	t.Helper()
	_, cur, err := mb.New(ctx(t), "", mail.NewOptions{Folder: "Inbox", IncludeBody: true, MaxBodyChars: 2000})
	if err != nil {
		t.Fatalf("New from now: %v", err)
	}
	h.tick()
	for _, in := range ins {
		h.Deliver(t, in)
		h.tick()
	}
	got, _, err := mb.New(ctx(t), cur, mail.NewOptions{Folder: "Inbox", IncludeBody: true, MaxBodyChars: 2000})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var out []packet.EmailReceived
	for _, in := range ins {
		found := false
		for _, m := range got {
			if m.Subject == in.Subject {
				out = append(out, m)
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("New did not return %q (got %d messages)", in.Subject, len(got))
		}
	}
	return out
}

func testNew(t *testing.T, h Harness) {
	mb := h.Open(t)
	opt := mail.NewOptions{Folder: "Inbox", IncludeBody: true, MaxBodyChars: 2000}

	h.Deliver(t, Incoming{From: sender, Subject: unique("before connecting"), Body: "old"})
	h.tick()
	first, cur, err := mb.New(ctx(t), "", opt)
	if err != nil {
		t.Fatalf("New with an empty cursor: %v", err)
	}
	if len(first) != 0 {
		t.Fatalf("an empty cursor must start from now and return nothing, got %d messages", len(first))
	}
	if cur == "" {
		t.Fatal("an empty cursor must return a cursor")
	}
	h.tick()
	a, b := unique("first"), unique("second")
	h.Deliver(t, Incoming{From: sender, Subject: a, Body: "Hello from Ada.\nLine two."})
	h.tick()
	h.Deliver(t, Incoming{From: sender, Subject: b, Body: "Second body"})
	h.tick()

	got, next, err := mb.New(ctx(t), cur, opt)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if len(got) != 2 || got[0].Subject != a || got[1].Subject != b {
		t.Fatalf("want [%q %q] oldest first, got %v", a, b, subjects(got))
	}
	m := got[0]
	switch {
	case m.MessageID == "", m.ThreadID == "":
		t.Errorf("messageId and threadId are required: %+v", m)
	case !strings.EqualFold(m.From.Address, sender.Address):
		t.Errorf("from = %+v, want %s", m.From, sender.Address)
	case m.ReceivedAt.IsZero():
		t.Error("receivedAt is zero")
	case !strings.Contains(m.BodyText, "Hello from Ada."):
		t.Errorf("bodyText = %q, want the text body", m.BodyText)
	case m.InternetMessageID == "":
		t.Error("internetMessageId is empty")
	}
	if got[0].MessageID == got[1].MessageID {
		t.Error("two messages share a messageId")
	}

	again, _, err := mb.New(ctx(t), next, opt)
	if err != nil {
		t.Fatalf("New after the committed cursor: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("a committed cursor must not repeat messages, got %v", subjects(again))
	}
	// The host didn't commit (a crash): the old cursor re-delivers.
	redo, _, err := mb.New(ctx(t), cur, opt)
	if err != nil {
		t.Fatalf("New with the uncommitted cursor: %v", err)
	}
	if len(redo) != 2 || redo[0].MessageID != got[0].MessageID {
		t.Fatalf("an uncommitted cursor must re-deliver the same messages, got %v", subjects(redo))
	}

	if _, _, err := mb.New(ctx(t), "not a cursor", opt); err == nil {
		t.Error("a garbled cursor must be an error, not a silent restart")
	}
}

func testRecent(t *testing.T, h Harness) {
	mb := h.Open(t)
	opt := mail.NewOptions{Folder: "Inbox", IncludeBody: true, MaxBodyChars: 2000}
	_, cur, err := mb.New(ctx(t), "", opt)
	if err != nil {
		t.Fatalf("New from now: %v", err)
	}
	h.tick()
	s1, s2, s3 := unique("recent one"), unique("recent two"), unique("recent three")
	for _, s := range []string{s1, s2, s3} {
		h.Deliver(t, Incoming{From: sender, Subject: s, Body: "Body of " + s})
		h.tick()
	}
	got, err := mb.Recent(ctx(t), mail.RecentOptions{Folder: "Inbox", Limit: 2, IncludeBody: true, MaxBodyChars: 2000})
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(got) != 2 || got[0].Subject != s3 || got[1].Subject != s2 {
		t.Fatalf("Recent limit 2: want [%q %q] newest first, got %v", s3, s2, subjects(got))
	}
	if !strings.Contains(got[0].BodyText, "Body of "+s3) || got[0].MessageID == "" {
		t.Errorf("Recent must return full EmailReceived records, got %+v", got[0])
	}
	if got[0].IsRead {
		t.Errorf("a new message reads as read")
	}
	// Recent changed nothing: the cursor from before still sees all three,
	// and they are still unread.
	news, _, err := mb.New(ctx(t), cur, opt)
	if err != nil {
		t.Fatalf("New after Recent: %v", err)
	}
	if len(news) != 3 {
		t.Fatalf("Recent must not move the cursor: New returned %v", subjects(news))
	}
	for _, m := range news {
		if m.IsRead {
			t.Errorf("Recent marked %q read", m.Subject)
		}
	}
	none, err := mb.Recent(ctx(t), mail.RecentOptions{Folder: "Inbox", Limit: 1})
	if err != nil || len(none) != 1 || none[0].BodyText != "" {
		t.Errorf("Recent without body: %v %+v", err, none)
	}
}

func testList(t *testing.T, h Harness) {
	mb := h.Open(t)
	l, ok := mb.(mail.Lister)
	if !ok {
		t.Fatalf("%s's Mailbox does not implement mail.Lister (flowdsl/mail-list)", h.Provider)
	}
	h.tick()
	s1, s2, s3 := unique("list one"), unique("list two"), unique("list three")
	for _, s := range []string{s1, s2, s3} {
		h.Deliver(t, Incoming{From: sender, Subject: s, Body: "Body of " + s})
		h.tick()
	}
	recent, err := mb.Recent(ctx(t), mail.RecentOptions{Folder: "Inbox", Limit: 3})
	if err != nil || len(recent) != 3 || recent[2].Subject != s1 || recent[0].Subject != s3 {
		t.Fatalf("Recent: %v %v", err, subjects(recent))
	}
	first, last := recent[2], recent[0]
	ours := func(msgs []packet.EmailReceived) []string {
		var out []string
		for _, m := range msgs {
			if m.Subject == s1 || m.Subject == s2 || m.Subject == s3 {
				out = append(out, m.Subject)
			}
		}
		return out
	}
	win := mail.ListOptions{Folder: "Inbox", After: first.ReceivedAt, Before: last.ReceivedAt.Add(time.Second), Limit: 50, IncludeBody: true, MaxBodyChars: 2000}
	got, _, err := l.List(ctx(t), win)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if o := ours(got); strings.Join(o, "|") != strings.Join([]string{s1, s2, s3}, "|") {
		t.Fatalf("List oldest first: want [%s %s %s], got %v", s1, s2, s3, o)
	}
	for _, m := range got {
		if m.Subject == s2 && (!strings.Contains(m.BodyText, "Body of "+s2) || m.MessageID == "" || m.IsRead) {
			t.Errorf("List must return full, unread EmailReceived records, got %+v", m)
		}
	}
	newest := win
	newest.NewestFirst = true
	got, _, err = l.List(ctx(t), newest)
	if o := ours(got); err != nil || strings.Join(o, "|") != strings.Join([]string{s3, s2, s1}, "|") {
		t.Fatalf("List newest first: want [%s %s %s], got %v %v", s3, s2, s1, err, o)
	}
	one := win
	one.Limit = 1
	full, _, err := l.List(ctx(t), win)
	if err != nil || len(full) < 3 {
		t.Fatalf("List: %v %v", err, subjects(full))
	}
	got, more, err := l.List(ctx(t), one)
	if err != nil || len(got) != 1 || got[0].MessageID != full[0].MessageID || !more {
		t.Fatalf("List limit 1: want the window's oldest [%s] and more, got %v %v more=%v", full[0].Subject, err, subjects(got), more)
	}
	// Bounds: after is inclusive, before exclusive (some servers keep only
	// seconds, so the three may share one).
	before := win
	before.Before = first.ReceivedAt
	got, _, err = l.List(ctx(t), before)
	if o := ours(got); err != nil || len(o) != 0 {
		t.Fatalf("List before the first: want none of ours (before is exclusive), got %v %v", err, o)
	}
	after := win
	after.After = last.ReceivedAt
	got, _, err = l.List(ctx(t), after)
	if o := ours(got); err != nil || len(o) == 0 || o[len(o)-1] != s3 {
		t.Fatalf("List from the last: want %s in it (after is inclusive), got %v %v", s3, err, o)
	}
	tag := unique("Kept")
	if _, err := mb.Label(ctx(t), packet.MailChangeRequested{MessageID: first.MessageID, Label: tag, IdempotencyKey: key(t)}, true); err != nil {
		t.Fatalf("Label: %v", err)
	}
	excl := win
	excl.ExcludeLabels = []string{tag, unique("No such label")}
	got, _, err = l.List(ctx(t), excl)
	if o := ours(got); err != nil || strings.Join(o, "|") != strings.Join([]string{s2, s3}, "|") {
		t.Fatalf("List excluding a label: want [%s %s], got %v %v", s2, s3, err, o)
	}
	// Listing changed nothing: still unread.
	again, err := mb.Recent(ctx(t), mail.RecentOptions{Folder: "Inbox", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range again {
		if m.IsRead {
			t.Errorf("List marked %q read", m.Subject)
		}
	}
}

func testThread(t *testing.T, h Harness) {
	mb := h.Open(t)
	s := unique("thread")
	first := receive(t, h, mb, Incoming{From: sender, Subject: s, Body: "First message"})[0]
	reply := receive(t, h, mb, Incoming{From: sender, Subject: "Re: " + s, Body: "Second message", InReplyTo: first.InternetMessageID})[0]

	th, err := mb.Thread(ctx(t), reply.MessageID, mail.ThreadOptions{MaxMessages: 10, MaxBodyChars: 2000})
	if err != nil {
		t.Fatalf("Thread: %v", err)
	}
	if th.ThreadID == "" {
		t.Error("threadId is empty")
	}
	if len(th.Messages) < 2 {
		t.Fatalf("want both messages of the thread, got %d", len(th.Messages))
	}
	last := th.Messages[len(th.Messages)-1]
	if !strings.Contains(last.BodyText, "Second message") || !strings.Contains(th.Messages[len(th.Messages)-2].BodyText, "First message") {
		t.Errorf("want the thread oldest first, got %+v", th.Messages)
	}
	one, err := mb.Thread(ctx(t), reply.MessageID, mail.ThreadOptions{MaxMessages: 1, MaxBodyChars: 2000})
	if err != nil {
		t.Fatalf("Thread with maxMessages 1: %v", err)
	}
	if len(one.Messages) != 1 || !strings.Contains(one.Messages[0].BodyText, "Second message") {
		t.Errorf("maxMessages 1 must keep the newest message, got %+v", one.Messages)
	}
}

func testLabel(t *testing.T, h Harness) {
	mb := h.Open(t)
	m := receive(t, h, mb, Incoming{From: sender, Subject: unique("label"), Body: "x"})[0]
	label := "Clients " + unique("L")[2:]
	k := key(t)
	ch, err := mb.Label(ctx(t), packet.MailChangeRequested{MessageID: m.MessageID, Label: label, IdempotencyKey: k}, true)
	if err != nil {
		t.Fatalf("Label: %v", err)
	}
	if ch.Change != "labelled" || ch.MessageID != m.MessageID {
		t.Fatalf("first Label: %+v, want change labelled on the same message", ch)
	}
	ch, err = mb.Label(ctx(t), packet.MailChangeRequested{MessageID: m.MessageID, Label: label, IdempotencyKey: k}, true)
	if err != nil {
		t.Fatalf("Label again: %v", err)
	}
	if ch.Change != "unchanged" {
		t.Fatalf("a retried Label must change nothing, got %+v", ch)
	}
	if _, err := mb.Label(ctx(t), packet.MailChangeRequested{MessageID: m.MessageID, IdempotencyKey: k}, true); err == nil {
		t.Error("an empty label must be an error")
	}
}

func testMove(t *testing.T, h Harness) {
	mb := h.Open(t)
	m := receive(t, h, mb, Incoming{From: sender, Subject: unique("move"), Body: "x"})[0]
	folder := "Receipts " + unique("F")[2:]
	k := key(t)
	if _, err := mb.Move(ctx(t), packet.MailChangeRequested{MessageID: m.MessageID, Folder: folder, IdempotencyKey: k}, false); err == nil {
		t.Fatal("Move to a missing folder without createIfMissing must be an error")
	}
	ch, err := mb.Move(ctx(t), packet.MailChangeRequested{MessageID: m.MessageID, Folder: folder, IdempotencyKey: k}, true)
	if err != nil {
		t.Fatalf("Move: %v", err)
	}
	if ch.Change != "moved" {
		t.Fatalf("first Move: %+v, want moved", ch)
	}
	// A retry carries the messageId from before the move.
	ch, err = mb.Move(ctx(t), packet.MailChangeRequested{MessageID: m.MessageID, Folder: folder, IdempotencyKey: k}, true)
	if err != nil {
		t.Fatalf("Move again with the old messageId: %v", err)
	}
	if ch.Change != "unchanged" {
		t.Fatalf("a retried Move must change nothing, got %+v", ch)
	}
	// The moved message is out of the inbox.
	if _, err := mb.Thread(ctx(t), m.MessageID, mail.ThreadOptions{MaxMessages: 5, MaxBodyChars: 100}); err != nil {
		t.Fatalf("the moved message must still be readable by its messageId: %v", err)
	}
}

func testDraft(t *testing.T, h Harness) {
	mb := h.Open(t)
	m := receive(t, h, mb, Incoming{From: sender, Subject: unique("draft"), Body: "Can we meet?"})[0]
	k := key(t)
	req := packet.DraftRequested{InReplyTo: m.MessageID, To: []packet.Address{sender}, Subject: "Re: " + m.Subject, BodyText: "Tuesday works.", IdempotencyKey: k}
	d1, err := mb.Draft(ctx(t), req)
	if err != nil {
		t.Fatalf("Draft reply: %v", err)
	}
	if d1.DraftID == "" {
		t.Fatal("draftId is empty")
	}
	d2, err := mb.Draft(ctx(t), req)
	if err != nil {
		t.Fatalf("Draft again: %v", err)
	}
	if d2.DraftID != d1.DraftID {
		t.Fatalf("a retried Draft must return the same draft: %q then %q", d1.DraftID, d2.DraftID)
	}
	n, err := mb.Draft(ctx(t), packet.DraftRequested{To: []packet.Address{sender}, Subject: unique("new draft"), BodyText: "Hi", IdempotencyKey: key(t)})
	if err != nil {
		t.Fatalf("Draft new message: %v", err)
	}
	if n.DraftID == "" || n.DraftID == d1.DraftID {
		t.Fatalf("a new key must make a new draft, got %q", n.DraftID)
	}
	if _, err := mb.Draft(ctx(t), packet.DraftRequested{To: []packet.Address{sender}, Subject: "x", BodyText: "x"}); err == nil {
		t.Error("a draft without idempotencyKey must be an error")
	}
	if len(h.Sent(t, m.Subject)) != 0 {
		t.Fatal("Draft must never send")
	}
}

// testReplyDraft drafts replies that name no recipient and no subject, then
// sends them (with approval) to see where they go: to the original's
// Reply-To when it has one, else to its sender, and to no one else.
func testReplyDraft(t *testing.T, h Harness) {
	mb := h.Open(t)
	bookkeeper := packet.Address{Address: "bookkeeper@office.example"}
	for _, c := range []struct {
		name    string
		replyTo []packet.Address
		want    string
	}{
		{"no Reply-To", nil, sender.Address},
		{"Reply-To", []packet.Address{bookkeeper}, bookkeeper.Address},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := receive(t, h, mb, Incoming{From: sender, ReplyTo: c.replyTo, Subject: unique("reply"), Body: "Who pays?"})[0]
			d, err := mb.Draft(ctx(t), packet.DraftRequested{InReplyTo: m.MessageID, BodyText: "We do.", IdempotencyKey: key(t)})
			if err != nil {
				t.Fatalf("Draft a reply without to or subject: %v", err)
			}
			if _, err := mb.Send(ctx(t), packet.DraftApproved{DraftID: d.DraftID, Approval: approval(), IdempotencyKey: key(t)}); err != nil {
				t.Fatalf("Send: %v", err)
			}
			out := h.Sent(t, m.Subject)
			if len(out) != 1 {
				t.Fatalf("want one reply sent, got %d", len(out))
			}
			if len(out[0].To) != 1 || !strings.EqualFold(out[0].To[0], c.want) {
				t.Errorf("reply went to %v, want only %s", out[0].To, c.want)
			}
			if !strings.HasPrefix(strings.ToLower(out[0].Subject), "re:") {
				t.Errorf("reply subject %q, want \"Re: \" and the original's", out[0].Subject)
			}
		})
	}
	if _, err := mb.Draft(ctx(t), packet.DraftRequested{Subject: "x", BodyText: "x", IdempotencyKey: key(t)}); err == nil {
		t.Error("a new message without to must be an error")
	}
}

func approval() packet.Approval {
	return packet.Approval{By: "owner", At: time.Now().UTC(), Ref: "approval_1"}
}

func testSend(t *testing.T, h Harness) {
	mb := h.Open(t)
	s := unique("send")
	d, err := mb.Draft(ctx(t), packet.DraftRequested{To: []packet.Address{sender}, Subject: s, BodyText: "Approved text", IdempotencyKey: key(t)})
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	_, err = mb.Send(ctx(t), packet.DraftApproved{DraftID: d.DraftID, IdempotencyKey: key(t)})
	if !errors.Is(err, connect.ErrNotApproved) {
		t.Fatalf("Send without approval: err = %v, want connect.ErrNotApproved", err)
	}
	if n := len(h.Sent(t, s)); n != 0 {
		t.Fatalf("Send without approval sent %d messages", n)
	}
	k := key(t)
	sent, err := mb.Send(ctx(t), packet.DraftApproved{DraftID: d.DraftID, Approval: approval(), IdempotencyKey: k})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if sent.MessageID == "" || sent.SentAt.IsZero() {
		t.Errorf("MailSent = %+v, want messageId and sentAt", sent)
	}
	if _, err := mb.Send(ctx(t), packet.DraftApproved{DraftID: d.DraftID, Approval: approval(), IdempotencyKey: k}); err != nil {
		t.Fatalf("a retried Send must report the earlier send, got %v", err)
	}
	out := h.Sent(t, s)
	if len(out) != 1 {
		t.Fatalf("want exactly one message sent, got %d", len(out))
	}
	if len(out[0].To) != 1 || !strings.EqualFold(out[0].To[0], sender.Address) {
		t.Errorf("sent to %v, want %s", out[0].To, sender.Address)
	}
}

func testForward(t *testing.T, h Harness) {
	mb := h.Open(t)
	m := receive(t, h, mb, Incoming{From: sender, Subject: unique("forward"), Body: "Invoice attached"})[0]
	to := []packet.Address{{Address: "bookkeeper@office.example"}}
	_, err := mb.Forward(ctx(t), packet.ForwardApproved{MessageID: m.MessageID, To: to, IdempotencyKey: key(t)})
	if !errors.Is(err, connect.ErrNotApproved) {
		t.Fatalf("Forward without approval: err = %v, want connect.ErrNotApproved", err)
	}
	k := key(t)
	req := packet.ForwardApproved{MessageID: m.MessageID, To: to, Comment: "For the books", Approval: approval(), IdempotencyKey: k}
	if _, err := mb.Forward(ctx(t), req); err != nil {
		t.Fatalf("Forward: %v", err)
	}
	h.tick()
	if _, err := mb.Forward(ctx(t), req); err != nil {
		t.Fatalf("Forward again: %v", err)
	}
	out := h.Sent(t, m.Subject)
	if len(out) != 1 {
		t.Fatalf("a retried Forward must send once, got %d", len(out))
	}
	if len(out[0].To) != 1 || !strings.EqualFold(out[0].To[0], to[0].Address) {
		t.Errorf("forwarded to %v, want %s", out[0].To, to[0].Address)
	}
}

func testUnknown(t *testing.T, h Harness) {
	mb := h.Open(t)
	if _, err := mb.Label(ctx(t), packet.MailChangeRequested{MessageID: "no-such-message", Label: "X", IdempotencyKey: key(t)}, true); err == nil {
		t.Error("labelling an unknown message must be an error")
	}
}

func subjects(ms []packet.EmailReceived) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Subject
	}
	return out
}
