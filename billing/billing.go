// Package billing is the contract between the billing-account nodes and the
// providers that read a billing account (Stripe first). Every method reads;
// nothing in the contract creates, changes, refunds, pays, cancels or sends
// anything, so no money moves through a flow that uses it.
//
// A provider registers an Opener for its account provider name, as shop
// providers do, and the nodes open whichever provider the account names.
package billing

import (
	"context"
	"errors"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// Limits on one read. Nodes' settings stay within them.
const (
	MaxInvoices  = 500
	MaxCustomers = 5
	MaxPayments  = 50
	MaxRefunds   = 500
	MaxDisputes  = 200
	MaxFailures  = 50
)

// InvoiceQuery picks invoices. Status is packet.InvoicesOpen,
// packet.InvoicesOverdue or packet.InvoicesAny. OverdueAfter is how long
// past its due date a send_invoice invoice must be to count as overdue.
type InvoiceQuery struct {
	CustomerID   string
	Status       string
	OverdueAfter time.Duration
	Limit        int
	Now          time.Time
}

// Period bounds a read by when things were made: [Since, Until).
type Period struct {
	Since, Until time.Time
	Limit        int
}

// Reader is one billing account, read-only.
type Reader interface {
	// Livemode reports whether the account's data is real (false: test
	// mode or a sandbox).
	Livemode() bool
	Invoices(ctx context.Context, q InvoiceQuery) (list []packet.BillingInvoice, truncated bool, err error)
	// CustomersByEmail returns the customers whose email is the address,
	// letter case aside, at most limit.
	CustomersByEmail(ctx context.Context, email string, limit int) ([]packet.BillingCustomer, error)
	// Payments returns a customer's payments made since, newest first.
	Payments(ctx context.Context, customerID string, since time.Time, limit int) (list []packet.BillingPayment, truncated bool, err error)
	// Refunds returns the refunds made in the period, newest first.
	Refunds(ctx context.Context, p Period) (list []packet.BillingRefund, truncated bool, err error)
	// OpenDisputes returns the disputes made since p.Since that are still
	// open.
	OpenDisputes(ctx context.Context, p Period) (list []packet.BillingDispute, truncated bool, err error)
}

// FailureReader is a Reader that can also list failed payments. It is a
// separate interface so that a provider (or a host's fake) without it still
// is a Reader; the node says so when the account's provider lacks it.
type FailureReader interface {
	Reader
	// PaymentFailures returns the payments whose first failed attempt was
	// made in the period and that have not succeeded or started again
	// since, newest first, at most p.Limit, each with its latest attempt's
	// reason; and how many failed in the period and then succeeded (not
	// listed). A payment is reported once: a later failed retry is not a
	// new failure.
	PaymentFailures(ctx context.Context, p Period) (list []packet.PaymentFailure, recovered int, truncated bool, err error)
}

// Opener opens a Reader for a resolved account.
type Opener func(ctx context.Context, acct connect.Account) (Reader, error)

var openers = map[string]Opener{}

// Register makes a provider available. Called from the provider package's
// init, or by a host's tests with a fake.
func Register(provider string, open Opener) { openers[provider] = open }

// Open returns the Reader for the account's provider.
func Open(ctx context.Context, acct connect.Account) (Reader, error) {
	open, ok := openers[acct.Provider]
	if !ok {
		return nil, &UnsupportedError{Provider: acct.Provider}
	}
	return open(ctx, acct)
}

// UnsupportedError means no provider is registered for the account.
type UnsupportedError struct{ Provider string }

func (e *UnsupportedError) Error() string { return "billing: no provider registered for " + e.Provider }

// ErrWriteAccess means the credential can change the account, or move
// money. Only a read-only credential is accepted. Providers wrap it with
// connect.ErrNeedsReconnect: the owner makes a read-only key and connects
// again.
var ErrWriteAccess = errors.New("billing: the key can change the account; make a read-only key")
