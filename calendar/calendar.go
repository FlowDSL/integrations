// Package calendar is the provider-neutral calendar interface behind the
// flowdsl/calendar-* nodes.
package calendar

import (
	"context"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// Calendar is one connected calendar.
//
// FreeBusy returns availability only: never titles, attendees or bodies.
// CreateEvent adds to the owner's own calendar and invites the attendees
// (an email from the owner to each).
// CreateEvent and Respond must return connect.ErrNotApproved when the
// approval is empty, before any call to the provider.
// Writes are idempotent per IdempotencyKey: a retry returns what the first
// call did and sends no second invitation.
type Calendar interface {
	FreeBusy(ctx context.Context, r packet.TimeRange) (packet.BusySlots, error)
	CreateEvent(ctx context.Context, calendarID string, req packet.EventApproved) (packet.EventCreated, error)
	Respond(ctx context.Context, req packet.EventResponseApproved) (packet.EventResponded, error)
}

// Opener opens a Calendar for a resolved account. Providers register one.
type Opener func(ctx context.Context, acct connect.Account) (Calendar, error)

var openers = map[string]Opener{}

// Register makes a provider available. Called from the provider package's init.
func Register(provider string, open Opener) { openers[provider] = open }

// Open returns the Calendar for the account's provider.
func Open(ctx context.Context, acct connect.Account) (Calendar, error) {
	open, ok := openers[acct.Provider]
	if !ok {
		return nil, &UnsupportedError{Provider: acct.Provider}
	}
	return open(ctx, acct)
}

// UnsupportedError means no provider is registered for the account.
type UnsupportedError struct{ Provider string }

func (e *UnsupportedError) Error() string {
	return "calendar: no provider registered for " + e.Provider
}
