package stripe

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/flowdsl/integrations/billing"
	"github.com/flowdsl/integrations/packet"
)

// addFailures adds made-up failed payments: a renewal declined for
// insufficient funds and retried (both failed), an expired card on a
// one-off payment, a declined renewal that a retry then paid, a card
// stopped by fraud checks, a payment still pending after a failure, and a
// failure outside the period.
func addFailures(f *fakeStripe) {
	f.add("/v1/customers",
		map[string]any{"id": "cus_anna", "object": "customer", "email": "anna.weber@mail.example", "name": "Anna Weber", "created": at(-400 * day), "preferred_locales": []any{"de-DE", "en"},
			"address": map[string]any{"line1": "1 Main Street"}, "phone": "+353 1 555 0100", "metadata": map[string]any{"note": "Loyal customer"}},
		map[string]any{"id": "cus_luc", "object": "customer", "email": "luc@mail.example", "name": "Luc Martin", "created": at(-90 * day), "preferred_locales": []any{"fr"}},
		map[string]any{"id": "cus_kenji", "object": "customer", "email": "kenji@mail.example", "name": "Kenji Sato", "created": at(-90 * day)},
		map[string]any{"id": "cus_gone", "object": "customer", "deleted": true},
	)
	f.add("/v1/invoices",
		map[string]any{"id": "in_anna", "object": "invoice", "number": "ACME-0042", "status": "open", "collection_method": "charge_automatically", "billing_reason": "subscription_cycle",
			"customer": "cus_anna", "customer_name": "Anna Weber", "customer_email": "anna.weber@mail.example", "amount_due": 2900, "amount_remaining": 2900, "currency": "eur",
			"created": at(-2 * day), "attempt_count": 2, "next_payment_attempt": at(3 * day), "hosted_invoice_url": "https://invoice.stripe.com/i/acct_test/anna",
			"payments": map[string]any{"object": "list", "data": []any{map[string]any{"payment": map[string]any{"type": "payment_intent", "payment_intent": "pi_anna"}}}},
			"footer":   "IE29AIBK93115212345678"},
	)
	f.add("/v1/charges",
		// Anna's renewal: two failed attempts, the latest for insufficient funds.
		map[string]any{"id": "ch_anna1", "object": "charge", "amount": 2900, "currency": "eur", "status": "failed", "created": at(-40 * time.Hour), "customer": "cus_anna", "payment_intent": "pi_anna",
			"failure_code": "card_declined", "outcome": map[string]any{"type": "issuer_declined", "reason": "generic_decline", "risk_score": 12}},
		map[string]any{"id": "ch_anna2", "object": "charge", "amount": 2900, "currency": "eur", "status": "failed", "created": at(-4 * time.Hour), "customer": "cus_anna", "payment_intent": "pi_anna",
			"failure_code": "card_declined", "failure_message": "Your card has insufficient funds.", "outcome": map[string]any{"type": "issuer_declined", "reason": "insufficient_funds", "seller_message": "The bank returned the decline code `insufficient_funds`."},
			"payment_method_details": map[string]any{"card": map[string]any{"brand": "visa", "last4": "4242", "exp_month": 12, "exp_year": 2030}}},
		// Luc: a one-off payment, expired card.
		map[string]any{"id": "ch_luc", "object": "charge", "amount": 1250, "currency": "kwd", "status": "failed", "created": at(-6 * time.Hour), "customer": "cus_luc", "payment_intent": "pi_luc",
			"failure_code": "expired_card", "outcome": map[string]any{"type": "issuer_declined", "reason": "expired_card"}},
		// Kenji: declined, then a retry succeeded: recovered.
		map[string]any{"id": "ch_kenji1", "object": "charge", "amount": 3000, "currency": "jpy", "status": "failed", "created": at(-10 * time.Hour), "customer": "cus_kenji", "payment_intent": "pi_kenji",
			"failure_code": "card_declined", "outcome": map[string]any{"type": "issuer_declined", "reason": "do_not_honor"}},
		map[string]any{"id": "ch_kenji2", "object": "charge", "amount": 3000, "currency": "jpy", "status": "succeeded", "created": at(-2 * time.Hour), "customer": "cus_kenji", "payment_intent": "pi_kenji"},
		// A card stopped by Stripe's fraud checks.
		map[string]any{"id": "ch_risky", "object": "charge", "amount": 99900, "currency": "usd", "status": "failed", "created": at(-3 * time.Hour), "customer": "cus_gone", "payment_intent": "pi_risky",
			"failure_code": "card_declined", "outcome": map[string]any{"type": "blocked", "reason": "highest_risk_level", "risk_level": "highest"}},
		// Failed, then a new attempt is still pending.
		map[string]any{"id": "ch_wait1", "object": "charge", "amount": 500, "currency": "eur", "status": "failed", "created": at(-5 * time.Hour), "customer": "cus_luc", "payment_intent": "pi_wait",
			"failure_code": "processing_error"},
		map[string]any{"id": "ch_wait2", "object": "charge", "amount": 500, "currency": "eur", "status": "pending", "created": at(-1 * time.Hour), "customer": "cus_luc", "payment_intent": "pi_wait"},
		// Outside the period.
		map[string]any{"id": "ch_old_fail", "object": "charge", "amount": 100, "currency": "eur", "status": "failed", "created": at(-9 * day), "customer": "cus_luc", "payment_intent": "pi_old"},
	)
}

func TestPaymentFailures(t *testing.T) {
	f := newFake()
	addFailures(f)
	got, recovered, truncated, err := newClient(t, f).PaymentFailures(ctx, billing.Period{Since: now.Add(-2 * day), Until: now, Limit: 50})
	if err != nil || truncated {
		t.Fatalf("%v %v", truncated, err)
	}
	if recovered != 1 {
		t.Errorf("recovered %d, want 1 (Kenji's retry)", recovered)
	}
	if len(got) != 3 {
		t.Fatalf("%d failures: %+v", len(got), got)
	}
	risky, anna, luc := got[0], got[1], got[2]

	if anna.ChargeID != "ch_anna2" || anna.Attempts != 2 || anna.Reason != packet.FailInsufficientFunds || anna.Code != "card_declined" || anna.DeclineCode != "insufficient_funds" {
		t.Errorf("anna %+v", anna)
	}
	if !anna.Renewal || anna.InvoiceID != "in_anna" || anna.InvoiceNumber != "ACME-0042" || anna.Link != "https://invoice.stripe.com/i/acct_test/anna" || anna.NextAttemptAt == nil {
		t.Errorf("anna's invoice %+v", anna)
	}
	if anna.CustomerEmail != "anna.weber@mail.example" || anna.CustomerName != "Anna Weber" || len(anna.Locales) != 2 || anna.Locales[0] != "de-DE" {
		t.Errorf("anna's customer %+v", anna)
	}
	if anna.Amount != (packet.Money{Amount: "29.00", Currency: "EUR"}) {
		t.Errorf("anna amount %+v", anna.Amount)
	}

	if luc.Reason != packet.FailExpiredCard || luc.Renewal || luc.InvoiceID != "" || luc.Link != "" || luc.Amount != (packet.Money{Amount: "1.250", Currency: "KWD"}) || luc.Locales[0] != "fr" {
		t.Errorf("luc %+v", luc)
	}

	if risky.Reason != packet.FailReview || risky.DeclineCode != "" || risky.CustomerEmail != "" {
		t.Errorf("risky %+v: fraud reasons and a deleted customer never reach a packet", risky)
	}
	noSensitive(t, got)
	for _, s := range []string{"risk_score", "risk_level", "insufficient funds.", "seller", "highest"} {
		noSensitiveWord(t, got, s)
	}
	onlyGETs(t, f)
}

func noSensitiveWord(t *testing.T, v any, s string) {
	t.Helper()
	old := sensitive
	sensitive = []string{s}
	defer func() { sensitive = old }()
	noSensitive(t, v)
}

// A payment is reported once, in the period of its first failure: Anna's
// renewal first failed 40 hours ago, so a period that starts after that
// leaves her retry out.
func TestPaymentFailuresReportEachPaymentOnce(t *testing.T) {
	f := newFake()
	addFailures(f)
	got, _, _, err := newClient(t, f).PaymentFailures(ctx, billing.Period{Since: now.Add(-30 * time.Hour), Until: now, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range got {
		if x.PaymentIntentID == "pi_anna" {
			t.Errorf("anna reported again for a retry: %+v", x)
		}
	}
	if len(got) != 2 {
		t.Errorf("%d failures, want luc and the fraud block", len(got))
	}
}

func TestPaymentFailuresLimit(t *testing.T) {
	f := newFake()
	addFailures(f)
	got, _, truncated, err := newClient(t, f).PaymentFailures(ctx, billing.Period{Since: now.Add(-2 * day), Until: now, Limit: 1})
	if err != nil || len(got) != 1 || !truncated {
		t.Fatalf("%d %v %v", len(got), truncated, err)
	}
}

func TestPaymentFailuresNeedCustomerRead(t *testing.T) {
	f := newFake()
	addFailures(f)
	delete(f.perms, "customer_read")
	_, _, _, err := newClient(t, f).PaymentFailures(ctx, billing.Period{Since: now.Add(-2 * day), Until: now, Limit: 50})
	var m *MissingReadError
	if !errors.As(err, &m) || m.Permission != PermCustomers {
		t.Fatalf("%v", err)
	}
}

func TestPaymentFailuresTestDataOnALiveKey(t *testing.T) {
	f := newFake()
	f.key = "rk_" + "live_" + "made-up-key-for-tests" // built from parts: not a key
	f.livemode = false                                // the objects say test mode
	addFailures(f)
	f.livemode = true
	_, _, _, err := newClient(t, f).PaymentFailures(ctx, billing.Period{Since: now.Add(-2 * day), Until: now, Limit: 50})
	if err != ErrModeMismatch {
		t.Fatalf("%v", err)
	}
}

func TestFailReason(t *testing.T) {
	for _, c := range []struct {
		code, outType, outReason, want, decline string
	}{
		{"card_declined", "issuer_declined", "insufficient_funds", packet.FailInsufficientFunds, "insufficient_funds"},
		{"expired_card", "issuer_declined", "expired_card", packet.FailExpiredCard, "expired_card"},
		{"incorrect_cvc", "", "", packet.FailIncorrectDetails, ""},
		{"authentication_required", "", "", packet.FailAuthentication, ""},
		{"card_declined", "issuer_declined", "card_velocity_exceeded", packet.FailLimitExceeded, "card_velocity_exceeded"},
		{"processing_error", "", "", packet.FailTryAgain, ""},
		{"card_declined", "issuer_declined", "generic_decline", packet.FailDeclined, "generic_decline"},
		{"card_declined", "issuer_declined", "stolen_card", packet.FailReview, "stolen_card"},
		{"card_declined", "blocked", "rule", packet.FailReview, ""},
		{"something_new", "", "", packet.FailDeclined, ""},
	} {
		s := sFailedCharge{FailureCode: c.code}
		s.Outcome.Type, s.Outcome.Reason = c.outType, c.outReason
		r, _, d := failReason(s)
		if r != c.want || d != c.decline {
			t.Errorf("%+v: %s %s", c, r, d)
		}
	}
}

var _ http.Handler = (*fakeStripe)(nil)
