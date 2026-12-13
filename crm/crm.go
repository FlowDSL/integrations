// Package crm is what the crm-* nodes need from a CRM (a crm-account), and
// the rules every CRM keeps whichever provider it is:
//
//   - Reads return a few named fields only: a contact's names, company,
//     job title and stages; a company's name, domain and industry; a
//     deal's name, stage, amount and close date. Never phone numbers,
//     addresses, notes, emails, files, custom fields or sensitive data.
//   - A contact is found by its exact email; companies by their exact web
//     domain. A personal mail domain (gmail.com, …) is never looked up.
//   - The node refuses a write without the owner's approval before it opens
//     the CRM (nodes); these functions assume it was checked.
//   - Compare before saving (SaveContact): a field is changed only when the
//     CRM still holds what the owner saw; a field the owner did not see is
//     only filled in when empty. Otherwise nothing is saved.
//   - Saving the same approved change again changes nothing: a contact
//     already holding the values is "unchanged", a note already carrying
//     the approval's reference is "already".
//   - Nothing deletes, merges, archives or reassigns a record.
package crm

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// CRM is one connected CRM account. Providers implement it and register
// an Opener for their provider name.
type CRM interface {
	// Contact returns the contact whose email is email (already
	// normalised), or nil when there is none.
	Contact(ctx context.Context, email string) (*Contact, error)
	// Companies returns up to limit companies whose web domain is domain,
	// and whether there were more.
	Companies(ctx context.Context, domain string, limit int) ([]packet.CrmCompany, bool, error)
	// OpenDeals returns the contact's deals that are not closed, soonest
	// close date first, up to limit, and whether there were more.
	OpenDeals(ctx context.Context, contactID string, limit int) ([]packet.CrmDeal, bool, error)

	// CreateContact creates a contact with the email and fields and returns
	// its id. A contact that already has the email is an *ExistsError.
	CreateContact(ctx context.Context, email string, fields map[string]string) (string, error)
	// UpdateContact sets the fields on the contact. ErrNotFound when the
	// contact is gone.
	UpdateContact(ctx context.Context, id string, fields map[string]string) error
	// FindNote returns the id of a note on the target whose text carries
	// ref, or "" when there is none.
	FindNote(ctx context.Context, target NoteTarget, ref string) (string, error)
	// CreateNote adds the note, attached to its target, and returns its id.
	// ErrNotFound when the contact or the deal is gone.
	CreateNote(ctx context.Context, n Note) (string, error)
}

// Contact is a contact as the write rules need it: its id and the fields
// a flow may write, by name (packet.Contact*), "" when empty.
type Contact struct {
	ID     string
	Fields map[string]string
	// Out is the contact as a flow may see it.
	Out packet.CrmContact
}

// NoteTarget is what a note is attached to: a contact, a deal or both.
type NoteTarget struct {
	ContactID string
	DealID    string
}

// Note is a note to add.
type Note struct {
	NoteTarget
	Text string
	At   time.Time
	Ref  string
}

// Opener opens a provider's CRM for an account.
type Opener func(ctx context.Context, acct connect.Account) (CRM, error)

var openers = map[string]Opener{}

// Register makes a provider available. Called from the provider package's
// init, or by tests with a fake.
func Register(provider string, open Opener) { openers[provider] = open }

// Open returns the CRM for a crm-account.
func Open(ctx context.Context, acct connect.Account) (CRM, error) {
	if acct.Kind != connect.KindCRM {
		return nil, invalid("the account is a %s, not a crm-account", acct.Kind)
	}
	open, ok := openers[acct.Provider]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotSupported, acct.Provider)
	}
	return open(ctx, acct)
}

// Errors the rules return; nothing was changed when one is returned.
var (
	ErrNotSupported = errors.New("crm: no connector for this CRM")
	ErrNotFound     = errors.New("crm: the contact or deal is not in the CRM")
)

// InvalidError is a request that breaks a rule here; nothing was sent.
type InvalidError struct{ Reason string }

func (e *InvalidError) Error() string { return "crm: " + e.Reason }

func invalid(format string, a ...any) error { return &InvalidError{Reason: fmt.Sprintf(format, a...)} }

// ExistsError is CreateContact's answer when a contact already has the
// email; ID is that contact's, when the CRM says it.
type ExistsError struct{ ID string }

func (e *ExistsError) Error() string { return "crm: a contact with that email already exists" }

// Limits.
const (
	MaxCompanies = 10
	MaxDeals     = 50
	MaxNoteChars = 5000
)
