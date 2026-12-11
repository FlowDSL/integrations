// Package shop is the provider-neutral shop interface behind the
// flowdsl/shop-* nodes. A shop provider (magento today) registers an
// Opener for its account provider name.
//
// Every provider keeps the same rules:
//   - Read-only. No method changes an order, a refund, stock or a customer.
//   - An order reaches a flow only when its email matches the email of the
//     person who asked. On a mismatch, LookupOrder returns
//     packet.OrderEmailMismatch and no order at all, so nothing about
//     someone else's order can reach a model or a reply.
//   - Only what an answer needs: no addresses, phone numbers or payment
//     details.
package shop

import (
	"context"
	"net/url"
	"strings"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// Shop is one connected shop.
type Shop interface {
	// LookupOrder finds the order by number, or the newest order of the
	// email when no number is given, and returns it only when it belongs
	// to req.Email (SameEmail).
	LookupOrder(ctx context.Context, req packet.OrderLookupRequested, opt LookupOptions) (packet.OrderLookup, error)
	// LowStock returns products whose quantity is at or below
	// req.AtOrBelow.
	LowStock(ctx context.Context, req packet.StockRequested, opt StockOptions) (packet.StockLevels, error)
	// Customer returns the customer with that email, if any.
	Customer(ctx context.Context, req packet.CustomerLookupRequested) (packet.CustomerLookup, error)
}

// LookupOptions are shop-order-lookup's settings.
type LookupOptions struct {
	// TrackingLinks maps a carrier code (as the shop names it, e.g. ups)
	// to an https link template containing {number}.
	TrackingLinks map[string]string
}

// StockOptions are shop-low-stock's settings.
type StockOptions struct {
	MaxItems   int      // at most this many items (the rest: Truncated)
	Attributes []string // product attribute codes to copy, e.g. supplier
}

// SameEmail is the one comparison every provider uses: case-insensitive,
// surrounding space ignored, nothing else normalised (no dots or +tags
// removed), so a near miss goes to a person instead of to an answer.
func SameEmail(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a != "" && strings.EqualFold(a, b)
}

// TrackingURL fills a template's {number}. It returns "" for a template
// that is not https or has no {number}.
func TrackingURL(template, number string) string {
	if !strings.HasPrefix(template, "https://") || !strings.Contains(template, "{number}") || number == "" {
		return ""
	}
	return strings.ReplaceAll(template, "{number}", url.PathEscape(number))
}

// Opener opens a Shop for a resolved account. Providers register one.
type Opener func(ctx context.Context, acct connect.Account) (Shop, error)

var openers = map[string]Opener{}

// Register makes a provider available. Called from the provider package's init.
func Register(provider string, open Opener) { openers[provider] = open }

// Open returns the Shop for the account's provider.
func Open(ctx context.Context, acct connect.Account) (Shop, error) {
	open, ok := openers[acct.Provider]
	if !ok {
		return nil, &UnsupportedError{Provider: acct.Provider}
	}
	return open(ctx, acct)
}

// UnsupportedError means no provider is registered for the account.
type UnsupportedError struct{ Provider string }

func (e *UnsupportedError) Error() string { return "shop: no provider registered for " + e.Provider }
