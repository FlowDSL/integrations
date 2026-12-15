package nodes

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/billing"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// billingFake is a billing account that records what the nodes asked for.
type billingFake struct {
	err       error
	invoices  []packet.BillingInvoice
	customers []packet.BillingCustomer
	payments  []packet.BillingPayment
	refunds   []packet.BillingRefund
	disputes  []packet.BillingDispute
	failures  []packet.PaymentFailure

	invQ     billing.InvoiceQuery
	email    string
	limit    int
	since    time.Time
	period   billing.Period
	customer string
}

func (f *billingFake) Livemode() bool { return false }
func (f *billingFake) Invoices(_ context.Context, q billing.InvoiceQuery) ([]packet.BillingInvoice, bool, error) {
	f.invQ = q
	return f.invoices, true, f.err
}
func (f *billingFake) CustomersByEmail(_ context.Context, email string, limit int) ([]packet.BillingCustomer, error) {
	f.email, f.limit = email, limit
	return f.customers, f.err
}
func (f *billingFake) Payments(_ context.Context, customerID string, since time.Time, limit int) ([]packet.BillingPayment, bool, error) {
	f.customer, f.since, f.limit = customerID, since, limit
	return f.payments, false, f.err
}
func (f *billingFake) Refunds(_ context.Context, p billing.Period) ([]packet.BillingRefund, bool, error) {
	f.period = p
	return f.refunds, false, f.err
}
func (f *billingFake) OpenDisputes(_ context.Context, p billing.Period) ([]packet.BillingDispute, bool, error) {
	f.period = p
	return f.disputes, false, f.err
}

// billingFailFake is a billingFake that can also list failed payments.
type billingFailFake struct{ *billingFake }

func (f billingFailFake) PaymentFailures(_ context.Context, p billing.Period) ([]packet.PaymentFailure, int, bool, error) {
	f.period = p
	return f.failures, 2, false, f.err
}

func withBilling(t *testing.T, f *billingFake) {
	t.Helper()
	billing.Register(fakeProvider, func(context.Context, connect.Account) (billing.Reader, error) { return f, nil })
	old := clock
	clock = func() time.Time { return now }
	t.Cleanup(func() { clock = old })
}

func eur(a string) packet.Money { return packet.Money{Amount: a, Currency: "EUR"} }

func TestBillingInvoices(t *testing.T) {
	f := &billingFake{invoices: []packet.BillingInvoice{
		{ID: "in_1", Status: packet.InvoiceOpen, AmountDue: eur("100.00"), AmountRemaining: eur("100.00"), Overdue: true},
		{ID: "in_2", Status: packet.InvoiceOpen, AmountDue: eur("20.00"), AmountRemaining: eur("5.50"), Overdue: true},
		{ID: "in_3", Status: packet.InvoiceOpen, AmountRemaining: packet.Money{Amount: "3000", Currency: "JPY"}},
		{ID: "in_4", Status: packet.InvoicePaid, AmountRemaining: eur("0.00")},
	}}
	withBilling(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/billing-invoices"], node.Settings{"overdueAfterDays": 3, "maxInvoices": 50})
	out, err := h.Handle(ctx, node.NewMockInput("InvoicesRequested", map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if f.invQ.Status != packet.InvoicesOverdue || f.invQ.OverdueAfter != 72*time.Hour || f.invQ.Limit != 50 || !f.invQ.Now.Equal(now) {
		t.Errorf("query %+v", f.invQ)
	}
	data := asJSON(t, out.Packet("Invoices").Data())
	for _, want := range []string{`"remaining":[{"amount":"105.50","currency":"EUR"},{"amount":"3000","currency":"JPY"}]`, `"truncated":true`, `"livemode":false`, `"status":"overdue"`} {
		if !strings.Contains(data, want) {
			t.Errorf("no %s in %s", want, data)
		}
	}
	// The packet asks for one customer's invoices of any status.
	if _, err := h.Handle(ctx, node.NewMockInput("InvoicesRequested", map[string]any{"customerId": "cus_1", "status": "any"})); err != nil || f.invQ.CustomerID != "cus_1" || f.invQ.Status != packet.InvoicesAny {
		t.Errorf("%v %+v", err, f.invQ)
	}
	if _, err := h.Handle(ctx, node.NewMockInput("InvoicesRequested", map[string]any{"status": "paid"})); code(err) != node.ErrCodeValidation {
		t.Errorf("status paid: %v", err)
	}
	if err := hs["flowdsl/billing-invoices"].Init(node.Settings{"account": "p", "status": "draft"}); code(err) != node.ErrCodeValidation {
		t.Errorf("setting draft: %v", err)
	}
}

func TestBillingCustomerFind(t *testing.T) {
	f := &billingFake{}
	withBilling(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/billing-customer-find"], nil)
	find := func(email string) (string, error) {
		out, err := h.Handle(ctx, node.NewMockInput("CustomerFindRequested", map[string]any{"email": email}))
		if err != nil {
			return "", err
		}
		return asJSON(t, out.Packet("CustomersFound").Data()), nil
	}
	if got, _ := find("mila@mail.example"); !strings.Contains(got, `"match":"not_found"`) || !strings.Contains(got, `"customers":[]`) || f.limit != 3 {
		t.Errorf("none: %s", got)
	}
	f.customers = []packet.BillingCustomer{{ID: "cus_1", Email: "mila@mail.example"}}
	if got, _ := find("mila@mail.example"); !strings.Contains(got, `"match":"found"`) {
		t.Errorf("one: %s", got)
	}
	f.customers = append(f.customers, packet.BillingCustomer{ID: "cus_2", Email: "mila@mail.example"})
	if got, _ := find("mila@mail.example"); !strings.Contains(got, `"match":"several"`) {
		t.Errorf("two: %s", got)
	}
	if _, err := find("not an address"); code(err) != node.ErrCodeValidation {
		t.Errorf("bad email: %v", err)
	}
}

func TestBillingPaymentsRecent(t *testing.T) {
	f := &billingFake{payments: []packet.BillingPayment{{ID: "ch_1", Amount: eur("50.00"), Refunded: eur("0.00"), Status: packet.PaymentSucceeded, CreatedAt: now}}}
	withBilling(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/billing-payments-recent"], node.Settings{"lookbackDays": 30})
	out, err := h.Handle(ctx, node.NewMockInput("PaymentsRequested", map[string]any{"customerId": "cus_1"}))
	if err != nil || f.customer != "cus_1" || !f.since.Equal(now.Add(-30*24*time.Hour)) || f.limit != 10 {
		t.Fatalf("%v %+v", err, f)
	}
	if data := asJSON(t, out.Packet("Payments").Data()); !strings.Contains(data, `"id":"ch_1"`) {
		t.Errorf("%s", data)
	}
	if _, err := h.Handle(ctx, node.NewMockInput("PaymentsRequested", map[string]any{"customerId": ""})); code(err) != node.ErrCodeValidation {
		t.Errorf("no customer: %v", err)
	}
	if _, err := h.Handle(ctx, node.NewMockInput("PaymentsRequested", map[string]any{"customerId": "cus_1", "since": now.Add(-400 * 24 * time.Hour)})); code(err) != node.ErrCodeValidation {
		t.Errorf("since too old: %v", err)
	}
}

func TestBillingRefundsList(t *testing.T) {
	f := &billingFake{refunds: []packet.BillingRefund{
		{ID: "re_1", Amount: eur("20.00"), Status: packet.RefundSucceeded},
		{ID: "re_2", Amount: eur("3.00"), Status: packet.RefundSucceeded},
		{ID: "re_3", Amount: packet.Money{Amount: "7.00", Currency: "USD"}, Status: packet.RefundFailed},
		{ID: "re_4", Amount: eur("1.00"), Status: packet.RefundRequiresAction},
		{ID: "re_5", Amount: eur("1.00"), Status: packet.RefundPending},
	}}
	withBilling(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/billing-refunds-list"], nil)
	out, err := h.Handle(ctx, node.NewMockInput("BillingPeriodRequested", map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if !f.period.Until.Equal(now) || !f.period.Since.Equal(now.Add(-30*24*time.Hour)) || f.period.Limit != 100 {
		t.Errorf("period %+v", f.period)
	}
	data := asJSON(t, out.Packet("Refunds").Data())
	if !strings.Contains(data, `"needsAttention":2`) || !strings.Contains(data, `"succeeded":[{"amount":"23.00","currency":"EUR"}]`) {
		t.Errorf("%s", data)
	}
	if _, err := h.Handle(ctx, node.NewMockInput("BillingPeriodRequested", map[string]any{"since": now, "until": now.Add(-time.Hour)})); code(err) != node.ErrCodeValidation {
		t.Errorf("backwards: %v", err)
	}
}

func TestBillingDisputesOpen(t *testing.T) {
	f := &billingFake{disputes: []packet.BillingDispute{{ID: "dp_1", Amount: eur("50.00"), Status: "needs_response", NeedsResponse: true, CreatedAt: now}}}
	withBilling(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/billing-disputes-open"], nil)
	out, err := h.Handle(ctx, node.NewMockInput("BillingPeriodRequested", map[string]any{}))
	if err != nil || !f.period.Since.Equal(now.Add(-120*24*time.Hour)) || f.period.Limit != 50 {
		t.Fatalf("%v %+v", err, f.period)
	}
	if data := asJSON(t, out.Packet("OpenDisputes").Data()); !strings.Contains(data, `"needsResponse":true`) {
		t.Errorf("%s", data)
	}
}

func TestBillingWriteAccessAsksToReconnect(t *testing.T) {
	f := &billingFake{err: fmtWrap(billing.ErrWriteAccess)}
	withBilling(t, f)
	creds, hs := setup(t)
	h := initH(t, hs["flowdsl/billing-invoices"], nil)
	_, err := h.Handle(ctx, node.NewMockInput("InvoicesRequested", map[string]any{}))
	if code(err) != node.ErrCodePermanent || len(creds.invalid) != 1 || !strings.Contains(err.Error(), "read-only key") {
		t.Errorf("%v, invalid %v", err, creds.invalid)
	}
}

func fmtWrap(err error) error {
	return errors.Join(errors.New("stripe: the key may change Charges"), err)
}

// stripeCreds hands the nodes a real stripe account with the given key.
type stripeCreds struct {
	fakeCreds
	key string
}

func (s *stripeCreds) Account(_ context.Context, id string) (connect.Account, error) {
	return connect.Account{ProfileID: id, Kind: connect.KindBilling, Provider: connect.Stripe, AccessToken: s.key}, nil
}

func TestBillingRefusesASecretKeyBeforeAnyRequest(t *testing.T) {
	creds := &stripeCreds{key: "sk_live_madeUpSecretKey"}
	hs := New(Deps{Credentials: creds})
	h := initH(t, hs["flowdsl/billing-refunds-list"], nil)
	_, err := h.Handle(ctx, node.NewMockInput("BillingPeriodRequested", map[string]any{}))
	if code(err) != node.ErrCodePermanent || len(creds.invalid) != 1 {
		t.Errorf("%v, invalid %v", err, creds.invalid)
	}
	if strings.Contains(err.Error(), "madeUpSecretKey") {
		t.Errorf("error carries the key: %v", err)
	}
}

func TestBillingDefaultsMatchManifests(t *testing.T) {
	_, hs := setup(t)
	def := map[string]map[string]any{}
	for _, m := range manifests(t) {
		def[m.ID] = map[string]any{}
		for k, p := range m.SettingsSchema.Properties {
			def[m.ID][k] = p.Default
		}
	}
	days := func(d time.Duration) float64 { return d.Hours() / 24 }
	inv := initH(t, hs["flowdsl/billing-invoices"], nil).(*BillingInvoices)
	if d := def["flowdsl/billing-invoices"]; inv.status != d["status"] || days(inv.overdueAfter) != d["overdueAfterDays"] || float64(inv.max) != d["maxInvoices"] {
		t.Errorf("billing-invoices %+v, manifest %v", inv, d)
	}
	cf := initH(t, hs["flowdsl/billing-customer-find"], nil).(*BillingCustomerFind)
	if d := def["flowdsl/billing-customer-find"]; float64(cf.max) != d["maxCustomers"] {
		t.Errorf("billing-customer-find %+v, manifest %v", cf, d)
	}
	pr := initH(t, hs["flowdsl/billing-payments-recent"], nil).(*BillingPaymentsRecent)
	if d := def["flowdsl/billing-payments-recent"]; days(pr.lookback) != d["lookbackDays"] || float64(pr.max) != d["maxPayments"] {
		t.Errorf("billing-payments-recent %+v, manifest %v", pr, d)
	}
	rl := initH(t, hs["flowdsl/billing-refunds-list"], nil).(*BillingRefundsList)
	if d := def["flowdsl/billing-refunds-list"]; days(rl.lookback) != d["lookbackDays"] || float64(rl.max) != d["maxRefunds"] {
		t.Errorf("billing-refunds-list %+v, manifest %v", rl, d)
	}
	pf := initH(t, hs["flowdsl/billing-payment-failures"], nil).(*BillingPaymentFailures)
	if d := def["flowdsl/billing-payment-failures"]; days(pf.lookback) != d["lookbackDays"] || pf.settle.Hours() != d["settleHours"] || float64(pf.max) != d["maxFailures"] {
		t.Errorf("billing-payment-failures %+v, manifest %v", pf, d)
	}
	do := initH(t, hs["flowdsl/billing-disputes-open"], nil).(*BillingDisputesOpen)
	if d := def["flowdsl/billing-disputes-open"]; days(do.lookback) != d["lookbackDays"] || float64(do.max) != d["maxDisputes"] {
		t.Errorf("billing-disputes-open %+v, manifest %v", do, d)
	}
}

func TestBillingPaymentFailures(t *testing.T) {
	f := &billingFake{failures: []packet.PaymentFailure{{ChargeID: "ch_1", Locales: []string{"de"}, Amount: eur("29.00"), FailedAt: now.Add(-30 * time.Hour), Attempts: 2, Reason: packet.FailInsufficientFunds, Renewal: true}}}
	billing.Register(fakeProvider, func(context.Context, connect.Account) (billing.Reader, error) { return billingFailFake{f}, nil })
	old := clock
	clock = func() time.Time { return now }
	t.Cleanup(func() { clock = old })
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/billing-payment-failures"], map[string]any{"settleHours": 24})
	since, until := now.Add(-time.Hour), now
	out, err := h.Handle(ctx, node.NewMockInput("BillingPeriodRequested", map[string]any{"since": since, "until": until}))
	if err != nil {
		t.Fatal(err)
	}
	if !f.period.Since.Equal(since.Add(-24*time.Hour)) || !f.period.Until.Equal(until.Add(-24*time.Hour)) || f.period.Limit != 20 {
		t.Errorf("period %+v: settleHours moves it back a day", f.period)
	}
	data := asJSON(t, out.Packet("PaymentFailures").Data())
	if !strings.Contains(data, `"reason":"insufficient_funds"`) || !strings.Contains(data, `"recovered":2`) || !strings.Contains(data, `"renewal":true`) {
		t.Errorf("%s", data)
	}
	if _, err := initH(t, hs["flowdsl/billing-payment-failures"], nil).Handle(ctx, node.NewMockInput("BillingPeriodRequested", map[string]any{})); err != nil || !f.period.Since.Equal(now.Add(-7*24*time.Hour)) {
		t.Errorf("default lookback: %v %+v", err, f.period)
	}
}

func TestBillingPaymentFailuresNeedsAProviderThatLists(t *testing.T) {
	withBilling(t, &billingFake{})
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/billing-payment-failures"], nil)
	if _, err := h.Handle(ctx, node.NewMockInput("BillingPeriodRequested", map[string]any{})); code(err) != node.ErrCodePermanent {
		t.Errorf("%v", err)
	}
}
