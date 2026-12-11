// Package shoptest is an in-memory shop for tests of hosts and flows. Its
// searches are loose on purpose, the way real shop searches are (a number
// search also finds numbers that contain it, an email search also finds
// addresses that contain it), so a test shows that shop.Lookup's exact checks
// are what keeps another customer's order out.
package shoptest

import (
	"context"
	"strings"
	"sync"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

// Provider is the account provider name Register uses.
const Provider = "shoptest"

// Fake is a shop with fixed orders.
type Fake struct {
	mu     sync.Mutex
	Orders []shop.Order
	// Tracking adds shipments by order id when Track is called.
	Tracking map[string][]packet.Shipment
	// Err, when set, is returned by every call.
	Err error
	// Calls counts calls per method, for tests.
	Calls map[string]int
}

func (f *Fake) count(m string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Calls == nil {
		f.Calls = map[string]int{}
	}
	f.Calls[m]++
}

func (f *Fake) OrdersByNumber(_ context.Context, number string) ([]shop.Order, error) {
	f.count("OrdersByNumber")
	if f.Err != nil {
		return nil, f.Err
	}
	var out []shop.Order
	for _, o := range f.Orders {
		if strings.Contains(shop.NormalizeNumber(o.Number), number) {
			out = append(out, o)
		}
	}
	return out, nil
}

func (f *Fake) OrdersByEmail(_ context.Context, email string, limit int) ([]shop.Order, error) {
	f.count("OrdersByEmail")
	if f.Err != nil {
		return nil, f.Err
	}
	var out []shop.Order
	for _, o := range f.Orders {
		if strings.Contains(strings.ToLower(o.Email), strings.ToLower(email)) {
			out = append(out, o)
		}
	}
	if len(out) > 2*limit {
		out = out[:2*limit]
	}
	return out, nil
}

func (f *Fake) Track(_ context.Context, o *shop.Order) error {
	f.count("Track")
	if f.Err != nil {
		return f.Err
	}
	if s, ok := f.Tracking[o.ID]; ok {
		o.Shipments = append([]packet.Shipment(nil), s...)
	}
	return nil
}

// Register makes accounts of provider Provider open the shop shops[ProfileID]
// (or, with one shop, that shop for every profile).
func Register(shops map[string]*Fake) {
	shop.Register(Provider, func(_ context.Context, a connect.Account) (shop.Shop, error) {
		if f, ok := shops[a.ProfileID]; ok {
			return f, nil
		}
		if len(shops) == 1 {
			for _, f := range shops {
				return f, nil
			}
		}
		return nil, connect.ErrNeedsReconnect
	})
}
