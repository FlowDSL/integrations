package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/billing"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

var (
	ctx = context.Background()
	now = time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
)

func at(d time.Duration) int64 { return now.Add(d).Unix() }

const day = 24 * time.Hour

// sensitive is what Stripe objects carry and the client must never pass on.
var sensitive = []string{"4242", "last4", "exp_month", "Main Street", "+353", "metadata", "Loyal customer", "receipt", "evidence text", "IE29AIBK"}

func addAll(f *fakeStripe) {
	f.add("/v1/customers",
		map[string]any{"id": "cus_mila", "object": "customer", "email": "Mila.Novak@mail.example", "name": "Mila Novak", "created": at(-300 * day), "currency": "eur", "delinquent": true,
			"address": map[string]any{"line1": "1 Main Street"}, "phone": "+353 1 555 0100", "metadata": map[string]any{"note": "Loyal customer"}},
		map[string]any{"id": "cus_jonas", "object": "customer", "email": "jonas.k@mail.example", "name": "Jonas K", "created": at(-90 * day), "delinquent": false},
		map[string]any{"id": "cus_jonas2", "object": "customer", "email": "jonas.k@mail.example", "name": "Jonas Kowalski", "created": at(-30 * day), "delinquent": false},
	)
	f.add("/v1/invoices",
		// send_invoice, ten days past due: overdue.
		map[string]any{"id": "in_late", "object": "invoice", "number": "A1B2-0007", "status": "open", "collection_method": "send_invoice", "customer": "cus_mila",
			"customer_name": "Mila Novak", "customer_email": "Mila.Novak@mail.example", "amount_due": 125000, "amount_remaining": 125000, "currency": "eur",
			"created": at(-40 * day), "due_date": at(-10*day - time.Hour), "attempt_count": 0, "hosted_invoice_url": "https://invoice.stripe.com/i/acct_test/late",
			"customer_address": map[string]any{"line1": "1 Main Street"}, "description": "Loyal customer", "metadata": map[string]any{}, "footer": "IE29AIBK93115212345678"},
		// send_invoice, due in five days: open, not overdue.
		map[string]any{"id": "in_soon", "object": "invoice", "number": "A1B2-0008", "status": "open", "collection_method": "send_invoice", "customer": "cus_jonas",
			"customer_email": "jonas.k@mail.example", "amount_due": 9900, "amount_remaining": 4900, "currency": "eur", "created": at(-25 * day), "due_date": at(5 * day)},
		// charge_automatically, one failed attempt: overdue (payment failed).
		map[string]any{"id": "in_failed", "object": "invoice", "number": "A1B2-0009", "status": "open", "collection_method": "charge_automatically", "customer": "cus_jonas2",
			"amount_due": 3000, "amount_remaining": 3000, "currency": "jpy", "created": at(-3 * day), "attempt_count": 1, "next_payment_attempt": at(2 * day)},
		// charge_automatically, not tried yet: open, not overdue.
		map[string]any{"id": "in_auto", "object": "invoice", "number": "A1B2-0010", "status": "open", "collection_method": "charge_automatically", "customer": "cus_jonas",
			"amount_due": 1500, "amount_remaining": 1500, "currency": "usd", "created": at(-1 * day), "attempt_count": 0},
		map[string]any{"id": "in_draft", "object": "invoice", "status": "draft", "collection_method": "send_invoice", "customer": "cus_mila", "amount_due": 100, "amount_remaining": 100, "currency": "eur", "created": at(-2 * time.Hour)},
		map[string]any{"id": "in_paid", "object": "invoice", "number": "A1B2-0006", "status": "paid", "collection_method": "send_invoice", "customer": "cus_mila", "amount_due": 5000, "amount_remaining": 0, "currency": "eur", "created": at(-60 * day), "due_date": at(-30 * day)},
	)
	f.add("/v1/charges",
		map[string]any{"id": "ch_1", "object": "charge", "amount": 5000, "amount_refunded": 2000, "currency": "eur", "status": "succeeded", "refunded": false, "disputed": false,
			"created": at(-5 * day), "customer": "cus_mila", "payment_intent": "pi_1", "receipt_url": "https://pay.stripe.com/receipts/x", "description": "Loyal customer",
			"payment_method_details": map[string]any{"card": map[string]any{"brand": "visa", "last4": "4242", "exp_month": 12, "exp_year": 2030}},
			"billing_details":        map[string]any{"address": map[string]any{"line1": "1 Main Street"}, "phone": "+353 1 555 0100", "email": "Mila.Novak@mail.example"}},
		map[string]any{"id": "ch_2", "object": "charge", "amount": 1250, "amount_refunded": 0, "currency": "kwd", "status": "failed", "created": at(-2 * day), "customer": "cus_mila"},
		map[string]any{"id": "ch_old", "object": "charge", "amount": 100, "currency": "eur", "status": "succeeded", "created": at(-200 * day), "customer": "cus_mila"},
		map[string]any{"id": "ch_other", "object": "charge", "amount": 100, "currency": "eur", "status": "succeeded", "created": at(-1 * day), "customer": "cus_jonas"},
	)
	f.add("/v1/refunds",
		map[string]any{"id": "re_1", "object": "refund", "amount": 2000, "currency": "eur", "charge": "ch_1", "payment_intent": "pi_1", "status": "succeeded", "reason": "requested_by_customer", "created": at(-20 * time.Hour), "metadata": map[string]any{"why": "Loyal customer"}},
		map[string]any{"id": "re_2", "object": "refund", "amount": 700, "currency": "usd", "charge": "ch_9", "status": "failed", "failure_reason": "expired_or_canceled_card", "created": at(-30 * time.Hour)},
		map[string]any{"id": "re_3", "object": "refund", "amount": 300, "currency": "eur", "charge": "ch_8", "status": "succeeded", "created": at(-10 * time.Hour)},
		map[string]any{"id": "re_old", "object": "refund", "amount": 1, "currency": "eur", "charge": "ch_7", "status": "succeeded", "created": at(-90 * day)},
	)
	f.add("/v1/disputes",
		map[string]any{"id": "dp_1", "object": "dispute", "amount": 5000, "currency": "eur", "charge": "ch_1", "status": "needs_response", "reason": "product_not_received", "created": at(-6 * day),
			"evidence_details": map[string]any{"due_by": at(4 * day), "has_evidence": false, "past_due": false}, "evidence": map[string]any{"customer_communication": "evidence text"}},
		map[string]any{"id": "dp_2", "object": "dispute", "amount": 900, "currency": "usd", "charge": "ch_5", "status": "under_review", "reason": "fraudulent", "created": at(-12 * day),
			"evidence_details": map[string]any{"due_by": at(-2 * day), "has_evidence": true, "past_due": false}},
		map[string]any{"id": "dp_3", "object": "dispute", "amount": 100, "currency": "usd", "charge": "ch_4", "status": "warning_needs_response", "reason": "general", "created": at(-1 * day),
			"evidence_details": map[string]any{"due_by": at(1 * day)}},
		map[string]any{"id": "dp_won", "object": "dispute", "amount": 100, "currency": "usd", "charge": "ch_3", "status": "won", "created": at(-20 * day)},
	)
}

func noSensitive(t *testing.T, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	for _, s := range sensitive {
		if strings.Contains(string(b), s) {
			t.Errorf("output carries %q: %s", s, b)
		}
	}
}

func onlyGETs(t *testing.T, f *fakeStripe) {
	t.Helper()
	for _, r := range f.reqs() {
		if r.Method != http.MethodGet {
			t.Errorf("a read sent %s %s", r.Method, r.Path)
		}
		if r.Header.Get("Stripe-Account") != "" {
			t.Errorf("Stripe-Account header sent")
		}
		if r.Header.Get("Stripe-Version") != APIVersion {
			t.Errorf("Stripe-Version %q", r.Header.Get("Stripe-Version"))
		}
		if strings.Contains(r.Query.Encode(), "rk_") {
			t.Errorf("key in the query: %s", r.Path)
		}
	}
}

func TestKeyMode(t *testing.T) {
	for key, want := range map[string]error{
		"rk_live_abc": nil, "rk_test_abc": nil,
		"sk_live_abc": ErrSecretKey, "sk_test_abc": ErrSecretKey, "sk_org_live_abc": ErrSecretKey,
		"pk_live_abc": ErrPublishableKey, "pk_test_abc": ErrPublishableKey,
		"rk_test_": ErrNotAKey, "whsec_abc": ErrNotAKey, "": ErrNotAKey, "rk_other_abc": ErrNotAKey,
	} {
		live, err := KeyMode(key)
		if !errors.Is(err, want) || (want == nil && live != strings.HasPrefix(key, "rk_live_")) {
			t.Errorf("%q: live=%v err=%v, want %v", key, live, err, want)
		}
		if want != nil && !errors.Is(err, connect.ErrNeedsReconnect) {
			t.Errorf("%q: %v is not a reconnect", key, err)
		}
	}
}

func TestNewRefusesASecretKeyBeforeAnyRequest(t *testing.T) {
	for _, key := range []string{"sk_test_123", "sk_live_123", "pk_test_123", ""} {
		if _, err := New(connect.Account{Provider: Provider, AccessToken: key}); !errors.Is(err, connect.ErrNeedsReconnect) {
			t.Errorf("%q accepted: %v", key, err)
		}
	}
	if _, err := New(connect.Account{Provider: "shopify", AccessToken: testKey}); err == nil {
		t.Error("other provider accepted")
	}
	c, err := New(connect.Account{Provider: Provider, AccessToken: " rk_live_abc \n"})
	if err != nil || !c.Livemode() {
		t.Errorf("live key: %v %v", c, err)
	}
}

func TestCheckAcceptsAReadOnlyKey(t *testing.T) {
	f := newFake()
	addAll(f)
	a, err := newClient(t, f).Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if a.Livemode || len(a.Reads) != 4 || len(a.NoWrite) != len(WriteProbes) {
		t.Errorf("%+v", a)
	}
	var gets, posts int
	for _, r := range f.reqs() {
		switch r.Method {
		case http.MethodGet:
			gets++
			if r.Query.Get("limit") != "1" {
				t.Errorf("check read %s with limit %s", r.Path, r.Query.Get("limit"))
			}
		case http.MethodPost:
			posts++
			if r.Body != "" || !strings.Contains(r.Path, probeID) {
				t.Errorf("probe %s with body %q", r.Path, r.Body)
			}
		default:
			t.Errorf("%s %s", r.Method, r.Path)
		}
	}
	if gets != len(reads) || posts != len(WriteProbes) {
		t.Errorf("%d GETs, %d POSTs", gets, posts)
	}
}

func TestCheckRefusesAKeyThatCanWrite(t *testing.T) {
	for _, perm := range []string{"charge_write", "customer_write", "payout_write", "payment_method_write"} {
		f := newFake()
		f.perms[perm] = true
		_, err := newClient(t, f).Check(ctx)
		var we *WriteError
		if !errors.As(err, &we) || we.Permission != perm {
			t.Fatalf("%s: %v", perm, err)
		}
		if !errors.Is(err, billing.ErrWriteAccess) || !errors.Is(err, connect.ErrNeedsReconnect) || !IsWriteAccess(err) {
			t.Errorf("%s: %v does not match", perm, err)
		}
	}
}

func TestCheckFailsClosed(t *testing.T) {
	// Stripe looking the object up before checking permission would answer
	// 404 to every probe: every key is refused, never let through.
	f := newFake()
	f.lookupFirst = true
	if _, err := newClient(t, f).Check(ctx); !errors.Is(err, billing.ErrWriteAccess) {
		t.Errorf("lookup first: %v", err)
	}
	// Any other answer to a probe can't be read either.
	g := newFake()
	c := newClient(t, g)
	g.status = http.StatusBadRequest
	err := c.probe(ctx, WriteProbes[0])
	var ue *UncheckedError
	if !errors.As(err, &ue) || !errors.Is(err, billing.ErrWriteAccess) || ue.Status != 400 {
		t.Errorf("400: %v", err)
	}
	// Throttling and Stripe's own failures are temporary, not a verdict.
	for _, st := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
		g.status = st
		err := c.probe(ctx, WriteProbes[0])
		var e *Error
		if !errors.As(err, &e) || (!e.RateLimited() && !e.Temporary()) {
			t.Errorf("%d: %v", st, err)
		}
	}
	// A probe path that isn't a probe is never sent.
	g.reset()
	if err := c.probe(ctx, WriteProbe{Path: "/v1/refunds", Permission: "charge_write"}); err == nil || len(g.reqs()) != 0 {
		t.Errorf("non-probe POST: %v, %d requests", err, len(g.reqs()))
	}
}

func TestCheckNamesAMissingRead(t *testing.T) {
	f := newFake()
	delete(f.perms, "invoice_read")
	_, err := newClient(t, f).Check(ctx)
	var me *MissingReadError
	if !errors.As(err, &me) || me.Permission != PermInvoices || !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(err.Error(), "Invoices") {
		t.Errorf("%v does not name the resource", err)
	}
}

// Least privilege: a key without Read on Disputes passes the check; only
// billing-disputes-open refuses it, naming the permission.
func TestCheckAcceptsAKeyWithoutDisputes(t *testing.T) {
	f := newFake()
	delete(f.perms, "dispute_read")
	c := newClient(t, f)
	a, err := c.Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Reads) != 3 || contains(a.Reads, PermDisputes) {
		t.Errorf("reads %v", a.Reads)
	}
	_, _, err = c.OpenDisputes(ctx, billing.Period{Since: now.Add(-day), Limit: 10})
	var me *MissingReadError
	if !errors.As(err, &me) || me.Permission != PermDisputes {
		t.Errorf("disputes without the permission: %v", err)
	}
}

func TestErrorsNeverCarryTheKey(t *testing.T) {
	f := newFake()
	c := newClient(t, f)
	f.key = "rk_test_someOtherKey" // the client's key is now refused: 401
	_, err := c.Check(ctx)
	if !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Fatalf("401: %v", err)
	}
	if strings.Contains(err.Error(), "rk_test") {
		t.Errorf("error carries the key: %v", err)
	}
	f.key = testKey
	f.status = http.StatusTooManyRequests
	_, _, err = c.Invoices(ctx, billing.InvoiceQuery{Status: packet.InvoicesOpen, Limit: 10, Now: now})
	var e *Error
	if !errors.As(err, &e) || !e.RateLimited() || e.Reason != "global-rate" || strings.Contains(err.Error(), "rk_") {
		t.Errorf("429: %v", err)
	}
}

func TestModeMismatchIsRefused(t *testing.T) {
	f := newFake()
	f.add("/v1/invoices", map[string]any{"id": "in_x", "status": "open", "livemode": true, "created": at(-day), "currency": "eur"})
	_, _, err := newClient(t, f).Invoices(ctx, billing.InvoiceQuery{Status: packet.InvoicesOpen, Limit: 10, Now: now})
	if !errors.Is(err, ErrModeMismatch) {
		t.Errorf("%v", err)
	}
}

func TestOverdueInvoices(t *testing.T) {
	f := newFake()
	addAll(f)
	c := newClient(t, f)
	got, truncated, err := c.Invoices(ctx, billing.InvoiceQuery{Status: packet.InvoicesOverdue, Limit: 100, Now: now})
	if err != nil || truncated {
		t.Fatal(err, truncated)
	}
	if len(got) != 2 {
		t.Fatalf("%+v", got)
	}
	late, failed := got[1], got[0] // newest first
	if late.ID != "in_late" || late.Number != "A1B2-0007" || !late.Overdue || late.OverdueBecause != packet.OverduePastDueDate || late.DaysOverdue != 10 ||
		late.AmountRemaining != (packet.Money{Amount: "1250.00", Currency: "EUR"}) || late.Collection != packet.CollectSendInvoice ||
		late.CustomerEmail != "Mila.Novak@mail.example" || late.Link != "https://invoice.stripe.com/i/acct_test/late" || late.DueAt == nil {
		t.Errorf("late %+v", late)
	}
	if failed.ID != "in_failed" || failed.OverdueBecause != packet.OverduePaymentFailed || failed.DaysOverdue != 0 ||
		failed.AmountDue != (packet.Money{Amount: "3000", Currency: "JPY"}) || failed.NextAttemptAt == nil || failed.Attempts != 1 {
		t.Errorf("failed %+v", failed)
	}
	noSensitive(t, got)
	for _, r := range f.reqs() {
		if r.Query.Get("status") != "open" {
			t.Errorf("overdue read without status=open: %v", r.Query)
		}
	}
	onlyGETs(t, f)

	// Fifteen days of grace: the ten-day-late invoice isn't overdue yet.
	got, _, _ = c.Invoices(ctx, billing.InvoiceQuery{Status: packet.InvoicesOverdue, OverdueAfter: 15 * day, Limit: 100, Now: now})
	if len(got) != 1 || got[0].ID != "in_failed" {
		t.Errorf("grace: %+v", got)
	}
	// Open: all four open ones.
	got, _, _ = c.Invoices(ctx, billing.InvoiceQuery{Status: packet.InvoicesOpen, Limit: 100, Now: now})
	if len(got) != 4 {
		t.Errorf("open: %d", len(got))
	}
	// Any, for one customer: never the draft.
	got, _, _ = c.Invoices(ctx, billing.InvoiceQuery{Status: packet.InvoicesAny, CustomerID: "cus_mila", Limit: 100, Now: now})
	if len(got) != 2 || got[0].ID != "in_late" || got[1].ID != "in_paid" || got[1].Overdue {
		t.Errorf("any for cus_mila: %+v", got)
	}
}

func TestInvoicePagesAndLimit(t *testing.T) {
	f := newFake()
	for i := 0; i < 250; i++ {
		f.add("/v1/invoices", map[string]any{"id": fmt.Sprintf("in_%03d", i), "status": "open", "collection_method": "send_invoice", "customer": "cus_x",
			"amount_due": 100, "amount_remaining": 100, "currency": "eur", "created": at(-time.Duration(i) * time.Hour), "due_date": at(-day)})
	}
	c := newClient(t, f)
	got, truncated, err := c.Invoices(ctx, billing.InvoiceQuery{Status: packet.InvoicesOverdue, Limit: 120, Now: now})
	if err != nil || !truncated || len(got) != 120 || got[0].ID != "in_000" || got[119].ID != "in_119" {
		t.Fatalf("%d %v %v", len(got), truncated, err)
	}
	reqs := f.reqs()
	if len(reqs) != 2 || reqs[1].Query.Get("starting_after") != "in_099" || reqs[0].Query.Get("limit") != "100" {
		t.Errorf("pages %+v", reqs)
	}
	f.reset()
	got, truncated, _ = c.Invoices(ctx, billing.InvoiceQuery{Status: packet.InvoicesOpen, Limit: 500, Now: now})
	if len(got) != 250 || truncated || len(f.reqs()) != 3 {
		t.Errorf("all: %d %v %d requests", len(got), truncated, len(f.reqs()))
	}
}

func TestCustomersByEmail(t *testing.T) {
	f := newFake()
	addAll(f)
	c := newClient(t, f)
	got, err := c.CustomersByEmail(ctx, "Mila.Novak@mail.example", 5)
	if err != nil || len(got) != 1 || got[0].ID != "cus_mila" || got[0].Currency != "EUR" || !got[0].Delinquent || got[0].Name != "Mila Novak" {
		t.Fatalf("%+v %v", got, err)
	}
	noSensitive(t, got)
	// Asked in another letter case: the list filter (case-sensitive) misses
	// it, the search finds it.
	f.reset()
	got, err = c.CustomersByEmail(ctx, "MILA.NOVAK@MAIL.EXAMPLE", 5)
	if err != nil || len(got) != 1 || got[0].ID != "cus_mila" {
		t.Fatalf("other case: %+v %v", got, err)
	}
	if paths := pathsOf(f.reqs()); paths != "/v1/customers /v1/customers /v1/customers/search" {
		t.Errorf("requests %s", paths)
	}
	// Search refused (not offered to the account): no one, not an error.
	f.searchStatus = http.StatusBadRequest
	got, err = c.CustomersByEmail(ctx, "MILA.NOVAK@MAIL.EXAMPLE", 5)
	if err != nil || len(got) != 0 {
		t.Errorf("search refused: %+v %v", got, err)
	}
	// Two customers with one address.
	got, _ = c.CustomersByEmail(ctx, "jonas.k@mail.example", 5)
	if len(got) != 2 {
		t.Errorf("several: %+v", got)
	}
	got, _ = c.CustomersByEmail(ctx, "nobody@mail.example", 5)
	if len(got) != 0 {
		t.Errorf("nobody: %+v", got)
	}
	// An address a search query can't quote is not searched.
	f.reset()
	if _, err := c.CustomersByEmail(ctx, `x"@mail.example`, 5); err != nil || strings.Contains(pathsOf(f.reqs()), "search") {
		t.Errorf("quote: %v %s", err, pathsOf(f.reqs()))
	}
	onlyGETs(t, f)
}

func pathsOf(rs []fakeRequest) string {
	var p []string
	for _, r := range rs {
		p = append(p, r.Path)
	}
	return strings.Join(p, " ")
}

func TestPaymentsDropCardAndBillingDetails(t *testing.T) {
	f := newFake()
	addAll(f)
	got, truncated, err := newClient(t, f).Payments(ctx, "cus_mila", now.Add(-90*day), 10)
	if err != nil || truncated || len(got) != 2 {
		t.Fatalf("%+v %v %v", got, truncated, err)
	}
	if got[0].ID != "ch_2" || got[0].Status != packet.PaymentFailed || got[0].Amount != (packet.Money{Amount: "1.250", Currency: "KWD"}) {
		t.Errorf("%+v", got[0])
	}
	if got[1].ID != "ch_1" || got[1].Refunded != (packet.Money{Amount: "20.00", Currency: "EUR"}) || got[1].PaymentIntentID != "pi_1" || got[1].FullyRefunded {
		t.Errorf("%+v", got[1])
	}
	noSensitive(t, got)
	onlyGETs(t, f)
}

func TestRefundsInPeriod(t *testing.T) {
	f := newFake()
	addAll(f)
	got, _, err := newClient(t, f).Refunds(ctx, billing.Period{Since: now.Add(-2 * day), Until: now, Limit: 100})
	if err != nil || len(got) != 3 || got[0].ID != "re_3" || got[2].ID != "re_2" {
		t.Fatalf("%+v %v", got, err)
	}
	if got[2].Status != packet.RefundFailed || got[2].FailureReason != "expired_or_canceled_card" || got[1].Reason != "requested_by_customer" {
		t.Errorf("%+v", got)
	}
	noSensitive(t, got)
}

func TestOpenDisputesSoonestFirst(t *testing.T) {
	f := newFake()
	addAll(f)
	got, _, err := newClient(t, f).OpenDisputes(ctx, billing.Period{Since: now.Add(-120 * day), Limit: 50})
	if err != nil || len(got) != 3 {
		t.Fatalf("%+v %v", got, err)
	}
	if got[0].ID != "dp_2" || got[1].ID != "dp_3" || got[2].ID != "dp_1" {
		t.Errorf("order %s %s %s", got[0].ID, got[1].ID, got[2].ID)
	}
	if !got[2].NeedsResponse || got[0].NeedsResponse || !got[0].HasEvidence || got[2].Amount != (packet.Money{Amount: "50.00", Currency: "EUR"}) {
		t.Errorf("%+v", got)
	}
	noSensitive(t, got)
}

func TestMoney(t *testing.T) {
	for _, c := range []struct {
		minor int64
		cur   string
		want  packet.Money
	}{
		{125000, "eur", packet.Money{Amount: "1250.00", Currency: "EUR"}},
		{5, "usd", packet.Money{Amount: "0.05", Currency: "USD"}},
		{-250, "gbp", packet.Money{Amount: "-2.50", Currency: "GBP"}},
		{3000, "jpy", packet.Money{Amount: "3000", Currency: "JPY"}},
		{1250, "kwd", packet.Money{Amount: "1.250", Currency: "KWD"}},
		{7, "bhd", packet.Money{Amount: "0.007", Currency: "BHD"}},
		{100, "", packet.Money{Amount: "1.00"}},
	} {
		if got := money(c.minor, c.cur); got != c.want {
			t.Errorf("%d %s: %+v, want %+v", c.minor, c.cur, got, c.want)
		}
	}
}
