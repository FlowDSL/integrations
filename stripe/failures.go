package stripe

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/flowdsl/integrations/billing"
	"github.com/flowdsl/integrations/packet"
)

// Failed payments (billing.FailureReader). Read with charge_read (charges),
// customer_read (the customer's name, email and preferred languages) and
// invoice_read (the open invoice a failed renewal belongs to). Nothing is
// retried, charged or sent: the person, or Stripe's own retries, do that.

// sFailedCharge is a charge with what says why it failed. outcome is read
// for its type and reason only: Stripe's fixed words, never the risk score,
// the seller message or the network's advice.
type sFailedCharge struct {
	ID            string `json:"id"`
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
	Status        string `json:"status"`
	Created       int64  `json:"created"`
	PaymentIntent string `json:"payment_intent"`
	Customer      string `json:"customer"`
	FailureCode   string `json:"failure_code"`
	Outcome       struct {
		Type   string `json:"type"`
		Reason string `json:"reason"`
	} `json:"outcome"`
}

func (v sFailedCharge) objectID() string { return v.ID }

// sCustomerOne is a customer read by id: what the list gives, the
// preferred languages, and whether it was deleted.
type sCustomerOne struct {
	ID               string   `json:"id"`
	Object           string   `json:"object"`
	Name             string   `json:"name"`
	Email            string   `json:"email"`
	PreferredLocales []string `json:"preferred_locales"`
	Deleted          bool     `json:"deleted"`
	Livemode         *bool    `json:"livemode"`
}

// sInvoicePaid is an open invoice with its payments (expanded), to find the
// invoice a failed payment intent was for. billing_reason is a fixed word
// (subscription_cycle for a renewal).
type sInvoicePaid struct {
	sInvoice
	BillingReason string `json:"billing_reason"`
	Payments      struct {
		Data []struct {
			Payment struct {
				PaymentIntent string `json:"payment_intent"`
			} `json:"payment"`
		} `json:"data"`
	} `json:"payments"`
}

// Reasons, from Stripe's failure codes and decline codes
// (docs.stripe.com/declines/codes, docs.stripe.com/error-codes, read
// 2026-12-14). A code not listed is a plain decline.
var reasons = map[string]string{
	"insufficient_funds":                packet.FailInsufficientFunds,
	"expired_card":                      packet.FailExpiredCard,
	"incorrect_number":                  packet.FailIncorrectDetails,
	"incorrect_cvc":                     packet.FailIncorrectDetails,
	"incorrect_zip":                     packet.FailIncorrectDetails,
	"incorrect_pin":                     packet.FailIncorrectDetails,
	"invalid_number":                    packet.FailIncorrectDetails,
	"invalid_cvc":                       packet.FailIncorrectDetails,
	"invalid_expiry_month":              packet.FailIncorrectDetails,
	"invalid_expiry_year":               packet.FailIncorrectDetails,
	"invalid_pin":                       packet.FailIncorrectDetails,
	"invalid_account":                   packet.FailIncorrectDetails,
	"new_account_information_available": packet.FailIncorrectDetails,
	"authentication_required":           packet.FailAuthentication,
	"approve_with_id":                   packet.FailAuthentication,
	"call_issuer":                       packet.FailAuthentication,
	"offline_pin_required":              packet.FailAuthentication,
	"online_or_offline_pin_required":    packet.FailAuthentication,
	"card_not_supported":                packet.FailCardNotSupported,
	"currency_not_supported":            packet.FailCardNotSupported,
	"transaction_not_allowed":           packet.FailCardNotSupported,
	"service_not_allowed":               packet.FailCardNotSupported,
	"not_permitted":                     packet.FailCardNotSupported,
	"restricted_card":                   packet.FailCardNotSupported,
	"card_velocity_exceeded":            packet.FailLimitExceeded,
	"withdrawal_count_limit_exceeded":   packet.FailLimitExceeded,
	"pin_try_exceeded":                  packet.FailLimitExceeded,
	"card_decline_rate_limit_exceeded":  packet.FailLimitExceeded,
	"processing_error":                  packet.FailTryAgain,
	"try_again_later":                   packet.FailTryAgain,
	"issuer_not_available":              packet.FailTryAgain,
	"reenter_transaction":               packet.FailTryAgain,
	"no_action_taken":                   packet.FailTryAgain,
	// Stripe asks businesses to show these to the customer as a plain
	// decline; the owner looks at them first.
	"fraudulent":                       packet.FailReview,
	"lost_card":                        packet.FailReview,
	"stolen_card":                      packet.FailReview,
	"pickup_card":                      packet.FailReview,
	"merchant_blacklist":               packet.FailReview,
	"security_violation":               packet.FailReview,
	"stop_payment_order":               packet.FailReview,
	"revocation_of_authorization":      packet.FailReview,
	"revocation_of_all_authorizations": packet.FailReview,
	"do_not_try_again":                 packet.FailReview,
	"highest_risk_level":               packet.FailReview,
	"elevated_risk_level":              packet.FailReview,
	"rule":                             packet.FailReview,
}

// radar are outcome reasons that come from Stripe's fraud checks, not the
// bank: they decide the reason but never reach a packet.
var radar = set("highest_risk_level", "elevated_risk_level", "rule")

// failReason gives the plain reason, the failure code and the bank's
// decline code a packet may carry.
func failReason(s sFailedCharge) (reason, code, decline string) {
	code = cut(s.FailureCode, 64)
	decline = cut(s.Outcome.Reason, 64)
	if radar[decline] {
		decline = ""
	}
	switch {
	case s.Outcome.Type == "blocked":
		return packet.FailReview, code, decline
	case reasons[s.Outcome.Reason] != "":
		return reasons[s.Outcome.Reason], code, decline
	case reasons[s.FailureCode] != "":
		return reasons[s.FailureCode], code, decline
	}
	return packet.FailDeclined, code, decline
}

// PaymentFailures lists the payments whose first failed attempt was made in
// the period (each payment is reported once: a later failed retry is not a
// new failure), with the latest attempt's reason, (charges with status failed, created in [Since, Until)), one per
// payment intent, newest first. A payment intent that has a succeeded or
// pending charge is left out (succeeded ones are counted as recovered). Each
// failure is completed with its customer (name, email, preferred languages)
// and, for an invoice charged automatically, the open invoice it belongs to.
func (c *Client) PaymentFailures(ctx context.Context, p billing.Period) ([]packet.PaymentFailure, int, bool, error) {
	limit := p.Limit
	if limit < 1 || limit > billing.MaxFailures {
		limit = billing.MaxFailures
	}
	v := url.Values{"created[gte]": {unix(p.Since)}, "created[lt]": {unix(p.Until)}}
	failed, truncated, err := list(ctx, c, "/v1/charges", v, PermCharges, 4*limit, func(s sFailedCharge) bool { return s.Status == "failed" })
	if err != nil {
		return nil, 0, false, err
	}
	// One per payment: the newest failed attempt, and how many there were.
	type group struct {
		latest   sFailedCharge
		attempts int
	}
	var order []string
	groups := map[string]*group{}
	for _, s := range failed {
		k := s.PaymentIntent
		if k == "" {
			k = s.ID
		}
		if g, ok := groups[k]; ok {
			g.attempts++
			continue
		}
		groups[k] = &group{latest: s, attempts: 1}
		order = append(order, k)
	}
	var out []packet.PaymentFailure
	recovered := 0
	customers := map[string]*sCustomerOne{}
	invoices := map[string][]sInvoicePaid{}
	for _, k := range order {
		if len(out) == limit {
			truncated = true
			break
		}
		g := groups[k]
		s := g.latest
		if s.PaymentIntent != "" {
			state, first, err := c.intentState(ctx, s.PaymentIntent)
			if err != nil {
				return nil, 0, false, err
			}
			if state == packet.PaymentSucceeded {
				recovered++
				continue
			}
			if state == packet.PaymentPending {
				continue
			}
			// One report per payment, in the period of its first failure:
			// a later retry that fails again (Stripe's own, or the
			// customer's) is not a new failure to follow up.
			if first.Before(p.Since) {
				continue
			}
		}
		reason, code, decline := failReason(s)
		f := packet.PaymentFailure{
			ChargeID: s.ID, PaymentIntentID: s.PaymentIntent, CustomerID: s.Customer, Locales: []string{},
			Amount: money(s.Amount, s.Currency), FailedAt: ts(s.Created), Attempts: g.attempts,
			Reason: reason, Code: code, DeclineCode: decline,
		}
		if s.Customer != "" {
			cu, ok := customers[s.Customer]
			if !ok {
				if cu, err = c.customer(ctx, s.Customer); err != nil {
					return nil, 0, false, err
				}
				customers[s.Customer] = cu
			}
			if cu != nil {
				f.CustomerName, f.CustomerEmail, f.Locales = cut(cu.Name, 256), cut(cu.Email, 320), locales(cu.PreferredLocales)
			}
			inv, ok := invoices[s.Customer]
			if !ok {
				if inv, err = c.openInvoices(ctx, s.Customer); err != nil {
					return nil, 0, false, err
				}
				invoices[s.Customer] = inv
			}
			if in := invoiceFor(inv, s); in != nil {
				bi := invoice(in.sInvoice, time.Now(), 0)
				f.InvoiceID, f.InvoiceNumber, f.NextAttemptAt, f.Link = bi.ID, bi.Number, bi.NextAttemptAt, bi.Link
				f.Renewal = in.BillingReason == "subscription_cycle"
				if f.CustomerEmail == "" {
					f.CustomerName, f.CustomerEmail = bi.CustomerName, bi.CustomerEmail
				}
			}
		}
		out = append(out, f)
	}
	return out, recovered, truncated, nil
}

// intentState is what became of a payment intent's charges (succeeded if
// any succeeded, pending if one is still pending, else failed) and when its
// first failed attempt was made.
func (c *Client) intentState(ctx context.Context, pi string) (string, time.Time, error) {
	got, _, err := list[sCharge](ctx, c, "/v1/charges", url.Values{"payment_intent": {pi}}, PermCharges, 20, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	state := packet.PaymentFailed
	var first time.Time
	for _, s := range got {
		switch s.Status {
		case packet.PaymentSucceeded:
			return packet.PaymentSucceeded, time.Time{}, nil
		case packet.PaymentPending:
			state = packet.PaymentPending
		case "failed":
			if t := ts(s.Created); first.IsZero() || t.Before(first) {
				first = t
			}
		}
	}
	return state, first, nil
}

// customer reads one customer (customer_read). A deleted customer is nil.
func (c *Client) customer(ctx context.Context, id string) (*sCustomerOne, error) {
	if !strings.HasPrefix(id, "cus_") || strings.ContainsAny(id, "/?#%") {
		return nil, nil
	}
	var s sCustomerOne
	if err := c.get(ctx, "/v1/customers/"+id, nil, PermCustomers, &s); err != nil {
		var e *Error
		if errors.As(err, &e) && e.Status == 404 {
			return nil, nil
		}
		return nil, err
	}
	if s.Livemode != nil && *s.Livemode != c.livemode {
		return nil, ErrModeMismatch
	}
	if s.Deleted {
		return nil, nil
	}
	return &s, nil
}

// openInvoices reads a customer's open invoices with their payments
// (invoice_read).
func (c *Client) openInvoices(ctx context.Context, customer string) ([]sInvoicePaid, error) {
	v := url.Values{"customer": {customer}, "status": {"open"}, "expand[]": {"data.payments"}}
	got, _, err := list[sInvoicePaid](ctx, c, "/v1/invoices", v, PermInvoices, 20, nil)
	return got, err
}

// invoiceFor finds the open invoice charged automatically that a failed
// charge was for: the one whose payments name its payment intent; when
// Stripe gave no payments, the only one with a failed attempt for the same
// amount and currency.
func invoiceFor(invs []sInvoicePaid, s sFailedCharge) *sInvoicePaid {
	var guess []*sInvoicePaid
	for i := range invs {
		in := &invs[i]
		if in.CollectionMethod != packet.CollectAutomatic {
			continue
		}
		for _, p := range in.Payments.Data {
			if s.PaymentIntent != "" && p.Payment.PaymentIntent == s.PaymentIntent {
				return in
			}
		}
		if len(in.Payments.Data) == 0 && in.AttemptCount > 0 && in.AmountRemaining == s.Amount && strings.EqualFold(in.Currency, s.Currency) {
			guess = append(guess, in)
		}
	}
	if len(guess) == 1 {
		return guess[0]
	}
	return nil
}

// locales keeps at most three well-formed language tags.
func locales(ls []string) []string {
	out := []string{}
	for _, l := range ls {
		l = strings.TrimSpace(l)
		if len(l) < 2 || len(l) > 12 || strings.Trim(l, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-") != "" {
			continue
		}
		out = append(out, l)
		if len(out) == 3 {
			break
		}
	}
	return out
}
