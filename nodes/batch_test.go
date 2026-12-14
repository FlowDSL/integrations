package nodes

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/packet"
)

// listBox is a Mailbox with List (fakeBox has none): it records what was
// asked and fails the changes it is told to.
type listBox struct {
	fakeBox
	list    mail.ListOptions
	changes []packet.MailChangeRequested
	drafts  []packet.DraftRequested
	fail    map[string]error // message id → error of its change
}

func (b *listBox) List(_ context.Context, o mail.ListOptions) ([]packet.EmailReceived, bool, error) {
	b.list = o
	return []packet.EmailReceived{{MessageID: "m1", Subject: "Old", From: packet.Address{Address: "a@mail.example"}}}, true, b.err
}

func (b *listBox) Move(_ context.Context, r packet.MailChangeRequested, _ bool) (packet.MailChanged, error) {
	if err := b.fail[r.MessageID]; err != nil {
		return packet.MailChanged{}, err
	}
	b.changes = append(b.changes, r)
	return packet.MailChanged{MessageID: r.MessageID, Change: "moved"}, nil
}

func (b *listBox) Label(_ context.Context, r packet.MailChangeRequested, _ bool) (packet.MailChanged, error) {
	if err := b.fail[r.MessageID]; err != nil {
		return packet.MailChanged{}, err
	}
	b.changes = append(b.changes, r)
	return packet.MailChanged{MessageID: r.MessageID, Change: "labelled"}, nil
}

func (b *listBox) Draft(_ context.Context, r packet.DraftRequested) (packet.DraftSaved, error) {
	if err := b.fail[r.InReplyTo]; err != nil {
		return packet.DraftSaved{}, err
	}
	b.drafts = append(b.drafts, r)
	return packet.DraftSaved{DraftID: "d-" + r.InReplyTo}, nil
}

const listProvider = "fake-list-provider"

var lbox = &listBox{}

type listCreds struct{ fakeCreds }

func (f *listCreds) Account(_ context.Context, id string) (connect.Account, error) {
	return connect.Account{ProfileID: id, Provider: listProvider, Address: "me@mail.example", AccessToken: "tok"}, nil
}

func init() {
	mail.Register(listProvider, func(context.Context, connect.Account) (mail.Mailbox, error) { return lbox, nil })
}

func batchHandler(t *testing.T, id string, s node.Settings) node.NodeHandler {
	t.Helper()
	h := New(Deps{Credentials: &listCreds{}})[id]
	if s == nil {
		s = node.Settings{}
	}
	s["account"] = "prof_1"
	if err := h.Init(s); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestMailListUsesSettingsAndTheRequest(t *testing.T) {
	*lbox = listBox{}
	h := batchHandler(t, "flowdsl/mail-list", node.Settings{"order": "newest_first", "excludeLabels": []any{"Kept"}, "limit": 10})
	out, err := h.Handle(ctx, node.NewMockInput("MailListRequested", map[string]any{
		"after": "2026-12-01T00:00:00Z", "before": "2026-12-06T09:00:00Z", "excludeLabels": []any{"To reply"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	o := lbox.list
	if !o.NewestFirst || o.Limit != 10 || o.Folder != "Inbox" || o.MaxBodyChars != 2000 || !o.IncludeBody ||
		!o.After.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) || !o.Before.Equal(time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)) ||
		len(o.ExcludeLabels) != 2 || o.ExcludeLabels[0] != "Kept" || o.ExcludeLabels[1] != "To reply" {
		t.Fatalf("options %+v", o)
	}
	p := out.Packet("MailList")
	if p == nil || p.Data()["more"] != true || len(p.Data()["messages"].([]any)) != 1 {
		t.Fatalf("output %+v", out)
	}
	for _, bad := range []map[string]any{
		{"after": "yesterday"},
		{"after": "2026-12-06T00:00:00Z", "before": "2026-12-01T00:00:00Z"},
		{"limit": 51},
		{"excludeLabels": []any{""}},
	} {
		if _, err := h.Handle(ctx, node.NewMockInput("MailListRequested", bad)); code(err) != node.ErrCodeValidation {
			t.Errorf("%v: %v, want a validation error", bad, err)
		}
	}
	if err := New(Deps{})["flowdsl/mail-list"].Init(node.Settings{"account": "p", "order": "random"}); code(err) != node.ErrCodeValidation {
		t.Errorf("order random: %v", err)
	}
}

func TestMailListRefusesAProviderThatCantList(t *testing.T) {
	h := initH(t, New(Deps{Credentials: &fakeCreds{}})["flowdsl/mail-list"], nil)
	if _, err := h.Handle(ctx, node.NewMockInput("MailListRequested", map[string]any{})); code(err) != node.ErrCodePermanent {
		t.Fatalf("a Mailbox without List: %v", err)
	}
}

func TestMailBatchAppliesEveryChangeUnderItsOwnKey(t *testing.T) {
	*lbox = listBox{fail: map[string]error{"gone": errors.New("not found")}}
	h := batchHandler(t, "flowdsl/mail-batch", nil)
	req := map[string]any{"idempotencyKey": "run1:tidy", "changes": []any{
		map[string]any{"messageId": "m1", "op": "move", "folder": "Archive", "line": "Archive · Digest"},
		map[string]any{"messageId": "m2", "op": "draft", "bodyText": "Thanks, I'll look today."},
		map[string]any{"messageId": "m2", "op": "label", "label": "Needs you"},
		map[string]any{"messageId": "gone", "op": "move", "folder": "Read later"},
	}}
	out, err := h.Handle(ctx, node.NewMockInput("MailBatchRequested", req))
	if err != nil {
		t.Fatal(err)
	}
	d := out.Packet("MailBatchDone").Data()
	if d["changed"] != float64(3) || d["drafts"] != float64(1) {
		t.Fatalf("done %v", d)
	}
	failed := d["failed"].([]any)
	if len(failed) != 1 || failed[0].(map[string]any)["messageId"] != "gone" || failed[0].(map[string]any)["code"] != "permanent" {
		t.Fatalf("failed %v", failed)
	}
	if len(lbox.changes) != 2 || lbox.changes[0].IdempotencyKey != "run1:tidy:m1:move:Archive" || lbox.changes[1].IdempotencyKey != "run1:tidy:m2:label:Needs you" {
		t.Fatalf("changes %+v", lbox.changes)
	}
	if len(lbox.drafts) != 1 || lbox.drafts[0].InReplyTo != "m2" || lbox.drafts[0].IdempotencyKey != "run1:tidy:m2:draft:" {
		t.Fatalf("drafts %+v", lbox.drafts)
	}
}

func TestMailBatchFailsTheStepOnATemporaryErrorOrAReconnect(t *testing.T) {
	for name, err := range map[string]error{"temporary": tempErr{}, "reconnect": connect.ErrNeedsReconnect} {
		*lbox = listBox{fail: map[string]error{"m2": err}}
		h := batchHandler(t, "flowdsl/mail-batch", nil)
		_, got := h.Handle(ctx, node.NewMockInput("MailBatchRequested", map[string]any{"idempotencyKey": "k", "changes": []any{
			map[string]any{"messageId": "m1", "op": "label", "label": "Kept"},
			map[string]any{"messageId": "m2", "op": "label", "label": "Kept"},
		}}))
		var ne *node.NodeError
		if !node.AsNodeError(got, &ne) || ne.IsRetriable() != (name == "temporary") {
			t.Errorf("%s: %v", name, got)
		}
	}
}

type tempErr struct{}

func (tempErr) Error() string   { return "try later" }
func (tempErr) Temporary() bool { return true }

func TestMailBatchNeverDeletesAndRefusesBadChanges(t *testing.T) {
	*lbox = listBox{}
	h := batchHandler(t, "flowdsl/mail-batch", nil)
	for _, c := range []map[string]any{
		{"messageId": "m1", "op": "move", "folder": "Trash"},
		{"messageId": "m1", "op": "move", "folder": "Deleted Items"},
		{"messageId": "m1", "op": "delete"},
		{"messageId": "m1", "op": "send"},
		{"messageId": "m1", "op": "label"},
		{"messageId": "m1", "op": "draft"},
		{"op": "label", "label": "x"},
		{"op": "compose", "to": "anna@mail.example", "subject": "Your payment", "bodyText": "Hi"},
		{"op": "compose", "to": "anna@mail.example, eve@mail.example", "subject": "Your payment", "bodyText": "Hi", "ref": "pi_1"},
		{"op": "compose", "to": "not an address", "subject": "Your payment", "bodyText": "Hi", "ref": "pi_1"},
		{"op": "compose", "to": "anna@mail.example", "subject": "Two\nlines", "bodyText": "Hi", "ref": "pi_1"},
		{"op": "compose", "to": "anna@mail.example", "subject": "Your payment", "ref": "pi_1"},
		{"messageId": "m1", "op": "compose", "to": "anna@mail.example", "subject": "Your payment", "bodyText": "Hi", "ref": "pi_1"},
	} {
		req := map[string]any{"idempotencyKey": "k", "changes": []any{c}}
		if _, err := h.Handle(ctx, node.NewMockInput("MailBatchRequested", req)); code(err) != node.ErrCodeValidation {
			t.Errorf("%v: %v, want a validation error", c, err)
		}
		if err := CheckBatch(nil, node.NewPacket(req)); code(err) != node.ErrCodeValidation {
			t.Errorf("CheckBatch %v: %v", c, err)
		}
	}
	if len(lbox.changes)+len(lbox.drafts) != 0 {
		t.Fatal("a refused batch changed something")
	}
	many := make([]any, MaxBatchChanges+1)
	for i := range many {
		many[i] = map[string]any{"messageId": "m", "op": "label", "label": "x"}
	}
	if err := CheckBatch(nil, node.NewPacket(map[string]any{"changes": many})); code(err) != node.ErrCodeValidation {
		t.Errorf("too many changes: %v", err)
	}
}

func TestMailBatchComposesNewDraftsToTheAddressGiven(t *testing.T) {
	*lbox = listBox{}
	h := batchHandler(t, "flowdsl/mail-batch", nil)
	req := map[string]any{"idempotencyKey": "run7:followups", "changes": []any{
		map[string]any{"op": "compose", "to": "Anna.Weber@mail.example", "toName": "Anna Weber", "subject": "Ihre Zahlung", "bodyText": "Hallo Anna", "ref": "pi_anna", "reason": "insufficient_funds"},
		map[string]any{"op": "compose", "to": "luc@mail.example", "subject": "Votre paiement", "bodyText": "Bonjour Luc", "ref": "pi_luc"},
	}}
	if err := CheckBatch(nil, node.NewPacket(req)); err != nil {
		t.Fatal(err)
	}
	out, err := h.Handle(ctx, node.NewMockInput("MailBatchRequested", req))
	if err != nil {
		t.Fatal(err)
	}
	if d := out.Packet("MailBatchDone").Data(); d["changed"] != float64(2) || d["drafts"] != float64(2) {
		t.Fatalf("done %v", d)
	}
	if len(lbox.drafts) != 2 {
		t.Fatalf("drafts %+v", lbox.drafts)
	}
	a := lbox.drafts[0]
	if a.InReplyTo != "" || len(a.To) != 1 || a.To[0].Address != "anna.weber@mail.example" || a.To[0].Name != "Anna Weber" || a.Subject != "Ihre Zahlung" || a.BodyText != "Hallo Anna" || len(a.Cc) != 0 {
		t.Errorf("anna %+v", a)
	}
	if a.IdempotencyKey != "run7:followups:compose:pi_anna" || lbox.drafts[1].IdempotencyKey != "run7:followups:compose:pi_luc" {
		t.Errorf("keys %q %q", a.IdempotencyKey, lbox.drafts[1].IdempotencyKey)
	}
}
