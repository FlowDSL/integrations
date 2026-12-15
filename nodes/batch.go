package nodes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

// ---------------------------------------------------------------- mail-list

// MailList is flowdsl/mail-list: MailListRequested → MailList. It reads
// only: no cursor moves and nothing is marked read. A flow the person starts
// works over mail already in the mailbox a batch at a time with it: it labels
// what it handled, and the next batch leaves those labels out.
type MailList struct {
	deps    Deps
	account string
	opt     mail.ListOptions
}

func (*MailList) NodeID() string      { return "flowdsl/mail-list" }
func (*MailList) OperationID() string { return "mail_list" }

// maxExcludeLabels bounds excludeLabels, in the settings and the request.
const maxExcludeLabels = 20

func (h *MailList) Init(s node.Settings) error {
	var err error
	if h.account, err = account(s); err != nil {
		return err
	}
	if h.opt.Limit, err = intSetting(s, "limit", 25, 1, mail.MaxList); err != nil {
		return err
	}
	if h.opt.MaxBodyChars, err = intSetting(s, "maxBodyChars", 2000, 0, 20000); err != nil {
		return err
	}
	h.opt.Folder = s.GetStringOr("folder", "Inbox")
	h.opt.IncludeBody = boolSetting(s, "includeBody", true)
	switch o := s.GetStringOr("order", "oldest_first"); o {
	case "oldest_first":
	case "newest_first":
		h.opt.NewestFirst = true
	default:
		return node.NewNodeError(node.ErrCodeValidation, `setting "order" must be oldest_first or newest_first`, nil)
	}
	if h.opt.ExcludeLabels, err = labels(s["excludeLabels"], "setting \"excludeLabels\""); err != nil {
		return err
	}
	return nil
}

// labels reads a list of label names (a setting or a request field).
func labels(v any, what string) ([]string, error) {
	if v == nil {
		return nil, nil
	}
	var list []any
	switch t := v.(type) {
	case []any:
		list = t
	case []string:
		for _, s := range t {
			list = append(list, s)
		}
	default:
		return nil, node.NewNodeError(node.ErrCodeValidation, what+" must be a list of label names", nil)
	}
	if len(list) > maxExcludeLabels {
		return nil, node.NewNodeError(node.ErrCodeValidation, fmt.Sprintf("%s holds at most %d labels", what, maxExcludeLabels), nil)
	}
	out := make([]string, 0, len(list))
	for _, x := range list {
		s, ok := x.(string)
		if !ok || strings.TrimSpace(s) == "" || utf8.RuneCountInString(s) > 100 {
			return nil, node.NewNodeError(node.ErrCodeValidation, what+" must be a list of label names of 1-100 characters", nil)
		}
		out = append(out, s)
	}
	return out, nil
}

func (h *MailList) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.MailListRequested](in, "MailListRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	opt := h.opt
	bad := func(msg string) (node.NodeOutput, error) {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input MailListRequested: "+msg, nil)
	}
	if req.Limit != 0 {
		if req.Limit < 1 || req.Limit > mail.MaxList {
			return bad(fmt.Sprintf("limit must be between 1 and %d", mail.MaxList))
		}
		opt.Limit = req.Limit
	}
	if req.Folder != "" {
		opt.Folder = req.Folder
	}
	for name, s := range map[string]string{"after": req.After, "before": req.Before} {
		if s == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return bad(name + " must be an RFC 3339 time")
		}
		if name == "after" {
			opt.After = t
		} else {
			opt.Before = t
		}
	}
	if !opt.After.IsZero() && !opt.Before.IsZero() && !opt.After.Before(opt.Before) {
		return bad("after must be before before")
	}
	if len(req.ExcludeLabels) > 0 {
		more, err := labels(req.ExcludeLabels, "excludeLabels")
		if err != nil {
			return node.NodeOutput{}, err
		}
		opt.ExcludeLabels = append(append([]string{}, opt.ExcludeLabels...), more...)
		if len(opt.ExcludeLabels) > maxExcludeLabels {
			return bad(fmt.Sprintf("settings and request together exclude at most %d labels", maxExcludeLabels))
		}
	}
	mb, err := mailbox(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	l, ok := mb.(mail.Lister)
	if !ok {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodePermanent, "this mailbox's provider can't list emails by time", nil)
	}
	msgs, more, err := l.List(ctx, opt)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	if msgs == nil {
		msgs = []packet.EmailReceived{}
	}
	return emit("MailList", packet.MailList{Folder: opt.Folder, Messages: msgs, More: more})
}

// --------------------------------------------------------------- mail-batch

// MailBatch is flowdsl/mail-batch: MailBatchRequested → MailBatchDone. It
// moves, labels, saves reply drafts and saves new drafts (compose, to one
// address the flow names), one change at a time, in order. It has no op
// that deletes or sends.
//
// Each change's idempotency key is the request's key with the email, the op
// and its target, so a step retried whole repeats none: moves and labels are
// idempotent at the provider, a draft under the same key is found again.
// A change whose email is gone (or that the provider refuses for good) is
// listed in failed and the others go on. A temporary failure, a throttle or a
// timeout fails the step, which the host retries; a lost connection fails it
// for good.
type MailBatch struct {
	deps            Deps
	account         string
	createIfMissing bool
}

func (*MailBatch) NodeID() string      { return "flowdsl/mail-batch" }
func (*MailBatch) OperationID() string { return "mail_batch" }

// MaxBatchChanges is the most changes one request holds: two per email of
// the largest list mail-list returns (a draft and a label).
const MaxBatchChanges = 2 * mail.MaxList

func (h *MailBatch) Init(s node.Settings) error {
	var err error
	h.account, err = account(s)
	h.createIfMissing = boolSetting(s, "createIfMissing", true)
	return err
}

// CheckBatch checks a request without touching a mailbox: what a dry run
// verifies of the step (component.Node.Check).
func CheckBatch(_ node.Settings, p node.Packet) error {
	raw, ok := p.Data()["changes"].([]any)
	if !ok {
		if p.Data()["changes"] == nil {
			return node.NewNodeError(node.ErrCodeValidation, "input MailBatchRequested: changes is required", nil)
		}
		return node.NewNodeError(node.ErrCodeValidation, "input MailBatchRequested: changes must be a list", nil)
	}
	changes := make([]packet.MailBatchChange, 0, len(raw))
	for _, x := range raw {
		m, _ := x.(map[string]any)
		c := packet.MailBatchChange{}
		c.MessageID, _ = m["messageId"].(string)
		c.Op, _ = m["op"].(string)
		c.Folder, _ = m["folder"].(string)
		c.Label, _ = m["label"].(string)
		c.BodyText, _ = m["bodyText"].(string)
		c.To, _ = m["to"].(string)
		c.ToName, _ = m["toName"].(string)
		c.Subject, _ = m["subject"].(string)
		c.Ref, _ = m["ref"].(string)
		changes = append(changes, c)
	}
	return checkChanges(changes)
}

func checkChanges(changes []packet.MailBatchChange) error {
	if len(changes) > MaxBatchChanges {
		return node.NewNodeError(node.ErrCodeValidation, fmt.Sprintf("input MailBatchRequested: at most %d changes", MaxBatchChanges), nil)
	}
	for i, c := range changes {
		bad := func(msg string) error {
			return node.NewNodeError(node.ErrCodeValidation, fmt.Sprintf("input MailBatchRequested: changes[%d]: %s", i, msg), nil)
		}
		if c.MessageID == "" && c.Op != "compose" {
			return bad("messageId is required")
		}
		switch c.Op {
		case "move":
			if strings.TrimSpace(c.Folder) == "" {
				return bad("a move needs a folder")
			}
			if f := strings.ToLower(strings.TrimSpace(c.Folder)); f == "trash" || f == "deleted items" || f == "deleteditems" || f == "bin" {
				return bad("mail-batch never deletes: it doesn't move to the trash")
			}
		case "label":
			if strings.TrimSpace(c.Label) == "" {
				return bad("a label needs a label")
			}
		case "draft":
			if strings.TrimSpace(c.BodyText) == "" {
				return bad("a draft needs bodyText")
			}
		case "compose":
			if c.MessageID != "" {
				return bad("a compose is a new message: no messageId")
			}
			if shop.NormalizeEmail(c.To) == "" || strings.ContainsAny(c.To, ",;<>") {
				return bad("a compose needs one email address in to")
			}
			if s := strings.TrimSpace(c.Subject); s == "" || utf8.RuneCountInString(s) > 200 || strings.ContainsAny(s, "\r\n") {
				return bad("a compose needs a subject of one line, at most 200 characters")
			}
			if strings.TrimSpace(c.BodyText) == "" {
				return bad("a compose needs bodyText")
			}
			if r := strings.TrimSpace(c.Ref); r == "" || len(r) > 255 {
				return bad("a compose needs a ref of 1-255 characters (its idempotency key)")
			}
			if utf8.RuneCountInString(c.ToName) > 256 || strings.ContainsAny(c.ToName, "\r\n") {
				return bad("toName is one line of at most 256 characters")
			}
		default:
			return bad("op is move, label, draft or compose")
		}
	}
	return nil
}

func (h *MailBatch) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.MailBatchRequested](in, "MailBatchRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if err := required("MailBatchRequested", map[string]string{"idempotencyKey": req.IdempotencyKey}); err != nil {
		return node.NodeOutput{}, err
	}
	if err := checkChanges(req.Changes); err != nil {
		return node.NodeOutput{}, err
	}
	done := packet.MailBatchDone{Failed: []packet.MailBatchFailed{}}
	if len(req.Changes) == 0 {
		return emit("MailBatchDone", done)
	}
	mb, err := mailbox(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	for _, c := range req.Changes {
		if err := ctx.Err(); err != nil {
			return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
		}
		key := req.IdempotencyKey + ":" + c.MessageID + ":" + c.Op + ":" + c.Folder + c.Label
		if c.Op == "compose" {
			key = req.IdempotencyKey + ":compose:" + strings.TrimSpace(c.Ref)
		}
		switch c.Op {
		case "move":
			_, err = mb.Move(ctx, packet.MailChangeRequested{MessageID: c.MessageID, Folder: c.Folder, IdempotencyKey: key}, h.createIfMissing)
		case "label":
			_, err = mb.Label(ctx, packet.MailChangeRequested{MessageID: c.MessageID, Label: c.Label, IdempotencyKey: key}, h.createIfMissing)
		case "draft":
			_, err = mb.Draft(ctx, packet.DraftRequested{InReplyTo: c.MessageID, BodyText: c.BodyText, IdempotencyKey: key})
		case "compose":
			to := packet.Address{Address: shop.NormalizeEmail(c.To), Name: strings.TrimSpace(c.ToName)}
			_, err = mb.Draft(ctx, packet.DraftRequested{To: []packet.Address{to}, Subject: strings.TrimSpace(c.Subject), BodyText: c.BodyText, IdempotencyKey: key})
		}
		if err == nil {
			done.Changed++
			if c.Op == "draft" || c.Op == "compose" {
				done.Drafts++
			}
			continue
		}
		ce := classify(ctx, h.deps, h.account, err)
		var ne *node.NodeError
		if errors.Is(err, connect.ErrNeedsReconnect) || !errors.As(ce, &ne) || ne.IsRetriable() {
			return node.NodeOutput{}, ce // the host retries the step whole, or the account needs connecting
		}
		done.Failed = append(done.Failed, packet.MailBatchFailed{MessageID: c.MessageID, Ref: c.Ref, Op: c.Op, Code: strings.ToLower(string(ne.Code))})
	}
	return emit("MailBatchDone", done)
}
