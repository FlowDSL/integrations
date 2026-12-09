package nodes

import (
	"context"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/packet"
)

// mailbox resolves the account and opens its provider.
func mailbox(ctx context.Context, d Deps, profileID string) (mail.Mailbox, error) {
	a, err := resolve(ctx, d, profileID)
	if err != nil {
		return nil, err
	}
	mb, err := mail.Open(ctx, a)
	if err != nil {
		return nil, classify(ctx, d, profileID, err)
	}
	return mb, nil
}

// ---------------------------------------------------------------- mail-new

// MailNew is flowdsl/mail-new: new email in a connected mailbox. It is a
// source, so the runtime does not call Handle. The host:
//
//  1. calls Poll every PollInterval,
//  2. starts one flow run per returned email, with it as the EmailReceived
//     packet,
//  3. stores the returned cursor only after those runs are done, so a crash
//     re-delivers the emails instead of losing them.
//
// The first Poll (no stored cursor) returns no email, only a cursor: a newly
// connected mailbox starts from now.
type MailNew struct {
	deps    Deps
	account string
	opt     mail.NewOptions
	every   time.Duration
}

func (*MailNew) NodeID() string      { return "flowdsl/mail-new" }
func (*MailNew) OperationID() string { return "mail_new" }

func (h *MailNew) Init(s node.Settings) error {
	var err error
	if h.account, err = account(s); err != nil {
		return err
	}
	max, err := intSetting(s, "maxBodyChars", 20000, 0, 200000)
	if err != nil {
		return err
	}
	sec, err := intSetting(s, "pollIntervalSec", 120, 30, 3600)
	if err != nil {
		return err
	}
	h.opt = mail.NewOptions{Folder: s.GetStringOr("folder", "Inbox"), IncludeBody: boolSetting(s, "includeBody", true), MaxBodyChars: max}
	h.every = time.Duration(sec) * time.Second
	return nil
}

// PollInterval is how often the host should call Poll.
func (h *MailNew) PollInterval() time.Duration { return h.every }

// Poll returns the emails since the stored cursor and the cursor to store
// once they have been handled.
func (h *MailNew) Poll(ctx context.Context) ([]packet.EmailReceived, string, error) {
	if h.deps.Cursors == nil {
		return nil, "", node.NewNodeError(node.ErrCodePermanent, "host has no cursor store", nil)
	}
	cur, err := h.deps.Cursors.Get(ctx, h.account, h.opt.Folder)
	if err != nil {
		return nil, "", node.NewNodeError(node.ErrCodeTemporary, "read cursor", err)
	}
	mb, err := mailbox(ctx, h.deps, h.account)
	if err != nil {
		return nil, "", err
	}
	msgs, next, err := mb.New(ctx, cur, h.opt)
	if err != nil {
		return nil, "", classify(ctx, h.deps, h.account, err)
	}
	return msgs, next, nil
}

// Handle is not used for a source node.
func (*MailNew) Handle(context.Context, node.NodeInput) (node.NodeOutput, error) {
	return node.NodeOutput{}, errNotAPacketNode
}

// -------------------------------------------------------- mail-list-recent

// MailListRecent is flowdsl/mail-list-recent: RecentMailRequested →
// RecentMail. It reads only: no cursor moves and nothing is marked read, so
// a host can run a flow on the owner's latest mail as a dry run.
type MailListRecent struct {
	deps    Deps
	account string
	opt     mail.RecentOptions
}

func (*MailListRecent) NodeID() string      { return "flowdsl/mail-list-recent" }
func (*MailListRecent) OperationID() string { return "mail_list_recent" }

func (h *MailListRecent) Init(s node.Settings) error {
	var err error
	if h.account, err = account(s); err != nil {
		return err
	}
	if h.opt.Limit, err = intSetting(s, "limit", 20, 1, 50); err != nil {
		return err
	}
	if h.opt.MaxBodyChars, err = intSetting(s, "maxBodyChars", 20000, 0, 200000); err != nil {
		return err
	}
	h.opt.Folder = s.GetStringOr("folder", "Inbox")
	h.opt.IncludeBody = boolSetting(s, "includeBody", true)
	return nil
}

func (h *MailListRecent) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.RecentMailRequested](in, "RecentMailRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	opt := h.opt
	if req.Limit != 0 {
		if req.Limit < 1 || req.Limit > 50 {
			return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input RecentMailRequested: limit must be between 1 and 50", nil)
		}
		opt.Limit = req.Limit
	}
	if req.Folder != "" {
		opt.Folder = req.Folder
	}
	mb, err := mailbox(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	msgs, err := mb.Recent(ctx, opt)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	if msgs == nil {
		msgs = []packet.EmailReceived{}
	}
	return emit("RecentMail", packet.RecentMail{Folder: opt.Folder, Messages: msgs})
}

// --------------------------------------------------------- mail-get-thread

// MailGetThread is flowdsl/mail-get-thread: EmailReceived → MailThread.
type MailGetThread struct {
	deps    Deps
	account string
	opt     mail.ThreadOptions
}

func (*MailGetThread) NodeID() string      { return "flowdsl/mail-get-thread" }
func (*MailGetThread) OperationID() string { return "mail_get_thread" }

func (h *MailGetThread) Init(s node.Settings) error {
	var err error
	if h.account, err = account(s); err != nil {
		return err
	}
	if h.opt.MaxMessages, err = intSetting(s, "maxMessages", 10, 1, 50); err != nil {
		return err
	}
	h.opt.MaxBodyChars, err = intSetting(s, "maxBodyChars", 8000, 0, 100000)
	return err
}

func (h *MailGetThread) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	e, err := decode[packet.EmailReceived](in, "EmailReceived")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if err := required("EmailReceived", map[string]string{"messageId": e.MessageID}); err != nil {
		return node.NodeOutput{}, err
	}
	mb, err := mailbox(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	t, err := mb.Thread(ctx, e.MessageID, h.opt)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("MailThread", t)
}

// ------------------------------------------------------ mail-label, mail-move

type mailChange struct {
	deps            Deps
	account         string
	createIfMissing bool
}

func (h *mailChange) init(s node.Settings, createDefault bool) error {
	var err error
	h.account, err = account(s)
	h.createIfMissing = boolSetting(s, "createIfMissing", createDefault)
	return err
}

func (h *mailChange) handle(ctx context.Context, in node.NodeInput, field string,
	do func(mail.Mailbox, packet.MailChangeRequested) (packet.MailChanged, error)) (node.NodeOutput, error) {
	req, err := decode[packet.MailChangeRequested](in, "MailChangeRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	target := req.Label
	if field == "folder" {
		target = req.Folder
	}
	if err := required("MailChangeRequested", map[string]string{"messageId": req.MessageID, "idempotencyKey": req.IdempotencyKey, field: target}); err != nil {
		return node.NodeOutput{}, err
	}
	mb, err := mailbox(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	ch, err := do(mb, req)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("MailChanged", ch)
}

// MailLabel is flowdsl/mail-label: MailChangeRequested → MailChanged.
type MailLabel struct{ mailChange }

func (*MailLabel) NodeID() string      { return "flowdsl/mail-label" }
func (*MailLabel) OperationID() string { return "mail_label" }

func (h *MailLabel) Init(s node.Settings) error { return h.init(s, true) }

func (h *MailLabel) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	return h.handle(ctx, in, "label", func(mb mail.Mailbox, r packet.MailChangeRequested) (packet.MailChanged, error) {
		return mb.Label(ctx, r, h.createIfMissing)
	})
}

// MailMove is flowdsl/mail-move: MailChangeRequested → MailChanged.
type MailMove struct{ mailChange }

func (*MailMove) NodeID() string      { return "flowdsl/mail-move" }
func (*MailMove) OperationID() string { return "mail_move" }

func (h *MailMove) Init(s node.Settings) error { return h.init(s, false) }

func (h *MailMove) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	return h.handle(ctx, in, "folder", func(mb mail.Mailbox, r packet.MailChangeRequested) (packet.MailChanged, error) {
		return mb.Move(ctx, r, h.createIfMissing)
	})
}

// --------------------------------------------------------------- mail-draft

// MailDraft is flowdsl/mail-draft: DraftRequested → DraftSaved. Never sends.
type MailDraft struct {
	deps    Deps
	account string
}

func (*MailDraft) NodeID() string      { return "flowdsl/mail-draft" }
func (*MailDraft) OperationID() string { return "mail_draft" }

func (h *MailDraft) Init(s node.Settings) (err error) {
	h.account, err = account(s)
	return err
}

func (h *MailDraft) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.DraftRequested](in, "DraftRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if err := required("DraftRequested", map[string]string{"bodyText": req.BodyText, "idempotencyKey": req.IdempotencyKey}); err != nil {
		return node.NodeOutput{}, err
	}
	if req.InReplyTo == "" {
		// A reply may leave to and subject to the provider (the original's
		// Reply-To or sender, "Re: " its subject); a new message may not.
		if err := required("DraftRequested", map[string]string{"subject": req.Subject}); err != nil {
			return node.NodeOutput{}, err
		}
		if len(req.To) == 0 {
			return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input DraftRequested: to is required for a new message (it may be left out only with inReplyTo)", nil)
		}
	}
	mb, err := mailbox(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	d, err := mb.Draft(ctx, req)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("DraftSaved", d)
}

// ------------------------------------------------------ mail-send, mail-forward

// approvedBy checks the approval before any provider is opened, so a packet
// without the owner's OK never reaches the mailbox.
func approvedBy(port string, a packet.Approval) error {
	if a.By == "" || a.At.IsZero() {
		return node.NewNodeError(node.ErrCodePermanent, "refused: input "+port+" carries no approval from the owner", nil)
	}
	return nil
}

// MailSend is flowdsl/mail-send: DraftApproved → MailSent.
type MailSend struct {
	deps    Deps
	account string
}

func (*MailSend) NodeID() string      { return "flowdsl/mail-send" }
func (*MailSend) OperationID() string { return "mail_send" }

func (h *MailSend) Init(s node.Settings) (err error) {
	h.account, err = account(s)
	return err
}

func (h *MailSend) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.DraftApproved](in, "DraftApproved")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if err := approvedBy("DraftApproved", req.Approval); err != nil {
		return node.NodeOutput{}, err
	}
	if err := required("DraftApproved", map[string]string{"draftId": req.DraftID, "idempotencyKey": req.IdempotencyKey}); err != nil {
		return node.NodeOutput{}, err
	}
	mb, err := mailbox(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	sent, err := mb.Send(ctx, req)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("MailSent", sent)
}

// MailForward is flowdsl/mail-forward: ForwardApproved → MailSent.
type MailForward struct {
	deps    Deps
	account string
}

func (*MailForward) NodeID() string      { return "flowdsl/mail-forward" }
func (*MailForward) OperationID() string { return "mail_forward" }

func (h *MailForward) Init(s node.Settings) (err error) {
	h.account, err = account(s)
	return err
}

func (h *MailForward) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.ForwardApproved](in, "ForwardApproved")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if err := approvedBy("ForwardApproved", req.Approval); err != nil {
		return node.NodeOutput{}, err
	}
	if err := required("ForwardApproved", map[string]string{"messageId": req.MessageID, "idempotencyKey": req.IdempotencyKey}); err != nil {
		return node.NodeOutput{}, err
	}
	if len(req.To) == 0 {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input ForwardApproved: to is required", nil)
	}
	mb, err := mailbox(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	sent, err := mb.Forward(ctx, req)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("MailSent", sent)
}
