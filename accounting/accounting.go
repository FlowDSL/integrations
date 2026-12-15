// Package accounting is the contract between the accounting-account nodes
// and the providers that read an organisation's books (Xero first). Every
// method reads; nothing in the contract creates, approves, changes, pays,
// voids, emails or deletes anything, so a flow that uses it can't change
// the books.
//
// A provider registers an Opener for its account provider name, as billing
// providers do, and the nodes open whichever provider the account names.
package accounting

import (
	"context"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// Limits on one read. Nodes' settings stay within them.
const (
	MaxDocuments = 500
	MaxContacts  = 5
	MaxPayments  = 500
	// MaxPeriod is the longest period accounting-payments reads.
	MaxPeriod = 366 * 24 * time.Hour
)

// DocumentQuery picks sales invoices or bills. Status is one of
// packet.DocumentsOpen, DocumentsOverdue, DocumentsDueSoon (bills) or
// DocumentsAny. OverdueAfter is how long past its due date a document must
// be to count as overdue; DueWithin is how far ahead due_soon looks. Today
// is the date the read compares due dates with.
type DocumentQuery struct {
	ContactID    string
	Status       string
	OverdueAfter time.Duration
	DueWithin    time.Duration
	Limit        int
	Today        time.Time
}

// PaymentQuery picks payments made in [Since, Until). Direction is
// packet.PaymentsReceived or PaymentsMade.
type PaymentQuery struct {
	Direction    string
	ContactID    string
	Since, Until time.Time
	Limit        int
}

// Reader is one organisation's books, read-only.
type Reader interface {
	// Organisation is the name of the organisation the account reads.
	Organisation() string
	// Invoices returns sales invoices, each with its customer's email.
	Invoices(ctx context.Context, q DocumentQuery) (list []packet.AccountingDocument, truncated bool, err error)
	// Bills returns bills to pay.
	Bills(ctx context.Context, q DocumentQuery) (list []packet.AccountingDocument, truncated bool, err error)
	// ContactsByEmail returns the active contacts whose email is the
	// address, letter case aside, at most limit.
	ContactsByEmail(ctx context.Context, email string, limit int) ([]packet.AccountingContact, error)
	// Payments returns the payments in the period, newest first.
	Payments(ctx context.Context, q PaymentQuery) (list []packet.AccountingPayment, truncated bool, err error)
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

func (e *UnsupportedError) Error() string {
	return "accounting: no provider registered for " + e.Provider
}
