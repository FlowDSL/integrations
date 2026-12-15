package nodes

import (
	"context"
	"errors"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/billing"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"

	// The billing provider registers itself for its account provider name.
	_ "github.com/flowdsl/integrations/stripe"
)

// The billing nodes read a billing-account (Stripe). None of them writes:
// there is no billing node that creates, changes, refunds, pays, cancels
// or sends anything, so no money moves through a flow.

const day = 24 * time.Hour

type billingNode struct {
	deps    Deps
	account string
}

func (b *billingNode) open(ctx context.Context) (billing.Reader, error) {
	a, err := resolve(ctx, b.deps, b.account)
	if err != nil {
		return nil, err
	}
	r, err := billing.Open(ctx, a)
	if err != nil {
		return nil, b.fail(ctx, err)
	}
	return r, nil
}

func (b *billingNode) fail(ctx context.Context, err error) error {
	if errors.Is(err, billing.ErrWriteAccess) {
		if b.deps.Credentials != nil {
			_ = b.deps.Credentials.Invalid(ctx, b.account, err)
		}
		return node.NewNodeError(node.ErrCodePermanent, "the billing key can change the account; connect it again with a read-only key", err)
	}
	return classify(ctx, b.deps, b.account, err)
}

// period reads a BillingPeriodRequested: [since, until), since defaulting
// to until minus the lookback.
func (b *billingNode) period(in node.NodeInput, lookback time.Duration) (time.Time, time.Time, error) {
	req, err := decode[packet.BillingPeriodRequested](in, "BillingPeriodRequested")
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	until := clock().UTC()
	if req.Until != nil {
		until = req.Until.UTC()
	}
	since := until.Add(-lookback)
	if req.Since != nil {
		since = req.Since.UTC()
	}
	if !since.Before(until) {
		return time.Time{}, time.Time{}, node.NewNodeError(node.ErrCodeValidation, "input BillingPeriodRequested: since must be before until", nil)
	}
	if until.Sub(since) > 366*day {
		return time.Time{}, time.Time{}, node.NewNodeError(node.ErrCodeValidation, "input BillingPeriodRequested: the period is longer than a year", nil)
	}
	return since, until, nil
}

// BillingInvoices is flowdsl/billing-invoices: InvoicesRequested →
// Invoices. Open, overdue, or any but drafts; one customer's or all.
type BillingInvoices struct {
	billingNode
	status       string
	overdueAfter time.Duration
	max          int
}

func (*BillingInvoices) NodeID() string      { return "flowdsl/billing-invoices" }
func (*BillingInvoices) OperationID() string { return "billing_invoices" }

func invoiceStatus(s string) bool {
	return s == packet.InvoicesOpen || s == packet.InvoicesOverdue || s == packet.InvoicesAny
}

func (h *BillingInvoices) Init(s node.Settings) (err error) {
	h.status = s.GetStringOr("status", packet.InvoicesOverdue)
	if !invoiceStatus(h.status) {
		return node.NewNodeError(node.ErrCodeValidation, `setting "status" must be open, overdue or any`, nil)
	}
	days, err := intSetting(s, "overdueAfterDays", 0, 0, 90)
	if err != nil {
		return err
	}
	h.overdueAfter = time.Duration(days) * day
	if h.max, err = intSetting(s, "maxInvoices", 100, 1, billing.MaxInvoices); err != nil {
		return err
	}
	h.account, err = account(s)
	return err
}

func (h *BillingInvoices) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.InvoicesRequested](in, "InvoicesRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	status := h.status
	if req.Status != "" {
		if !invoiceStatus(req.Status) {
			return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input InvoicesRequested: status must be open, overdue or any", nil)
		}
		status = req.Status
	}
	r, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	now := clock().UTC()
	list, truncated, err := r.Invoices(ctx, billing.InvoiceQuery{CustomerID: req.CustomerID, Status: status, OverdueAfter: h.overdueAfter, Limit: h.max, Now: now})
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	var left []packet.Money
	for _, inv := range list {
		if inv.Status == packet.InvoiceOpen {
			left = append(left, inv.AmountRemaining)
		}
	}
	if list == nil {
		list = []packet.BillingInvoice{}
	}
	return emit("Invoices", packet.Invoices{CheckedAt: now, Livemode: r.Livemode(), Status: status, Invoices: list, Remaining: billing.Sum(left), Truncated: truncated})
}

// BillingCustomerFind is flowdsl/billing-customer-find:
// CustomerFindRequested → CustomersFound.
type BillingCustomerFind struct {
	billingNode
	max int
}

func (*BillingCustomerFind) NodeID() string      { return "flowdsl/billing-customer-find" }
func (*BillingCustomerFind) OperationID() string { return "billing_customer_find" }

func (h *BillingCustomerFind) Init(s node.Settings) (err error) {
	if h.max, err = intSetting(s, "maxCustomers", 3, 1, billing.MaxCustomers); err != nil {
		return err
	}
	h.account, err = account(s)
	return err
}

func (h *BillingCustomerFind) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.CustomerFindRequested](in, "CustomerFindRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	email := shop.NormalizeEmail(req.Email)
	if email == "" {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input CustomerFindRequested: email is not an email address", nil)
	}
	r, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	found, err := r.CustomersByEmail(ctx, req.Email, h.max)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	out := packet.CustomersFound{Match: packet.CustomerFound, Livemode: r.Livemode(), Customers: found}
	switch {
	case len(found) == 0:
		out.Match, out.Customers = packet.CustomerNotFound, []packet.BillingCustomer{}
	case len(found) > 1:
		out.Match = packet.CustomerSeveral
	}
	return emit("CustomersFound", out)
}

// BillingPaymentsRecent is flowdsl/billing-payments-recent:
// PaymentsRequested → Payments.
type BillingPaymentsRecent struct {
	billingNode
	lookback time.Duration
	max      int
}

func (*BillingPaymentsRecent) NodeID() string      { return "flowdsl/billing-payments-recent" }
func (*BillingPaymentsRecent) OperationID() string { return "billing_payments_recent" }

func (h *BillingPaymentsRecent) Init(s node.Settings) (err error) {
	days, err := intSetting(s, "lookbackDays", 90, 1, 365)
	if err != nil {
		return err
	}
	h.lookback = time.Duration(days) * day
	if h.max, err = intSetting(s, "maxPayments", 10, 1, billing.MaxPayments); err != nil {
		return err
	}
	h.account, err = account(s)
	return err
}

func (h *BillingPaymentsRecent) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.PaymentsRequested](in, "PaymentsRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if req.CustomerID == "" {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input PaymentsRequested: customerId is required", nil)
	}
	now := clock().UTC()
	since := now.Add(-h.lookback)
	if req.Since != nil {
		since = req.Since.UTC()
	}
	if !since.Before(now) || now.Sub(since) > 366*day {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input PaymentsRequested: since must be in the last year", nil)
	}
	r, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	list, truncated, err := r.Payments(ctx, req.CustomerID, since, h.max)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	if list == nil {
		list = []packet.BillingPayment{}
	}
	return emit("Payments", packet.Payments{CheckedAt: now, Livemode: r.Livemode(), CustomerID: req.CustomerID, Since: since, Payments: list, Truncated: truncated})
}

// BillingRefundsList is flowdsl/billing-refunds-list:
// BillingPeriodRequested → Refunds. It never refunds.
type BillingRefundsList struct {
	billingNode
	lookback time.Duration
	max      int
}

func (*BillingRefundsList) NodeID() string      { return "flowdsl/billing-refunds-list" }
func (*BillingRefundsList) OperationID() string { return "billing_refunds_list" }

func (h *BillingRefundsList) Init(s node.Settings) (err error) {
	days, err := intSetting(s, "lookbackDays", 30, 1, 180)
	if err != nil {
		return err
	}
	h.lookback = time.Duration(days) * day
	if h.max, err = intSetting(s, "maxRefunds", 100, 1, billing.MaxRefunds); err != nil {
		return err
	}
	h.account, err = account(s)
	return err
}

func (h *BillingRefundsList) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	since, until, err := h.period(in, h.lookback)
	if err != nil {
		return node.NodeOutput{}, err
	}
	r, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	list, truncated, err := r.Refunds(ctx, billing.Period{Since: since, Until: until, Limit: h.max})
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	out := packet.Refunds{CheckedAt: clock().UTC(), Livemode: r.Livemode(), Since: since, Until: until, Refunds: list, Truncated: truncated}
	var done []packet.Money
	for _, rf := range list {
		switch rf.Status {
		case packet.RefundSucceeded:
			done = append(done, rf.Amount)
		case packet.RefundRequiresAction, packet.RefundFailed:
			out.NeedsAttention++
		}
	}
	out.Succeeded = billing.Sum(done)
	if out.Refunds == nil {
		out.Refunds = []packet.BillingRefund{}
	}
	return emit("Refunds", out)
}

// BillingDisputesOpen is flowdsl/billing-disputes-open:
// BillingPeriodRequested → OpenDisputes. It never answers a dispute.
type BillingDisputesOpen struct {
	billingNode
	lookback time.Duration
	max      int
}

func (*BillingDisputesOpen) NodeID() string      { return "flowdsl/billing-disputes-open" }
func (*BillingDisputesOpen) OperationID() string { return "billing_disputes_open" }

func (h *BillingDisputesOpen) Init(s node.Settings) (err error) {
	days, err := intSetting(s, "lookbackDays", 120, 1, 365)
	if err != nil {
		return err
	}
	h.lookback = time.Duration(days) * day
	if h.max, err = intSetting(s, "maxDisputes", 50, 1, billing.MaxDisputes); err != nil {
		return err
	}
	h.account, err = account(s)
	return err
}

func (h *BillingDisputesOpen) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	since, until, err := h.period(in, h.lookback)
	if err != nil {
		return node.NodeOutput{}, err
	}
	r, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	list, truncated, err := r.OpenDisputes(ctx, billing.Period{Since: since, Until: until, Limit: h.max})
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	if list == nil {
		list = []packet.BillingDispute{}
	}
	return emit("OpenDisputes", packet.OpenDisputes{CheckedAt: clock().UTC(), Livemode: r.Livemode(), Since: since, Disputes: list, Truncated: truncated})
}

// BillingPaymentFailures is flowdsl/billing-payment-failures:
// BillingPeriodRequested → PaymentFailures. The payments whose latest
// attempt failed in the period and have not succeeded since, with why in
// plain categories, the customer's name, email and languages, and for a
// renewal its invoice. It never retries, charges or sends anything.
type BillingPaymentFailures struct {
	billingNode
	lookback time.Duration
	settle   time.Duration
	max      int
}

func (*BillingPaymentFailures) NodeID() string      { return "flowdsl/billing-payment-failures" }
func (*BillingPaymentFailures) OperationID() string { return "billing_payment_failures" }

func (h *BillingPaymentFailures) Init(s node.Settings) (err error) {
	days, err := intSetting(s, "lookbackDays", 7, 1, 60)
	if err != nil {
		return err
	}
	h.lookback = time.Duration(days) * day
	hours, err := intSetting(s, "settleHours", 0, 0, 72)
	if err != nil {
		return err
	}
	h.settle = time.Duration(hours) * time.Hour
	if h.max, err = intSetting(s, "maxFailures", 20, 1, billing.MaxFailures); err != nil {
		return err
	}
	h.account, err = account(s)
	return err
}

func (h *BillingPaymentFailures) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	since, until, err := h.period(in, h.lookback)
	if err != nil {
		return node.NodeOutput{}, err
	}
	// settleHours moves the whole period back, so a failure is looked at
	// once, when it is that old, and a retry has had that long to succeed.
	since, until = since.Add(-h.settle), until.Add(-h.settle)
	r, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	fr, ok := r.(billing.FailureReader)
	if !ok {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodePermanent, "this billing account's provider can't list failed payments", nil)
	}
	list, recovered, truncated, err := fr.PaymentFailures(ctx, billing.Period{Since: since, Until: until, Limit: h.max})
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	if list == nil {
		list = []packet.PaymentFailure{}
	}
	return emit("PaymentFailures", packet.PaymentFailures{CheckedAt: clock().UTC(), Livemode: r.Livemode(), Since: since, Until: until, Failures: list, Recovered: recovered, Truncated: truncated})
}
