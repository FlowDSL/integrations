// Package mail is the provider-neutral mailbox interface behind the
// flowdsl/mail-* nodes. Each provider (Microsoft 365 through Graph, Gmail,
// IMAP + SMTP) implements Mailbox; the nodes pick the provider from the
// account profile.
package mail

import (
	"context"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// NewOptions mirrors the flowdsl/mail-new settings.
type NewOptions struct {
	Folder       string
	IncludeBody  bool
	MaxBodyChars int
}

// RecentOptions mirrors the flowdsl/mail-list-recent settings.
type RecentOptions struct {
	Folder       string
	Limit        int
	IncludeBody  bool
	MaxBodyChars int
}

// ListOptions mirrors the flowdsl/mail-list settings and request: the
// emails of a folder received in [After, Before), leaving out any that
// carry one of ExcludeLabels, in the given order.
type ListOptions struct {
	Folder string
	// After and Before bound the time the email was received; a zero value
	// leaves that side open. After is inclusive, Before exclusive.
	After, Before time.Time
	// ExcludeLabels: emails carrying any of these labels (Gmail labels,
	// Outlook categories, IMAP keywords, as mail-label sets them) are left
	// out. A label that doesn't exist excludes nothing.
	ExcludeLabels []string
	// NewestFirst lists the newest emails of the window first; otherwise the
	// oldest come first.
	NewestFirst  bool
	Limit        int
	IncludeBody  bool
	MaxBodyChars int
}

// MaxList is the most emails one List returns.
const MaxList = 50

// Lister is a Mailbox that lists the emails of a time window
// (flowdsl/mail-list). It is a separate interface so a provider that
// can't is refused by the node rather than by every Mailbox.
type Lister interface {
	// List returns at most opt.Limit emails of the window in the order asked,
	// and more = true when the window may hold others it left out because of
	// the limit. It moves no cursor and changes nothing (not even read state).
	List(ctx context.Context, opt ListOptions) (msgs []packet.EmailReceived, more bool, err error)
}

// ThreadOptions mirrors the flowdsl/mail-get-thread settings.
type ThreadOptions struct {
	MaxMessages  int
	MaxBodyChars int
}

// Mailbox is one connected mailbox.
//
// Writes take the packet's IdempotencyKey: calling them again with the same
// key must not repeat the change. Send and Forward must return
// connect.ErrNotApproved when the packet's approval is empty.
type Mailbox interface {
	// New returns messages after cursor, oldest first, and the cursor to
	// commit once they have been handled. An empty cursor starts from now.
	New(ctx context.Context, cursor string, opt NewOptions) (msgs []packet.EmailReceived, next string, err error)
	// Recent returns the newest opt.Limit messages in the folder, newest
	// first. It moves no cursor and changes nothing (not even read state).
	Recent(ctx context.Context, opt RecentOptions) ([]packet.EmailReceived, error)
	Thread(ctx context.Context, messageID string, opt ThreadOptions) (packet.MailThread, error)
	Label(ctx context.Context, req packet.MailChangeRequested, createIfMissing bool) (packet.MailChanged, error)
	Move(ctx context.Context, req packet.MailChangeRequested, createIfMissing bool) (packet.MailChanged, error)
	// Draft saves a draft and never sends. A reply (InReplyTo set) with no
	// To goes to ReplyRecipients of the original; with no Subject it gets
	// ReplySubject of the original's.
	Draft(ctx context.Context, req packet.DraftRequested) (packet.DraftSaved, error)
	Send(ctx context.Context, req packet.DraftApproved) (packet.MailSent, error)
	Forward(ctx context.Context, req packet.ForwardApproved) (packet.MailSent, error)
}

// Opener opens a Mailbox for a resolved account. Providers register one.
type Opener func(ctx context.Context, acct connect.Account) (Mailbox, error)

var openers = map[string]Opener{}

// Register makes a provider available. Called from the provider package's init.
func Register(provider string, open Opener) { openers[provider] = open }

// Open returns the Mailbox for the account's provider.
func Open(ctx context.Context, acct connect.Account) (Mailbox, error) {
	open, ok := openers[acct.Provider]
	if !ok {
		return nil, &UnsupportedError{Provider: acct.Provider}
	}
	return open(ctx, acct)
}

// UnsupportedError means no provider is registered for the account.
type UnsupportedError struct{ Provider string }

func (e *UnsupportedError) Error() string { return "mail: no provider registered for " + e.Provider }

// Pusher is implemented by a Mailbox whose provider can tell the host that
// new mail arrived (Gmail Pub/Sub). It never carries the work: a push only
// wakes the host's poll, which reads changes from the cursor as it always
// does. A lost push delays the next poll; a repeated one finds nothing new.
// The host keeps polling at a slower interval as the safety net.
type Pusher interface {
	// Watch asks the provider to notify opt.Topic about the folder. It is
	// safe to call again before the watch expires: that renews it.
	Watch(ctx context.Context, opt WatchOptions) (Watch, error)
	// Unwatch stops the notifications.
	Unwatch(ctx context.Context) error
}

// WatchOptions says what to be notified about.
type WatchOptions struct {
	// Topic is the provider's notification topic, e.g. a Pub/Sub topic name
	// (projects/<project>/topics/<topic>).
	Topic string
	// Folder is the folder the mail-new source reads ("" is the inbox).
	Folder string
}

// Watch is a notification watch the provider accepted.
type Watch struct {
	// ExpiresAt is when the provider stops notifying unless renewed.
	ExpiresAt time.Time
	// RenewAfter is when the host should renew: well before ExpiresAt.
	RenewAfter time.Time
}
