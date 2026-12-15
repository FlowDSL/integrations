package nodes

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/accounting"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/xero"
	"github.com/flowdsl/integrations/xero/xerotest"
)

// accountingFake is an organisation's books that records what the nodes
// asked for.
type accountingFake struct {
	err      error
	docs     []packet.AccountingDocument
	contacts []packet.AccountingContact
	payments []packet.AccountingPayment

	docQ   accounting.DocumentQuery
	kind   string
	email  string
	limit  int
	payQ   accounting.PaymentQuery
	called int
}

func (f *accountingFake) Organisation() string { return "Novak Studio Ltd" }
func (f *accountingFake) Invoices(_ context.Context, q accounting.DocumentQuery) ([]packet.AccountingDocument, bool, error) {
	f.docQ, f.kind = q, "invoices"
	f.called++
	return f.docs, false, f.err
}
func (f *accountingFake) Bills(_ context.Context, q accounting.DocumentQuery) ([]packet.AccountingDocument, bool, error) {
	f.docQ, f.kind = q, "bills"
	f.called++
	return f.docs, true, f.err
}
func (f *accountingFake) ContactsByEmail(_ context.Context, email string, limit int) ([]packet.AccountingContact, error) {
	f.email, f.limit = email, limit
	f.called++
	return f.contacts, f.err
}
func (f *accountingFake) Payments(_ context.Context, q accounting.PaymentQuery) ([]packet.AccountingPayment, bool, error) {
	f.payQ = q
	f.called++
	return f.payments, false, f.err
}

func withAccounting(t *testing.T, f *accountingFake) {
	t.Helper()
	accounting.Register(fakeProvider, func(context.Context, connect.Account) (accounting.Reader, error) { return f, nil })
	old := clock
	clock = func() time.Time { return now }
	t.Cleanup(func() { clock = old })
}

const contactA = "aaaaaaaa-0000-4000-8000-000000000001"

func TestAccountingInvoices(t *testing.T) {
	f := &accountingFake{docs: []packet.AccountingDocument{
		{ID: "x1", Status: packet.DocumentOpen, AmountDue: eur("100.00"), Overdue: true},
		{ID: "x2", Status: packet.DocumentOpen, AmountDue: eur("5.50"), Overdue: true},
		{ID: "x3", Status: packet.DocumentOpen, AmountDue: packet.Money{Amount: "20.00", Currency: "GBP"}},
		{ID: "x4", Status: packet.DocumentPaid, AmountDue: eur("0.00")},
	}}
	withAccounting(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/accounting-invoices"], node.Settings{"overdueAfterDays": 3, "maxInvoices": 50})
	out, err := h.Handle(ctx, node.NewMockInput("AccountingInvoicesRequested", map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if f.kind != "invoices" || f.docQ.Status != packet.DocumentsOverdue || f.docQ.OverdueAfter != 72*time.Hour || f.docQ.Limit != 50 ||
		!f.docQ.Today.Equal(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("query %s %+v", f.kind, f.docQ)
	}
	data := asJSON(t, out.Packet("AccountingInvoices").Data())
	for _, want := range []string{`"due":[{"amount":"105.50","currency":"EUR"},{"amount":"20.00","currency":"GBP"}]`, `"organisation":"Novak Studio Ltd"`, `"status":"overdue"`} {
		if !strings.Contains(data, want) {
			t.Errorf("no %s in %s", want, data)
		}
	}
	if _, err := h.Handle(ctx, node.NewMockInput("AccountingInvoicesRequested", map[string]any{"contactId": contactA, "status": "any"})); err != nil || f.docQ.ContactID != contactA || f.docQ.Status != packet.DocumentsAny {
		t.Errorf("%v %+v", err, f.docQ)
	}
	calls := f.called
	for _, in := range []map[string]any{{"status": "due_soon"}, {"status": "paid"}, {"contactId": `x" OR 1==1`}, {"extra": 1}} {
		if _, err := h.Handle(ctx, node.NewMockInput("AccountingInvoicesRequested", in)); code(err) != node.ErrCodeValidation {
			t.Errorf("%v: %v", in, err)
		}
	}
	if f.called != calls {
		t.Error("a refused input reached the books")
	}
	if err := hs["flowdsl/accounting-invoices"].Init(node.Settings{"account": "p", "status": "due_soon"}); code(err) != node.ErrCodeValidation {
		t.Errorf("setting due_soon on invoices: %v", err)
	}
}

func TestAccountingBills(t *testing.T) {
	f := &accountingFake{}
	withAccounting(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/accounting-bills"], nil)
	out, err := h.Handle(ctx, node.NewMockInput("AccountingBillsRequested", map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if f.kind != "bills" || f.docQ.Status != packet.DocumentsDueSoon || f.docQ.DueWithin != 7*24*time.Hour || f.docQ.Limit != 100 {
		t.Errorf("query %+v", f.docQ)
	}
	if data := asJSON(t, out.Packet("AccountingBills").Data()); !strings.Contains(data, `"bills":[]`) || !strings.Contains(data, `"truncated":true`) || !strings.Contains(data, `"due":[]`) {
		t.Errorf("answer %s", data)
	}
}

func TestAccountingContactFind(t *testing.T) {
	f := &accountingFake{}
	withAccounting(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/accounting-contact-find"], nil)
	find := func(email string) (string, error) {
		out, err := h.Handle(ctx, node.NewMockInput("AccountingContactFindRequested", map[string]any{"email": email}))
		if err != nil {
			return "", err
		}
		return asJSON(t, out.Packet("AccountingContactsFound").Data()), nil
	}
	if got, err := find("mila@mail.example"); err != nil || !strings.Contains(got, `"match":"not_found"`) || !strings.Contains(got, `"contacts":[]`) || f.limit != 3 {
		t.Errorf("%s %v", got, err)
	}
	f.contacts = []packet.AccountingContact{{ID: contactA, Name: "Mila", Email: "mila@mail.example", Customer: true}, {ID: "b", Email: "mila@mail.example"}}
	if got, _ := find("mila@mail.example"); !strings.Contains(got, `"match":"several"`) {
		t.Errorf("several: %s", got)
	}
	if _, err := find("not an address"); code(err) != node.ErrCodeValidation {
		t.Errorf("bad address: %v", err)
	}
}

func TestAccountingPayments(t *testing.T) {
	f := &accountingFake{payments: []packet.AccountingPayment{{ID: "p1", Amount: eur("10.00")}, {ID: "p2", Amount: eur("2.50")}}}
	withAccounting(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/accounting-payments"], node.Settings{"lookbackDays": 30})
	out, err := h.Handle(ctx, node.NewMockInput("AccountingPaymentsRequested", map[string]any{"direction": "made"}))
	if err != nil {
		t.Fatal(err)
	}
	if f.payQ.Direction != packet.PaymentsMade || !f.payQ.Until.Equal(now) || !f.payQ.Since.Equal(now.AddDate(0, 0, -30)) || f.payQ.Limit != 100 {
		t.Errorf("query %+v", f.payQ)
	}
	if data := asJSON(t, out.Packet("AccountingPayments").Data()); !strings.Contains(data, `"total":[{"amount":"12.50","currency":"EUR"}]`) {
		t.Errorf("answer %s", data)
	}
	long := map[string]any{"since": now.AddDate(-2, 0, 0).Format(time.RFC3339)}
	if _, err := h.Handle(ctx, node.NewMockInput("AccountingPaymentsRequested", long)); code(err) != node.ErrCodeValidation {
		t.Errorf("two years: %v", err)
	}
}

// A provider error that means reconnect tells the host, as for the other
// kinds.
func TestAccountingNeedsReconnect(t *testing.T) {
	f := &accountingFake{err: &xero.MissingScopeError{Scope: xero.ScopeInvoices}}
	withAccounting(t, f)
	creds, hs := setup(t)
	h := initH(t, hs["flowdsl/accounting-bills"], nil)
	_, err := h.Handle(ctx, node.NewMockInput("AccountingBillsRequested", map[string]any{}))
	if code(err) != node.ErrCodePermanent || len(creds.invalid) != 1 {
		t.Errorf("%v %v", err, creds.invalid)
	}
	f.err = &xero.Error{Status: 429, RetryAfter: time.Second}
	if _, err := h.Handle(ctx, node.NewMockInput("AccountingBillsRequested", map[string]any{})); code(err) != node.ErrCodeRateLimited {
		t.Errorf("429: %v", err)
	}
}

// xeroCreds resolves one Xero organisation on the fake.
type xeroCreds struct {
	acct    connect.Account
	invalid int
}

func (c *xeroCreds) Account(context.Context, string) (connect.Account, error) { return c.acct, nil }
func (c *xeroCreds) Invalid(context.Context, string, error) error {
	c.invalid++
	return nil
}

// From the node through the xero client to a fake Xero: what a flow gets,
// and that nothing but GETs on the one organisation were sent.
func TestAccountingNodesOnFakeXero(t *testing.T) {
	const org = "11111111-1111-4111-8111-111111111111"
	f := xerotest.New("c", "s", "")
	defer f.Close()
	f.AddOrg(xerotest.Org{TenantID: org, Name: "Novak Studio Ltd",
		Contacts: []xerotest.Contact{{ID: contactA, Name: "Mila Novak", Email: "mila@mail.example", Customer: true}},
		Invoices: []xerotest.Invoice{
			{ID: "bbbbbbbb-0000-4000-8000-000000000001", Number: "INV-1", Type: "ACCREC", Status: "AUTHORISED", ContactID: contactA, Date: "2026-11-01", DueOn: "2026-11-20", Currency: "EUR", Total: "120", AmountDue: "120"},
		}})
	access, _ := f.Issue([]string{org}, []string{"offline_access", "accounting.invoices.read", "accounting.contacts.read"})
	accounting.Register(connect.Xero, func(_ context.Context, a connect.Account) (accounting.Reader, error) {
		return xero.New(a, xero.WithHTTPClient(f.Client))
	})
	t.Cleanup(func() {
		accounting.Register(connect.Xero, func(_ context.Context, a connect.Account) (accounting.Reader, error) { return xero.New(a) })
	})
	old := clock
	clock = func() time.Time { return now }
	defer func() { clock = old }()
	creds := &xeroCreds{acct: connect.Account{Provider: connect.Xero, Kind: connect.KindAccounting, AccessToken: access, TenantID: org, Address: "Novak Studio Ltd", APIURL: f.APIURL()}}
	hs := New(Deps{Credentials: creds})
	h := initH(t, hs["flowdsl/accounting-invoices"], nil)
	out, err := h.Handle(ctx, node.NewMockInput("AccountingInvoicesRequested", map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	data := asJSON(t, out.Packet("AccountingInvoices").Data())
	for _, want := range []string{`"number":"INV-1"`, `"contactEmail":"mila@mail.example"`, `"daysOverdue":17`, `"due":[{"amount":"120.00","currency":"EUR"}]`} {
		if !strings.Contains(data, want) {
			t.Errorf("no %s in %s", want, data)
		}
	}
	for _, r := range f.Requests {
		if !strings.HasPrefix(r, "GET ") {
			t.Errorf("sent %s", r)
		}
	}
	// Payments were not granted: the node says reconnect and tells the host.
	p := initH(t, hs["flowdsl/accounting-payments"], nil)
	_, err = p.Handle(ctx, node.NewMockInput("AccountingPaymentsRequested", map[string]any{}))
	var ne *node.NodeError
	if !errors.As(err, &ne) || creds.invalid != 1 {
		t.Errorf("payments without the scope: %v (invalid %d)", err, creds.invalid)
	}
}
