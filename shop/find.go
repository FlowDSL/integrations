package shop

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"strings"

	"github.com/flowdsl/integrations/packet"
)

// ErrNotSupported means the provider does not do this (connect.Providers
// does not offer the capability, so a host never binds a node that needs it).
var ErrNotSupported = errors.New("shop: this shop provider does not support that")

// ErrWriteAccess means the credentials could change the shop. Providers
// that can tell (Shopify's granted scopes) refuse them: the owner gives
// read-only access.
var ErrWriteAccess = errors.New("shop: the credentials can change the shop; give read-only access")

// ReplyElsewhere reports whether an answer to req would go to someone other
// than the asker: a reply goes to Reply-To first, so every Reply-To address
// must be the asker's. The shop-order-lookup node checks it before any
// provider is asked, and answers packet.OrderReplyElsewhere.
func ReplyElsewhere(req packet.OrderLookupRequested) bool {
	for _, a := range req.ReplyTo {
		if !SameEmail(a.Address, req.Email) {
			return true
		}
	}
	return false
}

// Candidate is an order as a Finder found it: what may be told about it, the
// order's email for the buyer check, and the provider's id for follow-up
// reads. Email and ID never leave FindOrder.
type Candidate struct {
	Order packet.ShopOrder
	Email string
	ID    string
}

// Finder is the low-level read of providers whose searches are loose (a
// WooCommerce or Shopify search for 1001 also finds 11001; for jo@x.com
// also not.jo@x.com). FindOrder makes a LookupOrder from it, with the buyer
// check in one place.
type Finder interface {
	// OrdersByNumber returns orders the shop matches to number.
	OrdersByNumber(ctx context.Context, number string) ([]Candidate, error)
	// OrdersByEmail returns orders the shop matches to email, newest first.
	OrdersByEmail(ctx context.Context, email string) ([]Candidate, error)
	// Complete fills in what the first read left out (tracking), only for
	// an order that passed the buyer check.
	Complete(ctx context.Context, c *Candidate, opt LookupOptions) error
}

var numberRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,39}$`)

// NormalizeNumber returns an order number without spaces or a leading #, or
// "" when it does not look like one (letters, digits, . _ / -, at most 40):
// anything else a model read from an email is never sent to a shop.
func NormalizeNumber(s string) string {
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "#"))
	if !numberRE.MatchString(s) {
		return ""
	}
	return s
}

// FindOrder looks the order up as every shop provider must:
//   - by number: only an order with exactly that number (case ignored);
//     when it exists but its email is not the asker's, email_mismatch and
//     no order; a number that doesn't look like one is not_found;
//   - by email: the asker's newest order, only among orders whose email is
//     exactly theirs, and how many they have (ordersForEmail).
func FindOrder(ctx context.Context, f Finder, req packet.OrderLookupRequested, opt LookupOptions) (packet.OrderLookup, error) {
	email := strings.TrimSpace(req.Email)
	out := packet.OrderLookup{Email: email, Match: packet.OrderNotFound, LookedUpBy: "email"}
	var found *Candidate
	if raw := strings.TrimSpace(req.OrderNumber); raw != "" {
		out.LookedUpBy, out.OrderNumber = "orderNumber", raw
		num := NormalizeNumber(raw)
		if num == "" {
			return out, nil
		}
		got, err := f.OrdersByNumber(ctx, num)
		if err != nil {
			return out, err
		}
		var exact int
		for i := range got {
			if !strings.EqualFold(NormalizeNumber(got[i].Order.Number), num) {
				continue
			}
			exact++
			if SameEmail(got[i].Email, email) {
				found = &got[i]
				break
			}
		}
		if found == nil {
			if exact > 0 {
				out.Match = packet.OrderEmailMismatch
			}
			return out, nil
		}
	} else {
		got, err := f.OrdersByEmail(ctx, strings.ToLower(email))
		if err != nil {
			return out, err
		}
		var mine []Candidate
		for _, c := range got {
			if SameEmail(c.Email, email) {
				mine = append(mine, c)
			}
		}
		sort.SliceStable(mine, func(i, j int) bool { return mine[i].Order.PlacedAt.After(mine[j].Order.PlacedAt) })
		out.OrdersForEmail = len(mine)
		if len(mine) == 0 {
			return out, nil
		}
		found = &mine[0]
	}
	if err := f.Complete(ctx, found, opt); err != nil {
		return out, err
	}
	o := found.Order
	for i := range o.Shipments {
		for j := range o.Shipments[i].Tracks {
			if !webLink(o.Shipments[i].Tracks[j].URL) {
				o.Shipments[i].Tracks[j].URL = ""
			}
		}
	}
	if o.Items == nil {
		o.Items = []packet.OrderItem{}
	}
	if o.Shipments == nil {
		o.Shipments = []packet.ShopShipment{}
	}
	out.Match, out.Order = packet.OrderMatch, &o
	return out, nil
}

// webLink: a tracking link goes into a reply to a customer, so only a plain
// https address is kept.
func webLink(u string) bool {
	return len(u) <= 2000 && strings.HasPrefix(strings.ToLower(u), "https://") && !strings.ContainsAny(u, " \t\r\n<>\"'")
}
