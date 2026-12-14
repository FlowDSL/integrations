package stripe

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/flowdsl/integrations/billing"
	"github.com/flowdsl/integrations/connect"
)

// Permissions are the restricted-key permissions the nodes read with, as
// Stripe's permissions reference names them (docs.stripe.com/keys/
// permissions-reference, read 2026-12-13). Refunds are read with
// charge_read: Stripe has no permission of their own for them.
const (
	PermCustomers = "customer_read" // GET /v1/customers           billing-customer-find
	PermInvoices  = "invoice_read"  // GET /v1/invoices            billing-invoices
	PermCharges   = "charge_read"   // GET /v1/charges, /v1/refunds billing-payments-recent, billing-refunds-list
	PermDisputes  = "dispute_read"  // GET /v1/disputes            billing-disputes-open
)

// Permissions lists them in the order the Dashboard shows the resources.
var Permissions = []string{PermCharges, PermCustomers, PermDisputes, PermInvoices}

var permTitles = map[string]string{
	PermCustomers: "Customers", PermInvoices: "Invoices", PermCharges: "Charges (also Refunds)", PermDisputes: "Disputes",
	"customer_write": "Customers", "invoice_write": "Invoices", "charge_write": "Charges and Refunds",
	"payment_intent_write": "PaymentIntents", "dispute_write": "Disputes", "payout_write": "Payouts",
	"transfer_write": "Transfers", "subscription_write": "Subscriptions", "credit_note_write": "Credit notes",
	"payment_links_write": "Payment Links", "setup_intent_write": "SetupIntents", "payment_method_write": "PaymentMethods",
}

// PermissionTitle is the resource's name in the Dashboard's key editor.
func PermissionTitle(perm string) string {
	if t, ok := permTitles[perm]; ok {
		return t
	}
	return perm
}

// reads are Check's GETs: one per resource the nodes read.
var reads = []struct {
	path, perm string
	// optional: a key without it is accepted; only the nodes that need it
	// (billing-disputes-open) refuse it, at run time, naming the
	// permission. Least privilege: a flow that reads no disputes asks for
	// no Read on Disputes.
	optional bool
}{
	{"/v1/customers", PermCustomers, false},
	{"/v1/invoices", PermInvoices, false},
	{"/v1/charges", PermCharges, false},
	{"/v1/refunds", PermCharges, false},
	{"/v1/disputes", PermDisputes, true},
}

// WriteProbe is one request Check sends to learn whether the key may write:
// a POST with an empty body that would update an object that can't exist.
// Even sent with a key that may write, it changes nothing: there is no such
// object, and an update with no fields changes no field.
type WriteProbe struct {
	Path       string // POST path
	Permission string // the write permission it tests
}

// probeID is in no Stripe id's format, so no object has it.
const probeID = "flowdsl_write_probe"

// WriteProbes are the write permissions Check tests: the resources the
// nodes read, and those that move or ask for money. A restricted key has
// many more permissions (Stripe lists over a hundred); those are not tested
// and the owner is asked to leave them at None.
var WriteProbes = []WriteProbe{
	{"/v1/customers/cus_" + probeID, "customer_write"},
	{"/v1/invoices/in_" + probeID, "invoice_write"},
	{"/v1/charges/ch_" + probeID, "charge_write"}, // charge_write is also what refunds money
	{"/v1/payment_intents/pi_" + probeID, "payment_intent_write"},
	{"/v1/disputes/dp_" + probeID, "dispute_write"},
	{"/v1/payouts/po_" + probeID, "payout_write"},
	{"/v1/transfers/tr_" + probeID, "transfer_write"},
	{"/v1/subscriptions/sub_" + probeID, "subscription_write"},
	{"/v1/credit_notes/cn_" + probeID, "credit_note_write"},
	{"/v1/payment_links/plink_" + probeID, "payment_links_write"},
	{"/v1/setup_intents/seti_" + probeID, "setup_intent_write"},
	{"/v1/payment_methods/pm_" + probeID, "payment_method_write"},
}

// WriteError means a probe showed the key may write: Stripe looked for the
// object (404) instead of refusing the request (403).
type WriteError struct{ Permission string }

func (e *WriteError) Error() string {
	return fmt.Sprintf("stripe: the key may change %s (%s); set it to None or Read in the Stripe Dashboard", PermissionTitle(e.Permission), e.Permission)
}

func (e *WriteError) Unwrap() []error {
	return []error{billing.ErrWriteAccess, connect.ErrNeedsReconnect}
}

// UncheckedError means a probe got an answer that is neither "no
// permission" (403) nor "no such object" (404), so whether the key may
// write can't be told. The key is refused: Check fails closed.
type UncheckedError struct {
	Permission string
	Status     int
	Code       string
}

func (e *UncheckedError) Error() string {
	return fmt.Sprintf("stripe: could not tell whether the key may change %s (HTTP %d %s); it is refused until it can be checked", PermissionTitle(e.Permission), e.Status, e.Code)
}

func (e *UncheckedError) Unwrap() error { return billing.ErrWriteAccess }

// Access is what Check found.
type Access struct {
	Livemode bool
	// Reads are the permissions proved by a GET. Read on Disputes is
	// optional: it is listed only when the key has it.
	Reads []string
	// NoWrite are the write permissions proved absent by a probe.
	NoWrite []string
}

// Check proves the key can read what the nodes read (Charges, Customers,
// Invoices; Disputes when the key has it) and can't write what
// WriteProbes test, for a host to call before it saves the key. It sends
// len(reads) GETs and len(WriteProbes) POSTs, one at a time (well under
// Stripe's 25 requests a second in test mode). Errors:
//
//   - *MissingReadError: a read was refused (403); the owner adds Read.
//   - *WriteError: the key may write; the owner sets it to None or Read.
//   - *UncheckedError: a probe could not tell; the key is refused.
//   - *Error that is RateLimited or Temporary: try again later.
func (c *Client) Check(ctx context.Context) (Access, error) {
	a := Access{Livemode: c.livemode}
	for _, r := range reads {
		var page struct {
			Object string `json:"object"`
			Data   []struct {
				Livemode *bool `json:"livemode"`
			} `json:"data"`
		}
		if err := c.get(ctx, r.path, url.Values{"limit": {"1"}}, r.perm, &page); err != nil {
			var me *MissingReadError
			if r.optional && errors.As(err, &me) {
				continue
			}
			return a, err
		}
		if page.Object != "list" {
			return a, fmt.Errorf("stripe: %s did not answer with a list", r.path)
		}
		for _, o := range page.Data {
			if o.Livemode != nil && *o.Livemode != c.livemode {
				return a, ErrModeMismatch
			}
		}
		if !contains(a.Reads, r.perm) {
			a.Reads = append(a.Reads, r.perm)
		}
	}
	for _, p := range WriteProbes {
		if err := c.probe(ctx, p); err != nil {
			return a, err
		}
		a.NoWrite = append(a.NoWrite, p.Permission)
	}
	return a, nil
}

// probe sends one WriteProbe. nil means Stripe refused it for want of
// permission (403).
func (c *Client) probe(ctx context.Context, p WriteProbe) error {
	if !strings.Contains(p.Path, probeID) {
		return fmt.Errorf("stripe: refusing to probe %s: not a probe id", p.Path) // never POST anywhere else
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+p.Path, strings.NewReader(""))
	if err != nil {
		return fmt.Errorf("stripe: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	status, _, e, err := c.do(req)
	if err != nil {
		return err
	}
	switch {
	case status == http.StatusForbidden:
		return nil
	case status == http.StatusNotFound && e != nil && e.Code == "resource_missing":
		return &WriteError{Permission: p.Permission}
	case status == http.StatusUnauthorized:
		return fmt.Errorf("stripe: the key was not accepted (deleted, expired or rolled): %w: %v", connect.ErrNeedsReconnect, e)
	case e != nil && (e.RateLimited() || e.Temporary()):
		return e
	}
	ue := &UncheckedError{Permission: p.Permission, Status: status}
	if e != nil {
		ue.Code = e.Code
	}
	return ue
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// IsWriteAccess reports whether err means the key was refused for what it
// may (or might) change.
func IsWriteAccess(err error) bool { return errors.Is(err, billing.ErrWriteAccess) }
