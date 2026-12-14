package nodes

import (
	"context"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/accounting"
	"github.com/flowdsl/integrations/billing"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"

	// The accounting provider registers itself for its account provider name.
	_ "github.com/flowdsl/integrations/xero"
)

// The accounting nodes read an accounting-account (Xero): one
// organisation's books. None of them writes: there is no accounting node
// that creates, approves, changes, pays, voids, emails or deletes anything.

type accountingNode struct {
	deps    Deps
	account string
}

func (b *accountingNode) open(ctx context.Context) (accounting.Reader, error) {
	a, err := resolve(ctx, b.deps, b.account)
	if err != nil {
		return nil, err
	}
	r, err := accounting.Open(ctx, a)
	if err != nil {
		return nil, b.fail(ctx, err)
	}
	return r, nil
}

func (b *accountingNode) fail(ctx context.Context, err error) error {
	return classify(ctx, b.deps, b.account, err)
}

// today is the date due dates are compared with (UTC).
func today() time.Time {
	n := clock().UTC()
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
}

func checkContactID(port, id string) error {
	if id != "" && !isUUID(id) {
		return node.NewNodeError(node.ErrCodeValidation, "input "+port+": contactId is not a contact id", nil)
	}
	return nil
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// due sums what is still due on the open documents, per currency.
func due(list []packet.AccountingDocument) []packet.Money {
	var left []packet.Money
	for _, d := range list {
		if d.Status == packet.DocumentOpen {
			left = append(left, d.AmountDue)
		}
	}
	return billing.Sum(left)
}

// AccountingInvoices is flowdsl/accounting-invoices:
// AccountingInvoicesRequested → AccountingInvoices. Sales invoices only.
type AccountingInvoices struct {
	accountingNode
	status       string
	overdueAfter time.Duration
	max          int
}

func (*AccountingInvoices) NodeID() string      { return "flowdsl/accounting-invoices" }
func (*AccountingInvoices) OperationID() string { return "accounting_invoices" }

func invoicesStatus(s string) bool {
	return s == packet.DocumentsOpen || s == packet.DocumentsOverdue || s == packet.DocumentsAny
}

func (h *AccountingInvoices) Init(s node.Settings) (err error) {
	h.status = s.GetStringOr("status", packet.DocumentsOverdue)
	if !invoicesStatus(h.status) {
		return node.NewNodeError(node.ErrCodeValidation, `setting "status" must be overdue, open or any`, nil)
	}
	days, err := intSetting(s, "overdueAfterDays", 0, 0, 90)
	if err != nil {
		return err
	}
	h.overdueAfter = time.Duration(days) * day
	if h.max, err = intSetting(s, "maxInvoices", 100, 1, accounting.MaxDocuments); err != nil {
		return err
	}
	h.account, err = account(s)
	return err
}

func (h *AccountingInvoices) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.AccountingInvoicesRequested](in, "AccountingInvoicesRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	status := h.status
	if req.Status != "" {
		if !invoicesStatus(req.Status) {
			return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input AccountingInvoicesRequested: status must be overdue, open or any", nil)
		}
		status = req.Status
	}
	if err := checkContactID("AccountingInvoicesRequested", req.ContactID); err != nil {
		return node.NodeOutput{}, err
	}
	r, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	list, truncated, err := r.Invoices(ctx, accounting.DocumentQuery{ContactID: req.ContactID, Status: status, OverdueAfter: h.overdueAfter, Limit: h.max, Today: today()})
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	if list == nil {
		list = []packet.AccountingDocument{}
	}
	return emit("AccountingInvoices", packet.AccountingInvoices{CheckedAt: clock().UTC(), Organisation: r.Organisation(), Status: status, Invoices: list, Due: due(list), Truncated: truncated})
}

// AccountingBills is flowdsl/accounting-bills:
// AccountingBillsRequested → AccountingBills.
type AccountingBills struct {
	accountingNode
	status       string
	overdueAfter time.Duration
	dueWithin    time.Duration
	max          int
}

func (*AccountingBills) NodeID() string      { return "flowdsl/accounting-bills" }
func (*AccountingBills) OperationID() string { return "accounting_bills" }

func billsStatus(s string) bool { return invoicesStatus(s) || s == packet.DocumentsDueSoon }

func (h *AccountingBills) Init(s node.Settings) (err error) {
	h.status = s.GetStringOr("status", packet.DocumentsDueSoon)
	if !billsStatus(h.status) {
		return node.NewNodeError(node.ErrCodeValidation, `setting "status" must be due_soon, overdue, open or any`, nil)
	}
	days, err := intSetting(s, "overdueAfterDays", 0, 0, 90)
	if err != nil {
		return err
	}
	h.overdueAfter = time.Duration(days) * day
	if days, err = intSetting(s, "dueWithinDays", 7, 0, 90); err != nil {
		return err
	}
	h.dueWithin = time.Duration(days) * day
	if h.max, err = intSetting(s, "maxBills", 100, 1, accounting.MaxDocuments); err != nil {
		return err
	}
	h.account, err = account(s)
	return err
}

func (h *AccountingBills) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.AccountingBillsRequested](in, "AccountingBillsRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	status := h.status
	if req.Status != "" {
		if !billsStatus(req.Status) {
			return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input AccountingBillsRequested: status must be due_soon, overdue, open or any", nil)
		}
		status = req.Status
	}
	if err := checkContactID("AccountingBillsRequested", req.ContactID); err != nil {
		return node.NodeOutput{}, err
	}
	r, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	list, truncated, err := r.Bills(ctx, accounting.DocumentQuery{ContactID: req.ContactID, Status: status, OverdueAfter: h.overdueAfter, DueWithin: h.dueWithin, Limit: h.max, Today: today()})
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	if list == nil {
		list = []packet.AccountingDocument{}
	}
	return emit("AccountingBills", packet.AccountingBills{CheckedAt: clock().UTC(), Organisation: r.Organisation(), Status: status, Bills: list, Due: due(list), Truncated: truncated})
}

// AccountingContactFind is flowdsl/accounting-contact-find:
// AccountingContactFindRequested → AccountingContactsFound.
type AccountingContactFind struct {
	accountingNode
	max int
}

func (*AccountingContactFind) NodeID() string      { return "flowdsl/accounting-contact-find" }
func (*AccountingContactFind) OperationID() string { return "accounting_contact_find" }

func (h *AccountingContactFind) Init(s node.Settings) (err error) {
	if h.max, err = intSetting(s, "maxContacts", 3, 1, accounting.MaxContacts); err != nil {
		return err
	}
	h.account, err = account(s)
	return err
}

func (h *AccountingContactFind) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.AccountingContactFindRequested](in, "AccountingContactFindRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	email := shop.NormalizeEmail(req.Email)
	if email == "" {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input AccountingContactFindRequested: email is not an email address", nil)
	}
	r, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	found, err := r.ContactsByEmail(ctx, email, h.max)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	out := packet.AccountingContactsFound{Match: packet.CustomerFound, Organisation: r.Organisation(), Contacts: found}
	switch {
	case len(found) == 0:
		out.Match, out.Contacts = packet.CustomerNotFound, []packet.AccountingContact{}
	case len(found) > 1:
		out.Match = packet.CustomerSeveral
	}
	return emit("AccountingContactsFound", out)
}

// AccountingPayments is flowdsl/accounting-payments:
// AccountingPaymentsRequested → AccountingPayments.
type AccountingPayments struct {
	accountingNode
	direction string
	lookback  time.Duration
	max       int
}

func (*AccountingPayments) NodeID() string      { return "flowdsl/accounting-payments" }
func (*AccountingPayments) OperationID() string { return "accounting_payments" }

func direction(s string) bool { return s == packet.PaymentsReceived || s == packet.PaymentsMade }

func (h *AccountingPayments) Init(s node.Settings) (err error) {
	h.direction = s.GetStringOr("direction", packet.PaymentsReceived)
	if !direction(h.direction) {
		return node.NewNodeError(node.ErrCodeValidation, `setting "direction" must be received or made`, nil)
	}
	days, err := intSetting(s, "lookbackDays", 7, 1, 366)
	if err != nil {
		return err
	}
	h.lookback = time.Duration(days) * day
	if h.max, err = intSetting(s, "maxPayments", 100, 1, accounting.MaxPayments); err != nil {
		return err
	}
	h.account, err = account(s)
	return err
}

func (h *AccountingPayments) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.AccountingPaymentsRequested](in, "AccountingPaymentsRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	dir := h.direction
	if req.Direction != "" {
		if !direction(req.Direction) {
			return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input AccountingPaymentsRequested: direction must be received or made", nil)
		}
		dir = req.Direction
	}
	if err := checkContactID("AccountingPaymentsRequested", req.ContactID); err != nil {
		return node.NodeOutput{}, err
	}
	now := clock().UTC()
	until := now
	if req.Until != nil {
		until = req.Until.UTC()
	}
	since := until.Add(-h.lookback)
	if req.Since != nil {
		since = req.Since.UTC()
	}
	if !since.Before(until) || until.Sub(since) > accounting.MaxPeriod {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input AccountingPaymentsRequested: since must be before until, at most a year apart", nil)
	}
	r, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	list, truncated, err := r.Payments(ctx, accounting.PaymentQuery{Direction: dir, ContactID: req.ContactID, Since: since, Until: until, Limit: h.max})
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	if list == nil {
		list = []packet.AccountingPayment{}
	}
	amounts := make([]packet.Money, 0, len(list))
	for _, p := range list {
		amounts = append(amounts, p.Amount)
	}
	return emit("AccountingPayments", packet.AccountingPayments{CheckedAt: now, Organisation: r.Organisation(), Direction: dir, Since: since, Until: until,
		Payments: list, Total: billing.Sum(amounts), Truncated: truncated})
}
