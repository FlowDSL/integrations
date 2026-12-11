package nodes

import (
	"context"
	"fmt"
	"testing"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

// fakeShop answers with whatever it is given, including a careless
// provider that hands over an order on a mismatch.
type fakeShop struct {
	calls  int
	lookup packet.OrderLookup
	opt    shop.LookupOptions
	stock  shop.StockOptions
	err    error
}

var shopBox = &fakeShop{}

func init() {
	shop.Register(fakeProvider, func(context.Context, connect.Account) (shop.Shop, error) { return shopBox, nil })
}

func (f *fakeShop) LookupOrder(_ context.Context, req packet.OrderLookupRequested, opt shop.LookupOptions) (packet.OrderLookup, error) {
	f.calls++
	f.opt = opt
	out := f.lookup
	out.Email = req.Email
	return out, f.err
}

func (f *fakeShop) LowStock(_ context.Context, req packet.StockRequested, opt shop.StockOptions) (packet.StockLevels, error) {
	f.stock = opt
	return packet.StockLevels{AtOrBelow: req.AtOrBelow, Items: []packet.StockItem{}}, f.err
}

func (f *fakeShop) Customer(_ context.Context, req packet.CustomerLookupRequested) (packet.CustomerLookup, error) {
	return packet.CustomerLookup{Email: req.Email}, f.err
}

func TestOrderLookupNeverPassesAnotherEmailsOrder(t *testing.T) {
	_, hs := setup(t)
	*shopBox = fakeShop{lookup: packet.OrderLookup{Match: packet.OrderEmailMismatch, LookedUpBy: "orderNumber", Order: &packet.ShopOrder{Number: "145", CustomerFirstName: "Someone"}}}
	h := initH(t, hs["flowdsl/shop-order-lookup"], node.Settings{"trackingLinks": map[string]any{"ups": "https://carrier.example/t?n={number}"}})
	out, err := h.Handle(ctx, node.NewMockInput("OrderLookupRequested", map[string]any{"email": "jonas.k@example.com", "orderNumber": "145"}))
	if err != nil {
		t.Fatal(err)
	}
	p := out.Packet("OrderLookup")
	if p == nil || p.GetStringOr("match", "") != packet.OrderEmailMismatch {
		t.Fatalf("output %v", out.Packets())
	}
	if _, has := p.Data()["order"]; has {
		t.Errorf("an order left the node on a mismatch: %v", p.Data())
	}
	if shopBox.opt.TrackingLinks["ups"] == "" {
		t.Errorf("tracking links not passed: %+v", shopBox.opt)
	}
}

func TestShopNodesCheckInput(t *testing.T) {
	_, hs := setup(t)
	*shopBox = fakeShop{}
	for _, s := range []node.Settings{
		{"trackingLinks": map[string]any{"ups": "http://carrier.example/{number}"}},
		{"trackingLinks": map[string]any{"ups": "https://carrier.example/no-number"}},
		{"trackingLinks": map[string]any{"UPS!": "https://carrier.example/{number}"}},
	} {
		s["account"] = "prof_1"
		if err := hs["flowdsl/shop-order-lookup"].Init(s); code(err) != node.ErrCodeValidation {
			t.Errorf("%v: %v", s, err)
		}
	}
	h := initH(t, hs["flowdsl/shop-order-lookup"], nil)
	for _, in := range []map[string]any{{"email": "not an email"}, {"email": "Jonas <jonas@example.com>"}, {"orderNumber": "145"}, {"email": "a@example.com", "name": "x"}} {
		if _, err := h.Handle(ctx, node.NewMockInput("OrderLookupRequested", in)); code(err) != node.ErrCodeValidation && code(err) != node.ErrCodeInputMissing {
			t.Errorf("%v: %v", in, err)
		}
	}
	for _, s := range []node.Settings{{"attributes": []any{"supplier", "a", "b", "c", "d", "e"}}, {"attributes": []any{"Bad Code"}}, {"maxItems": 301}} {
		s["account"] = "prof_1"
		if err := hs["flowdsl/shop-low-stock"].Init(s); code(err) != node.ErrCodeValidation {
			t.Errorf("%v: %v", s, err)
		}
	}
	ls := initH(t, hs["flowdsl/shop-low-stock"], node.Settings{"attributes": []any{"supplier"}})
	if _, err := ls.Handle(ctx, node.NewMockInput("StockRequested", map[string]any{"atOrBelow": 5})); err != nil {
		t.Fatal(err)
	}
	if shopBox.stock.MaxItems != 100 || len(shopBox.stock.Attributes) != 1 {
		t.Errorf("stock options %+v", shopBox.stock)
	}
}

func TestShopErrorsAreClassified(t *testing.T) {
	creds, hs := setup(t)
	h := initH(t, hs["flowdsl/shop-customer"], nil)
	for err, want := range map[error]node.ErrorCode{
		fmt.Errorf("x: %w", connect.ErrNotAllowed):     node.ErrCodePermanent,
		fmt.Errorf("x: %w", connect.ErrNeedsReconnect): node.ErrCodePermanent,
	} {
		*shopBox = fakeShop{err: err}
		if _, got := h.Handle(ctx, node.NewMockInput("CustomerLookupRequested", map[string]any{"email": "a@example.com"})); code(got) != want {
			t.Errorf("%v: %v", err, got)
		}
	}
	if len(creds.invalid) != 1 {
		t.Errorf("reconnect not reported: %v", creds.invalid)
	}
}

// A Reply-To that is not the asker: an answer would go to someone else, so
// the shop is not asked at all.
func TestOrderLookupReplyElsewhereAsksNoShop(t *testing.T) {
	creds, hs := setup(t)
	*shopBox = fakeShop{lookup: packet.OrderLookup{Match: packet.OrderMatch, Order: &packet.ShopOrder{Number: "145"}}}
	h := initH(t, hs["flowdsl/shop-order-lookup"], nil)
	out, err := h.Handle(ctx, node.NewMockInput("OrderLookupRequested", map[string]any{"email": "jonas.k@example.com", "orderNumber": "145",
		"replyTo": []any{map[string]any{"address": "attacker@example.net"}}}))
	if err != nil {
		t.Fatal(err)
	}
	p := out.Packet("OrderLookup")
	if p.GetStringOr("match", "") != packet.OrderReplyElsewhere || p.Data()["order"] != nil || shopBox.calls != 0 || creds.accountCalls != 0 {
		t.Fatalf("output %v, shop calls %d, account calls %d", p.Data(), shopBox.calls, creds.accountCalls)
	}
	out, err = h.Handle(ctx, node.NewMockInput("OrderLookupRequested", map[string]any{"email": "jonas.k@example.com",
		"replyTo": []any{map[string]any{"address": "Jonas.K@example.com"}}}))
	if err != nil || out.Packet("OrderLookup").GetStringOr("match", "") != packet.OrderMatch {
		t.Errorf("same address as Reply-To: %v %v", err, out.Packets())
	}
}
