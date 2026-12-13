package stripe

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/billing"
	"github.com/flowdsl/integrations/packet"
)

// The types below hold every field the client reads of a Stripe object.
// Anything else Stripe sends is never decoded.

type sInvoice struct {
	ID                 string `json:"id"`
	Number             string `json:"number"`
	Status             string `json:"status"`
	CollectionMethod   string `json:"collection_method"`
	Customer           string `json:"customer"`
	CustomerName       string `json:"customer_name"`
	CustomerEmail      string `json:"customer_email"`
	AmountDue          int64  `json:"amount_due"`
	AmountRemaining    int64  `json:"amount_remaining"`
	Currency           string `json:"currency"`
	Created            int64  `json:"created"`
	DueDate            *int64 `json:"due_date"`
	AttemptCount       int    `json:"attempt_count"`
	NextPaymentAttempt *int64 `json:"next_payment_attempt"`
	HostedInvoiceURL   string `json:"hosted_invoice_url"`
}

func (v sInvoice) objectID() string { return v.ID }

type sCustomer struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Email      string `json:"email"`
	Created    int64  `json:"created"`
	Currency   string `json:"currency"`
	Delinquent bool   `json:"delinquent"`
}

func (v sCustomer) objectID() string { return v.ID }

type sCharge struct {
	ID             string `json:"id"`
	Amount         int64  `json:"amount"`
	AmountRefunded int64  `json:"amount_refunded"`
	Currency       string `json:"currency"`
	Status         string `json:"status"`
	Refunded       bool   `json:"refunded"`
	Disputed       bool   `json:"disputed"`
	Created        int64  `json:"created"`
	PaymentIntent  string `json:"payment_intent"`
}

func (v sCharge) objectID() string { return v.ID }

type sRefund struct {
	ID            string `json:"id"`
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
	Charge        string `json:"charge"`
	PaymentIntent string `json:"payment_intent"`
	Status        string `json:"status"`
	Reason        string `json:"reason"`
	FailureReason string `json:"failure_reason"`
	Created       int64  `json:"created"`
}

func (v sRefund) objectID() string { return v.ID }

type sDispute struct {
	ID              string `json:"id"`
	Amount          int64  `json:"amount"`
	Currency        string `json:"currency"`
	Charge          string `json:"charge"`
	PaymentIntent   string `json:"payment_intent"`
	Status          string `json:"status"`
	Reason          string `json:"reason"`
	Created         int64  `json:"created"`
	EvidenceDetails struct {
		DueBy       *int64 `json:"due_by"`
		HasEvidence bool   `json:"has_evidence"`
		PastDue     bool   `json:"past_due"`
	} `json:"evidence_details"`
}

func (v sDispute) objectID() string { return v.ID }

func ts(n int64) time.Time { return time.Unix(n, 0).UTC() }

func tsp(n *int64) *time.Time {
	if n == nil || *n <= 0 {
		return nil
	}
	t := ts(*n)
	return &t
}

// cut keeps text short: names are text people type.
func cut(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// Invoices reads invoices (invoice_read). Open and overdue read Stripe's
// open invoices; any reads every invoice but drafts, newest first.
func (c *Client) Invoices(ctx context.Context, q billing.InvoiceQuery) ([]packet.BillingInvoice, bool, error) {
	v := url.Values{}
	if q.CustomerID != "" {
		v.Set("customer", q.CustomerID)
	}
	if q.Status != packet.InvoicesAny {
		v.Set("status", "open")
	}
	now := q.Now
	if now.IsZero() {
		now = time.Now()
	}
	var out []packet.BillingInvoice
	keep := func(s sInvoice) bool {
		if s.Status == "draft" || s.Status == "" {
			return false
		}
		inv := invoice(s, now, q.OverdueAfter)
		if q.Status == packet.InvoicesOverdue && !inv.Overdue {
			return false
		}
		out = append(out, inv)
		return true
	}
	_, truncated, err := list(ctx, c, "/v1/invoices", v, PermInvoices, q.Limit, keep)
	if err != nil {
		return nil, false, err
	}
	if len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, truncated, nil
}

func invoice(s sInvoice, now time.Time, after time.Duration) packet.BillingInvoice {
	inv := packet.BillingInvoice{
		ID:              s.ID,
		Number:          cut(s.Number, 64),
		Status:          s.Status,
		Collection:      s.CollectionMethod,
		CustomerID:      s.Customer,
		CustomerName:    cut(s.CustomerName, 256),
		CustomerEmail:   cut(s.CustomerEmail, 320),
		AmountDue:       money(s.AmountDue, s.Currency),
		AmountRemaining: money(s.AmountRemaining, s.Currency),
		CreatedAt:       ts(s.Created),
		DueAt:           tsp(s.DueDate),
		Attempts:        s.AttemptCount,
		NextAttemptAt:   tsp(s.NextPaymentAttempt),
	}
	if strings.HasPrefix(s.HostedInvoiceURL, "https://") && len(s.HostedInvoiceURL) <= 2048 {
		inv.Link = s.HostedInvoiceURL
	}
	if inv.Collection != packet.CollectAutomatic {
		inv.Collection = packet.CollectSendInvoice
	}
	if s.Status != "open" {
		return inv
	}
	switch {
	case inv.Collection == packet.CollectSendInvoice && inv.DueAt != nil && now.Sub(*inv.DueAt) > after:
		inv.Overdue, inv.OverdueBecause = true, packet.OverduePastDueDate
		inv.DaysOverdue = int(now.Sub(*inv.DueAt) / (24 * time.Hour))
	case inv.Collection == packet.CollectAutomatic && s.AttemptCount > 0:
		inv.Overdue, inv.OverdueBecause = true, packet.OverduePaymentFailed
	}
	return inv
}

// CustomersByEmail finds customers by email (customer_read). Stripe's email
// filter is case-sensitive, so the address is asked for as given and in
// lower case; only exact matches, letter case aside, are kept.
func (c *Client) CustomersByEmail(ctx context.Context, email string, limit int) ([]packet.BillingCustomer, error) {
	email = strings.TrimSpace(email)
	asks := []string{email}
	if low := strings.ToLower(email); low != email {
		asks = append(asks, low)
	}
	match := func(s sCustomer) bool { return strings.EqualFold(strings.TrimSpace(s.Email), email) }
	var found []sCustomer
	for _, a := range asks {
		got, _, err := list(ctx, c, "/v1/customers", url.Values{"email": {a}}, PermCustomers, limit, match)
		if err != nil {
			return nil, err
		}
		found = append(found, got...)
	}
	if len(found) == 0 {
		got, err := c.searchCustomers(ctx, email, limit, match)
		if err != nil {
			return nil, err
		}
		found = got
	}
	seen := map[string]bool{}
	var out []packet.BillingCustomer
	for _, s := range found {
		if seen[s.ID] || len(out) == limit {
			continue
		}
		seen[s.ID] = true
		cur := strings.ToUpper(s.Currency)
		if len(cur) != 3 {
			cur = ""
		}
		out = append(out, packet.BillingCustomer{ID: s.ID, Name: cut(s.Name, 256), Email: cut(s.Email, 320), CreatedAt: ts(s.Created), Currency: cur, Delinquent: s.Delinquent})
	}
	return out, nil
}

// searchCustomers asks Stripe's customer search for the address, which
// matches email without regard to letter case, when the case-sensitive list
// filter found no one (an address stored as Mila.Novak@… and asked as
// mila.novak@…). Search is not offered everywhere (not to businesses in
// India) and can lag up to about a minute behind; when Stripe refuses the
// search (400) the answer is "no one", as from the list.
func (c *Client) searchCustomers(ctx context.Context, email string, limit int, keep func(sCustomer) bool) ([]sCustomer, error) {
	if strings.ContainsAny(email, `"'\\`) {
		return nil, nil // not something a search query can quote safely
	}
	var p struct {
		Object string      `json:"object"`
		Data   []sCustomer `json:"data"`
	}
	q := url.Values{"query": {`email:"` + email + `"`}, "limit": {strconv.Itoa(limit)}}
	err := c.get(ctx, "/v1/customers/search", q, PermCustomers, &p)
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusBadRequest {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []sCustomer
	for _, s := range p.Data {
		if keep(s) && len(out) < limit {
			out = append(out, s)
		}
	}
	return out, nil
}

// Payments reads a customer's charges made since (charge_read), newest
// first.
func (c *Client) Payments(ctx context.Context, customerID string, since time.Time, limit int) ([]packet.BillingPayment, bool, error) {
	v := url.Values{"customer": {customerID}, "created[gte]": {unix(since)}}
	got, truncated, err := list[sCharge](ctx, c, "/v1/charges", v, PermCharges, limit, nil)
	if err != nil {
		return nil, false, err
	}
	out := make([]packet.BillingPayment, 0, len(got))
	for _, s := range got {
		st := s.Status
		if st != packet.PaymentSucceeded && st != packet.PaymentPending {
			st = packet.PaymentFailed
		}
		out = append(out, packet.BillingPayment{
			ID: s.ID, Amount: money(s.Amount, s.Currency), Refunded: money(s.AmountRefunded, s.Currency),
			Status: st, FullyRefunded: s.Refunded, Disputed: s.Disputed, CreatedAt: ts(s.Created), PaymentIntentID: s.PaymentIntent,
		})
	}
	return out, truncated, nil
}

// Refunds reads the refunds made in the period (charge_read: Stripe reads
// refunds with the Charges permission), newest first.
func (c *Client) Refunds(ctx context.Context, p billing.Period) ([]packet.BillingRefund, bool, error) {
	v := url.Values{"created[gte]": {unix(p.Since)}, "created[lt]": {unix(p.Until)}}
	got, truncated, err := list[sRefund](ctx, c, "/v1/refunds", v, PermCharges, p.Limit, nil)
	if err != nil {
		return nil, false, err
	}
	out := make([]packet.BillingRefund, 0, len(got))
	for _, s := range got {
		out = append(out, packet.BillingRefund{
			ID: s.ID, ChargeID: s.Charge, PaymentIntentID: s.PaymentIntent, Amount: money(s.Amount, s.Currency),
			Status: s.Status, Reason: cut(s.Reason, 64), FailureReason: cut(s.FailureReason, 64), CreatedAt: ts(s.Created),
		})
	}
	return out, truncated, nil
}

// openDispute are the statuses of a dispute still open; needsResponse
// those the owner has to answer.
var (
	openDispute   = set("warning_needs_response", "warning_under_review", "needs_response", "under_review", "appeal_needs_response", "appeal_under_review")
	needsResponse = set("warning_needs_response", "needs_response", "appeal_needs_response")
)

// OpenDisputes reads the disputes made since p.Since (dispute_read) and
// keeps the open ones, soonest answer-by first. Stripe's list has no status
// filter.
func (c *Client) OpenDisputes(ctx context.Context, p billing.Period) ([]packet.BillingDispute, bool, error) {
	v := url.Values{"created[gte]": {unix(p.Since)}}
	if !p.Until.IsZero() {
		v.Set("created[lt]", unix(p.Until))
	}
	got, truncated, err := list(ctx, c, "/v1/disputes", v, PermDisputes, p.Limit, func(s sDispute) bool { return openDispute[s.Status] })
	if err != nil {
		return nil, false, err
	}
	out := make([]packet.BillingDispute, 0, len(got))
	for _, s := range got {
		out = append(out, packet.BillingDispute{
			ID: s.ID, ChargeID: s.Charge, PaymentIntentID: s.PaymentIntent, Amount: money(s.Amount, s.Currency),
			Status: s.Status, Reason: cut(s.Reason, 64), NeedsResponse: needsResponse[s.Status],
			RespondBy: tsp(s.EvidenceDetails.DueBy), PastDue: s.EvidenceDetails.PastDue, HasEvidence: s.EvidenceDetails.HasEvidence,
			CreatedAt: ts(s.Created),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].RespondBy, out[j].RespondBy
		switch {
		case a == nil:
			return false
		case b == nil:
			return true
		}
		return a.Before(*b)
	})
	return out, truncated, nil
}
