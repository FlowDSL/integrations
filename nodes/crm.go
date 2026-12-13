package nodes

import (
	"context"
	"errors"
	"strings"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/crm"
	"github.com/flowdsl/integrations/packet"
)

// CRM nodes (crm-account): three reads and two writes. Each write refuses a
// packet without the owner's approval or an idempotency key before it
// resolves the account (approved, shopops_writes.go), and answers with what
// happened, so a retried run changes nothing twice.

type crmNode struct {
	deps    Deps
	account string
}

func (n *crmNode) Init(s node.Settings) (err error) {
	n.account, err = account(s)
	return err
}

func (n *crmNode) open(ctx context.Context) (crm.CRM, error) {
	a, err := resolve(ctx, n.deps, n.account)
	if err != nil {
		return nil, err
	}
	if a.Kind != connect.KindCRM {
		return nil, node.NewNodeError(node.ErrCodeValidation, `setting "account" must be a connected CRM`, nil)
	}
	c, err := crm.Open(ctx, a)
	if errors.Is(err, crm.ErrNotSupported) {
		return nil, node.NewNodeError(node.ErrCodePermanent, "no connector for this CRM", err)
	}
	if err != nil {
		return nil, n.fail(ctx, "settings", err)
	}
	return c, nil
}

// fail turns the rules' refusals into node errors; nothing was changed
// when one of them is returned.
func (n *crmNode) fail(ctx context.Context, port string, err error) error {
	var inv *crm.InvalidError
	switch {
	case errors.As(err, &inv):
		return node.NewNodeError(node.ErrCodeValidation, "input "+port+": "+inv.Reason, err)
	case errors.Is(err, crm.ErrNotFound):
		return node.NewNodeError(node.ErrCodePermanent, "the contact or deal is not in the CRM any more; nothing was changed", err)
	}
	return classify(ctx, n.deps, n.account, err)
}

// CrmContactFind is flowdsl/crm-contact-find: ContactLookupRequested →
// ContactLookup.
type CrmContactFind struct{ crmNode }

func (*CrmContactFind) NodeID() string      { return "flowdsl/crm-contact-find" }
func (*CrmContactFind) OperationID() string { return "crm_contact_find" }

func (h *CrmContactFind) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.ContactLookupRequested](in, "ContactLookupRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if _, err := crm.NormalizeEmail(req.Email); err != nil {
		return node.NodeOutput{}, h.fail(ctx, "ContactLookupRequested", err)
	}
	c, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := crm.FindContact(ctx, c, req)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, "ContactLookupRequested", err)
	}
	return emit("ContactLookup", out)
}

// CrmCompanyFind is flowdsl/crm-company-find: CompanyLookupRequested →
// CompanyLookup.
type CrmCompanyFind struct {
	crmNode
	max int
}

func (*CrmCompanyFind) NodeID() string      { return "flowdsl/crm-company-find" }
func (*CrmCompanyFind) OperationID() string { return "crm_company_find" }

func (h *CrmCompanyFind) Init(s node.Settings) (err error) {
	if h.max, err = intSetting(s, "maxCompanies", 3, 1, crm.MaxCompanies); err != nil {
		return err
	}
	return h.crmNode.Init(s)
}

func (h *CrmCompanyFind) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.CompanyLookupRequested](in, "CompanyLookupRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	c, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := crm.FindCompanies(ctx, c, req, h.max)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, "CompanyLookupRequested", err)
	}
	return emit("CompanyLookup", out)
}

// CrmOpenDeals is flowdsl/crm-open-deals: OpenDealsRequested → OpenDeals.
type CrmOpenDeals struct {
	crmNode
	max int
}

func (*CrmOpenDeals) NodeID() string      { return "flowdsl/crm-open-deals" }
func (*CrmOpenDeals) OperationID() string { return "crm_open_deals" }

func (h *CrmOpenDeals) Init(s node.Settings) (err error) {
	if h.max, err = intSetting(s, "maxDeals", 10, 1, crm.MaxDeals); err != nil {
		return err
	}
	return h.crmNode.Init(s)
}

func (h *CrmOpenDeals) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.OpenDealsRequested](in, "OpenDealsRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if !crm.ValidID(req.ContactID) {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input OpenDealsRequested: contactId is not a record id", nil)
	}
	c, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := crm.ListOpenDeals(ctx, c, req, h.max)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, "OpenDealsRequested", err)
	}
	return emit("OpenDeals", out)
}

// CrmContactSave is flowdsl/crm-contact-save: ContactSaveApproved →
// ContactSaved.
type CrmContactSave struct{ crmNode }

func (*CrmContactSave) NodeID() string      { return "flowdsl/crm-contact-save" }
func (*CrmContactSave) OperationID() string { return "crm_contact_save" }

func (h *CrmContactSave) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := approved(in, "ContactSaveApproved", func(r packet.ContactSaveApproved) (packet.Approval, string) { return r.Approval, r.IdempotencyKey })
	if err != nil {
		return node.NodeOutput{}, err
	}
	c, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := crm.SaveContact(ctx, c, req)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, "ContactSaveApproved", err)
	}
	return emit("ContactSaved", out)
}

// CrmNoteAdd is flowdsl/crm-note-add: NoteApproved → NoteAdded.
type CrmNoteAdd struct{ crmNode }

func (*CrmNoteAdd) NodeID() string      { return "flowdsl/crm-note-add" }
func (*CrmNoteAdd) OperationID() string { return "crm_note_add" }

func (h *CrmNoteAdd) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := approved(in, "NoteApproved", func(r packet.NoteApproved) (packet.Approval, string) { return r.Approval, r.IdempotencyKey })
	if err != nil {
		return node.NodeOutput{}, err
	}
	if strings.TrimSpace(req.Text) == "" {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input NoteApproved: text is empty", nil)
	}
	c, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := crm.AddNote(ctx, c, req)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, "NoteApproved", err)
	}
	return emit("NoteAdded", out)
}
