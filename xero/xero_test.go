package xero_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/accounting"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/oauth"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/xero"
	"github.com/flowdsl/integrations/xero/xerotest"
)

const (
	orgA  = "11111111-1111-4111-8111-111111111111"
	orgB  = "22222222-2222-4222-8222-222222222222"
	mila  = "aaaaaaaa-0000-4000-8000-000000000001"
	acme  = "aaaaaaaa-0000-4000-8000-000000000002"
	paper = "aaaaaaaa-0000-4000-8000-000000000003"
)

var allRead = []string{"offline_access", "accounting.invoices.read", "accounting.contacts.read", "accounting.payments.read"}

func id(n int) string {
	return "bbbbbbbb-0000-4000-8000-" + strings.Repeat("0", 12-len(itoa(n))) + itoa(n)
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func fake(t *testing.T) *xerotest.Fake {
	t.Helper()
	f := xerotest.New("client-1", "secret-1", "https://coded.example/connect/xero/callback")
	t.Cleanup(f.Close)
	f.AddOrg(xerotest.Org{TenantID: orgA, Name: "Novak Studio Ltd",
		Contacts: []xerotest.Contact{
			{ID: mila, Name: "Mila Novak", Email: "Mila.Novak@mail.example", Customer: true},
			{ID: acme, Name: "Acme Supplies", Email: "accounts@acme.example", Supplier: true},
			{ID: paper, Name: "Old Paper Co", Email: "mila.novak@mail.example", Status: "ARCHIVED"},
		},
		Invoices: []xerotest.Invoice{
			{ID: id(1), Number: "INV-001", Reference: "PO 77", Type: "ACCREC", Status: "AUTHORISED", ContactID: mila, Date: "2026-11-01", DueOn: "2026-11-15", Currency: "EUR", Total: "1210.00", AmountDue: "1210.00", AmountPaid: "0.00"},
			{ID: id(2), Number: "INV-002", Type: "ACCREC", Status: "AUTHORISED", ContactID: mila, Date: "2026-12-01", DueOn: "2026-12-12", Currency: "EUR", Total: "300.00", AmountDue: "100.00", AmountPaid: "200.00"},
			{ID: id(3), Number: "INV-003", Type: "ACCREC", Status: "AUTHORISED", ContactID: mila, Date: "2026-12-10", DueOn: "2027-01-10", Currency: "GBP", Total: "50.5", AmountDue: "50.5"},
			{ID: id(4), Number: "INV-004", Type: "ACCREC", Status: "PAID", ContactID: mila, Date: "2026-10-01", DueOn: "2026-10-15", Currency: "EUR", Total: "99.00", AmountDue: "0.00", AmountPaid: "99.00"},
			{ID: id(5), Number: "INV-005", Type: "ACCREC", Status: "DRAFT", ContactID: mila, Date: "2026-12-13", DueOn: "2026-12-01", Currency: "EUR", Total: "10.00", AmountDue: "10.00"},
			{ID: id(6), Number: "BILL-9", Type: "ACCPAY", Status: "AUTHORISED", ContactID: acme, Date: "2026-12-01", DueOn: "2026-12-16", Currency: "EUR", Total: "80.00", AmountDue: "80.00"},
			{ID: id(7), Number: "BILL-10", Type: "ACCPAY", Status: "AUTHORISED", ContactID: acme, Date: "2026-12-01", DueOn: "2027-02-01", Currency: "EUR", Total: "40.00", AmountDue: "40.00"},
		},
		Payments: []xerotest.Payment{
			{ID: id(20), Date: "2026-12-05", Amount: "200.00", Type: "ACCRECPAYMENT", InvoiceID: id(2), Reconciled: true},
			{ID: id(21), Date: "2026-10-10", Amount: "99.00", Type: "ACCRECPAYMENT", InvoiceID: id(4)},
			{ID: id(22), Date: "2026-12-06", Amount: "5.00", Type: "ACCRECPAYMENT", InvoiceID: id(2), Status: "DELETED"},
		},
	})
	f.AddOrg(xerotest.Org{TenantID: orgB, Name: "Other Books",
		Invoices: []xerotest.Invoice{{ID: id(30), Number: "OTHER-1", Type: "ACCREC", Status: "AUTHORISED", ContactID: mila, DueOn: "2026-01-01", Currency: "EUR", Total: "1", AmountDue: "1"}}})
	return f
}

func client(t *testing.T, f *xerotest.Fake, tenant string, scopes []string) *xero.Client {
	t.Helper()
	access, _ := f.Issue([]string{tenant}, scopes)
	c, err := xero.New(connect.Account{Provider: connect.Xero, Kind: connect.KindAccounting, AccessToken: access, TenantID: tenant, Address: "Novak Studio Ltd", APIURL: f.APIURL()},
		xero.WithHTTPClient(f.Client))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var today = time.Date(2026, 12, 14, 9, 30, 0, 0, time.UTC)

func TestOverdueInvoicesWithEmailsAndTotals(t *testing.T) {
	f := fake(t)
	c := client(t, f, orgA, allRead)
	list, truncated, err := c.Invoices(context.Background(), accounting.DocumentQuery{Status: packet.DocumentsOverdue, Today: today, Limit: 100})
	if err != nil || truncated {
		t.Fatal(err, truncated)
	}
	if len(list) != 2 || list[0].Number != "INV-001" || list[1].Number != "INV-002" {
		t.Fatalf("overdue = %+v", list)
	}
	a := list[0]
	if !a.Overdue || a.DaysOverdue != 29 || a.DueOn != "2026-11-15" || a.IssuedOn != "2026-11-01" || a.ContactEmail != "Mila.Novak@mail.example" ||
		a.ContactName != "Mila Novak" || a.AmountDue != (packet.Money{Amount: "1210.00", Currency: "EUR"}) || a.Status != packet.DocumentOpen || a.Reference != "PO 77" {
		t.Errorf("INV-001 = %+v", a)
	}
	// Three grace days: INV-002 (due 12 December) is not overdue yet.
	grace, _, _ := c.Invoices(context.Background(), accounting.DocumentQuery{Status: packet.DocumentsOverdue, OverdueAfter: 3 * 24 * time.Hour, Today: today})
	if len(grace) != 1 || grace[0].Number != "INV-001" {
		t.Errorf("with 3 grace days: %+v", grace)
	}
	// No draft, no bill, nothing of the other organisation.
	for _, d := range list {
		if strings.HasPrefix(d.Number, "BILL") || d.Number == "INV-005" || d.Number == "OTHER-1" {
			t.Errorf("read %s", d.Number)
		}
	}
}

func TestAnyInvoicesOfOneContactNewestFirst(t *testing.T) {
	f := fake(t)
	c := client(t, f, orgA, allRead)
	list, _, err := c.Invoices(context.Background(), accounting.DocumentQuery{Status: packet.DocumentsAny, ContactID: mila, Today: today})
	if err != nil {
		t.Fatal(err)
	}
	var nums []string
	for _, d := range list {
		nums = append(nums, d.Number+":"+d.Status)
	}
	if strings.Join(nums, " ") != "INV-003:open INV-002:open INV-001:open INV-004:paid" {
		t.Errorf("any = %v", nums)
	}
	if _, _, err := c.Invoices(context.Background(), accounting.DocumentQuery{Status: packet.DocumentsAny, ContactID: `x") OR Type=="ACCPAY`}); err == nil {
		t.Error("a contact id that is not a UUID reached Xero")
	}
}

func TestBillsDueSoon(t *testing.T) {
	f := fake(t)
	c := client(t, f, orgA, []string{"offline_access", "accounting.invoices.read"})
	list, _, err := c.Bills(context.Background(), accounting.DocumentQuery{Status: packet.DocumentsDueSoon, DueWithin: 7 * 24 * time.Hour, Today: today})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Number != "BILL-9" || list[0].ContactName != "Acme Supplies" || list[0].ContactEmail != "" || list[0].Overdue {
		t.Errorf("due soon = %+v", list)
	}
	// Bills never ask for contacts: the token has no contacts scope and it works.
	if _, _, err := c.Invoices(context.Background(), accounting.DocumentQuery{Status: packet.DocumentsOpen, Today: today}); err == nil {
		t.Error("sales invoices read the contacts without the scope")
	}
}

func TestNeverReadsWhatItMustNot(t *testing.T) {
	f := fake(t)
	c := client(t, f, orgA, allRead)
	ctx := context.Background()
	inv, _, _ := c.Invoices(ctx, accounting.DocumentQuery{Status: packet.DocumentsAny, Today: today})
	bills, _, _ := c.Bills(ctx, accounting.DocumentQuery{Status: packet.DocumentsAny, Today: today})
	cts, _ := c.ContactsByEmail(ctx, "accounts@acme.example", 5)
	pays, _, _ := c.Payments(ctx, accounting.PaymentQuery{Direction: packet.PaymentsReceived, Since: today.AddDate(-1, 0, 0), Until: today})
	raw, _ := json.Marshal([]any{inv, bills, cts, pays})
	for _, secret := range []string{"SECRET", "Secret Street", "secret-invoice-link", "AccountCode", "090"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("a packet carries %q", secret)
		}
	}
	if len(inv) == 0 || len(cts) != 1 || len(pays) == 0 {
		t.Fatalf("nothing read: %d %d %d", len(inv), len(cts), len(pays))
	}
	for _, r := range f.Requests {
		if !strings.HasPrefix(r, "GET ") {
			t.Errorf("sent %s", r)
		}
		if strings.Contains(r, "/Invoices") && !strings.Contains(r, "summaryOnly=true") {
			t.Errorf("invoices read with line items: %s", r)
		}
	}
}

func TestContactsByEmailMatchesExactly(t *testing.T) {
	f := fake(t)
	c := client(t, f, orgA, allRead)
	got, err := c.ContactsByEmail(context.Background(), "mila.novak@MAIL.example", 5)
	if err != nil {
		t.Fatal(err)
	}
	// Letter case aside; the archived contact with the same address is left out.
	if len(got) != 1 || got[0].ID != mila || !got[0].Customer || got[0].Supplier {
		t.Errorf("found %+v", got)
	}
	none, _ := c.ContactsByEmail(context.Background(), "novak@mail.example", 5)
	if len(none) != 0 {
		t.Errorf("a part of an address matched: %+v", none)
	}
	if _, err := c.ContactsByEmail(context.Background(), `a@b.example" OR 1==1`, 5); err == nil {
		t.Error("a quote reached Xero")
	}
	for _, r := range f.Requests {
		if strings.Contains(r, "/Contacts") && strings.Contains(r, "where=") {
			t.Errorf("an address went into where: %s", r)
		}
	}
}

func TestPaymentsReceivedInPeriod(t *testing.T) {
	f := fake(t)
	c := client(t, f, orgA, allRead)
	got, _, err := c.Payments(context.Background(), accounting.PaymentQuery{Direction: packet.PaymentsReceived, Since: today.AddDate(0, 0, -30), Until: today})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != id(20) || got[0].PaidOn != "2026-12-05" || got[0].Amount != (packet.Money{Amount: "200.00", Currency: "EUR"}) ||
		got[0].InvoiceNumber != "INV-002" || got[0].ContactName != "Mila Novak" || !got[0].Reconciled {
		t.Errorf("payments = %+v", got)
	}
	one, _, _ := c.Payments(context.Background(), accounting.PaymentQuery{Direction: packet.PaymentsReceived, ContactID: acme, Since: today.AddDate(0, -6, 0), Until: today})
	if len(one) != 0 {
		t.Errorf("another contact's payments: %+v", one)
	}
	made, _, _ := c.Payments(context.Background(), accounting.PaymentQuery{Direction: packet.PaymentsMade, Since: today.AddDate(0, -6, 0), Until: today})
	if len(made) != 0 {
		t.Errorf("payments made: %+v", made)
	}
}

func TestErrors(t *testing.T) {
	f := fake(t)
	ctx := context.Background()
	q := accounting.DocumentQuery{Status: packet.DocumentsOpen, Today: today}

	// A missing scope: reconnect from the automation.
	c := client(t, f, orgA, []string{"offline_access", "accounting.contacts.read"})
	_, _, err := c.Bills(ctx, q)
	var ms *xero.MissingScopeError
	if !errors.As(err, &ms) || ms.Scope != "accounting.invoices.read" || !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("missing scope: %v", err)
	}

	// Rate limited: retried later, with Xero's Retry-After.
	c = client(t, f, orgA, allRead)
	f.RateLimit = 1
	_, _, err = c.Bills(ctx, q)
	var xe *xero.Error
	if !errors.As(err, &xe) || !xe.RateLimited() || xe.RetryAfter != 7*time.Second || xe.Problem != "minute" {
		t.Errorf("rate limited: %v", err)
	}

	// The person removed the app in Xero: 403, reconnect.
	f.Remove(orgA)
	if _, _, err = c.Bills(ctx, q); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("removed: %v", err)
	}

	// A token that is not valid: reconnect. The error never carries it.
	bad, _ := xero.New(connect.Account{Provider: connect.Xero, AccessToken: "not-a-token", TenantID: orgB, APIURL: f.APIURL()}, xero.WithHTTPClient(f.Client))
	_, _, err = bad.Bills(ctx, q)
	if !errors.Is(err, connect.ErrNeedsReconnect) || strings.Contains(err.Error(), "not-a-token") {
		t.Errorf("bad token: %v", err)
	}

	// No organisation: refused before any request.
	if _, err := xero.New(connect.Account{Provider: connect.Xero, AccessToken: "x"}); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("no tenant: %v", err)
	}
}

func TestPagesStopAtTheLimit(t *testing.T) {
	f := fake(t)
	o := f.Orgs[orgA]
	for i := 0; i < 250; i++ {
		o.Invoices = append(o.Invoices, xerotest.Invoice{ID: id(1000 + i), Number: "BULK", Type: "ACCPAY", Status: "AUTHORISED", ContactID: acme, DueOn: "2026-12-30", Currency: "EUR", Total: "1", AmountDue: "1"})
	}
	c := client(t, f, orgA, allRead)
	f.Requests = nil
	list, truncated, err := c.Bills(context.Background(), accounting.DocumentQuery{Status: packet.DocumentsOpen, Limit: 120, Today: today})
	if err != nil || len(list) != 120 || !truncated {
		t.Fatalf("got %d truncated=%v err=%v", len(list), truncated, err)
	}
	if len(f.Requests) != 2 {
		t.Errorf("%d pages for 120 bills", len(f.Requests))
	}
	all, truncated, _ := c.Bills(context.Background(), accounting.DocumentQuery{Status: packet.DocumentsOpen, Limit: 500, Today: today})
	if len(all) != 252 || truncated {
		t.Errorf("all = %d truncated=%v", len(all), truncated)
	}
}

// The sign-in a host does, end to end against the fake: PKCE and the secret,
// the organisations of this consent, rotation with the grace, removing an
// organisation, revoking.
func TestIdentity(t *testing.T) {
	f := fake(t)
	ctx := context.Background()
	f.Grant = []string{orgA, orgB}
	cfg := oauth.Config{ClientID: "client-1", RedirectURL: f.RedirectURI, Auth: oauth.ClientSecret("secret-1"),
		Endpoint: oauth.Endpoint{AuthURL: f.AuthURL(), TokenURL: f.TokenURL()}, HTTPClient: f.Client}
	verifier, _ := oauth.NewVerifier()
	scopes, _ := oauth.XeroAccounting.For("flowdsl/accounting-invoices")
	start := time.Now().UTC().Add(-time.Second)
	code, _, err := f.Authorize(cfg.AuthCodeURL("st", oauth.Challenge(verifier), scopes))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := cfg.Exchange(ctx, code, verifier)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tok.Scopes, scopes) {
		t.Errorf("granted %v", tok.Scopes)
	}
	event := xero.AuthEventID(tok.AccessToken)
	if event == "" {
		t.Fatal("no authentication_event_id")
	}
	list, err := xero.Connections(ctx, f.Client, f.ConnectionsURL(), tok.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	orgs, fellBack := xero.ThisConsent(list, event, start)
	if len(orgs) != 2 || fellBack {
		t.Fatalf("this consent: %+v %v", orgs, fellBack)
	}
	if orgs2, fb := xero.ThisConsent(list, "", start); len(orgs2) != 2 || !fb {
		t.Errorf("fallback: %+v", orgs2)
	}

	// Keep A, remove B.
	for _, o := range orgs {
		if o.TenantID == orgB {
			if err := xero.RemoveConnection(ctx, f.Client, f.ConnectionsURL(), tok.AccessToken, o.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := f.Connected(); !slices.Equal(got, []string{orgA}) {
		t.Errorf("connected %v", got)
	}

	// Rotation: the new refresh token replaces the old; the old one still
	// works within the grace (a lost answer), not after.
	now := time.Now().UTC()
	f.Now = func() time.Time { return now }
	fresh, err := cfg.Refresh(ctx, tok.RefreshToken, nil)
	if err != nil || fresh.RefreshToken == tok.RefreshToken {
		t.Fatalf("refresh: %v", err)
	}
	if _, err := cfg.Refresh(ctx, tok.RefreshToken, nil); err != nil {
		t.Errorf("the old token within the grace: %v", err)
	}
	now = now.Add(xerotest.Grace + time.Minute)
	if _, err := cfg.Refresh(ctx, tok.RefreshToken, nil); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("the old token after the grace: %v", err)
	}
	last, err := cfg.Refresh(ctx, fresh.RefreshToken, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Revoke: the token set's organisations go.
	if err := xero.Revoke(ctx, f.Client, f.RevokeURL(), "client-1", "secret-1", last.RefreshToken); err != nil {
		t.Fatal(err)
	}
	if got := f.Connected(); len(got) != 0 || f.Revoked() != 1 {
		t.Errorf("after revoke: %v", got)
	}
	if _, err := cfg.Refresh(ctx, last.RefreshToken, nil); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("revoked token refreshed: %v", err)
	}
	if err := xero.Revoke(ctx, f.Client, f.RevokeURL(), "client-1", "secret-1", last.RefreshToken); err != nil {
		t.Errorf("revoking twice: %v", err)
	}
}

func TestBroadScopesAreRefused(t *testing.T) {
	f := fake(t)
	cfg := oauth.Config{ClientID: "client-1", RedirectURL: f.RedirectURI, Endpoint: oauth.Endpoint{AuthURL: f.AuthURL(), TokenURL: f.TokenURL()}}
	v, _ := oauth.NewVerifier()
	if _, _, err := f.Authorize(cfg.AuthCodeURL("st", oauth.Challenge(v), []string{"offline_access", "accounting.transactions.read"})); err == nil {
		t.Error("the fake took a broad scope")
	}
}

func TestAuthEventIDIgnoresJunk(t *testing.T) {
	for _, tok := range []string{"", "a.b", "a.!!!.c", "a.eyJhdXRoZW50aWNhdGlvbl9ldmVudF9pZCI6Im5vdC1hLXV1aWQifQ.c"} {
		if got := xero.AuthEventID(tok); got != "" {
			t.Errorf("%q → %q", tok, got)
		}
	}
}
