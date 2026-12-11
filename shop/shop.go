// Package shop is the provider-neutral shop interface behind the
// flowdsl/shop-* nodes, and the buyer check every provider shares.
//
// A shop node answers a customer's question about their own order. It reads
// orders and never changes them: providers only send read requests, and ask
// for read-only access (a WooCommerce key with Read permission, a Shopify app
// with read_orders). Lookup decides what may leave the node: an order is
// returned only when its email is the asker's address, and when the answer
// would go back to that same address.
package shop

import (
	"context"
	"errors"
	"net/mail"
	"regexp"
	"sort"
	"strings"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// Order is one order as a provider found it: the part a customer may be
// told (packet.ShopOrder), the order's email for the buyer check, and the
// provider's own id for follow-up reads. Email and ID never leave this
// package's Lookup.
type Order struct {
	packet.ShopOrder
	Email string
	ID    string
}

// Shop is one connected shop.
//
// OrdersByNumber returns the orders whose number the provider matches to
// number (usually one or none); Lookup keeps only exact matches.
// OrdersByEmail returns orders whose email the provider matches to email,
// newest first, at most limit; Lookup keeps only exact matches.
// Track adds shipments to an order Lookup has already matched, for providers
// that read tracking separately; it may leave the order as it is.
type Shop interface {
	OrdersByNumber(ctx context.Context, number string) ([]Order, error)
	OrdersByEmail(ctx context.Context, email string, limit int) ([]Order, error)
	Track(ctx context.Context, o *Order) error
}

// Opener opens a Shop for a resolved account. Providers register one.
type Opener func(ctx context.Context, acct connect.Account) (Shop, error)

var openers = map[string]Opener{}

// Register makes a provider available. Called from the provider package's
// init, or by a host's tests with a fake.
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

// ErrWriteAccess means the credentials can change the shop. Only read-only
// access is accepted, so the owner makes a read-only key or app.
var ErrWriteAccess = errors.New("shop: the credentials can change the shop; give read-only access")

// ErrBadEmail means the asker's address is not an email address.
var ErrBadEmail = errors.New("shop: the asker's address is not an email address")

// MaxOrders is the most orders Lookup returns.
const MaxOrders = 5

// Lookup answers req from s. limit (1 to MaxOrders) caps the orders returned
// for a lookup by email.
//
// The buyer check:
//   - every Reply-To address must be the asker's address, else no order is
//     looked up (reply_elsewhere): an answer goes to Reply-To first;
//   - by number: the order must have exactly that number, and its email must
//     be the asker's address, else email_mismatch with no order;
//   - by email: only orders whose email is exactly the asker's address.
//
// Addresses are compared whole, ignoring case and spaces; nothing else is
// treated as the same address.
func Lookup(ctx context.Context, s Shop, req packet.OrderLookupRequested, limit int) (packet.OrderLookup, error) {
	if limit < 1 || limit > MaxOrders {
		limit = MaxOrders
	}
	asker := NormalizeEmail(req.Email)
	if asker == "" {
		return packet.OrderLookup{}, ErrBadEmail
	}
	number := NormalizeNumber(req.OrderNumber)
	out := packet.OrderLookup{LookedUpBy: "email", Orders: []packet.ShopOrder{}}
	if number != "" {
		out.LookedUpBy, out.OrderNumber = "orderNumber", number
	}
	for _, a := range req.ReplyTo {
		if NormalizeEmail(a.Address) != asker {
			out.Match = packet.OrderReplyElsewhere
			return out, nil
		}
	}

	var found []Order
	if number != "" {
		got, err := s.OrdersByNumber(ctx, number)
		if err != nil {
			return packet.OrderLookup{}, err
		}
		var same []Order
		for _, o := range got {
			if NormalizeNumber(o.Number) == number {
				same = append(same, o)
			}
		}
		if len(same) == 0 {
			out.Match = packet.OrderNotFound
			return out, nil
		}
		for _, o := range same {
			if NormalizeEmail(o.Email) == asker {
				found = append(found, o)
			}
		}
		if len(found) == 0 {
			out.Match = packet.OrderEmailMismatch
			return out, nil
		}
	} else {
		got, err := s.OrdersByEmail(ctx, asker, limit)
		if err != nil {
			return packet.OrderLookup{}, err
		}
		for _, o := range got {
			if NormalizeEmail(o.Email) == asker {
				found = append(found, o)
			}
		}
		if len(found) == 0 {
			out.Match = packet.OrderNotFound
			return out, nil
		}
	}

	sort.SliceStable(found, func(i, j int) bool {
		a, b := found[i].PlacedAt, found[j].PlacedAt
		return a != nil && (b == nil || a.After(*b))
	})
	if len(found) > limit {
		found = found[:limit]
	}
	out.Match = packet.OrderMatch
	for i := range found {
		if err := s.Track(ctx, &found[i]); err != nil {
			return packet.OrderLookup{}, err
		}
		out.Orders = append(out.Orders, clip(found[i].ShopOrder))
	}
	return out, nil
}

// clip keeps an order within the packet's limits.
func clip(o packet.ShopOrder) packet.ShopOrder {
	o.Number = NormalizeNumber(o.Number)
	if o.Status == "" {
		o.Status = packet.OrderUnknown
	}
	o.ShopStatus = cut(o.ShopStatus, 60)
	o.ShippingMethod = cut(o.ShippingMethod, 200)
	if len(o.Items) > 20 {
		o.Items = o.Items[:20]
	}
	for i := range o.Items {
		o.Items[i].Name = cut(o.Items[i].Name, 200)
		if o.Items[i].Quantity < 0 {
			o.Items[i].Quantity = 0
		}
	}
	if len(o.Shipments) > 10 {
		o.Shipments = o.Shipments[:10]
	}
	for i := range o.Shipments {
		s := &o.Shipments[i]
		s.Carrier, s.TrackingNumber = cut(s.Carrier, 100), cut(s.TrackingNumber, 100)
		if !webLink(s.TrackingURL) {
			s.TrackingURL = ""
		}
	}
	return o
}

// webLink: a tracking link goes into a reply to a customer, so only a plain
// http(s) address is kept.
func webLink(u string) bool {
	if len(u) > 2000 || strings.ContainsAny(u, " \t\r\n<>\"") {
		return false
	}
	l := strings.ToLower(u)
	return strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "http://")
}

func cut(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// NormalizeEmail returns the address in lower case without spaces or a
// display name, or "" when it is not an address.
func NormalizeEmail(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	a, err := mail.ParseAddress(s)
	if err != nil {
		return ""
	}
	return strings.ToLower(a.Address)
}

var numberRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,39}$`)

// NormalizeNumber returns an order number without spaces or a leading #, in
// upper case, or "" when it does not look like an order number (letters,
// digits, . _ / -, at most 40). Anything else a model read from an email is
// dropped rather than sent to the shop.
func NormalizeNumber(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "#")
	s = strings.TrimSpace(s)
	if !numberRE.MatchString(s) {
		return ""
	}
	return strings.ToUpper(s)
}
