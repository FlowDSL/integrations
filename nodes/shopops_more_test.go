package nodes

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
	"github.com/flowdsl/integrations/shop/shoptest"
	"github.com/flowdsl/integrations/shopops"
)

// moreFake answers the wave-2 reads too.
type moreFake struct {
	reportsFake
	cartsSince, cartsUntil time.Time
}

func (f *moreFake) CartsLeft(_ context.Context, since, until time.Time, _ int) ([]packet.LeftCart, bool, error) {
	f.cartsSince, f.cartsUntil = since, until
	return []packet.LeftCart{{ID: "1", Items: 1, Value: &packet.Money{Amount: "12.50", Currency: "EUR"}, Lines: []packet.SalesLine{{Name: "Mug", Quantity: 1}}}}, false, nil
}

func (f *moreFake) CatalogPage(_ context.Context, view string, page, _ int) ([]packet.CatalogProduct, bool, error) {
	if page > 1 {
		return nil, false, nil
	}
	return []packet.CatalogProduct{{SKU: "A", Name: "A", StoreView: view, Enabled: true, Visible: true, HasPrice: true}}, false, nil
}

func TestShopCartsLeftWaitsIdleHours(t *testing.T) {
	f := &moreFake{reportsFake: reportsFake{Fake: &shoptest.Fake{}}}
	withReports(t, &f.reportsFake)
	withMore(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/shop-carts-left"], node.Settings{"idleHours": 2, "minValue": "10"})
	out, err := h.Handle(ctx, node.NewMockInput("ShopReportRequested", map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if !f.cartsUntil.Equal(now.Add(-2*time.Hour)) || !f.cartsSince.Equal(now.Add(-26*time.Hour)) {
		t.Errorf("period %v..%v", f.cartsSince, f.cartsUntil)
	}
	if d := asJSON(t, out.Packet("CartsLeft").Data()); !strings.Contains(d, `"count":1`) {
		t.Errorf("%s", d)
	}
	if err := hs["flowdsl/shop-carts-left"].Init(node.Settings{"account": "p", "minValue": "ten"}); code(err) != node.ErrCodeValidation {
		t.Errorf("minValue ten: %v", err)
	}
}

func TestShopCatalogGapsSettings(t *testing.T) {
	f := &moreFake{reportsFake: reportsFake{Fake: &shoptest.Fake{}}}
	withReports(t, &f.reportsFake)
	withMore(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/shop-catalog-gaps"], node.Settings{"require": []any{"image", "price"}, "storeViews": []any{"default", "fr"}})
	out, err := h.Handle(ctx, node.NewMockInput("ShopReportRequested", map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if d := asJSON(t, out.Packet("CatalogGaps").Data()); !strings.Contains(d, `"storeViews":["default","fr"]`) || !strings.Contains(d, `"missing":["image"]`) {
		t.Errorf("%s", d)
	}
	for _, bad := range []node.Settings{{"account": "p", "require": []any{"colour"}}, {"account": "p", "storeViews": []any{"../x"}}, {"account": "p", "require": "image"}} {
		if err := hs["flowdsl/shop-catalog-gaps"].Init(bad); code(err) != node.ErrCodeValidation {
			t.Errorf("%v: %v", bad, err)
		}
	}
}

// A connector without a wave-2 read fails permanently, saying so.
func TestShopMoreNotOffered(t *testing.T) {
	withReports(t, &reportsFake{Fake: &shoptest.Fake{}})
	_, hs := setup(t)
	for _, id := range []string{"flowdsl/shop-refunds-list", "flowdsl/shop-slow-movers", "flowdsl/shop-catalog-gaps", "flowdsl/shop-carts-left"} {
		_, err := initH(t, hs[id], nil).Handle(ctx, node.NewMockInput("ShopReportRequested", map[string]any{}))
		if code(err) != node.ErrCodePermanent {
			t.Errorf("%s: %v", id, err)
		}
	}
	_, err := initH(t, hs["flowdsl/shop-invoice-lookup"], nil).Handle(ctx, node.NewMockInput("OrderLookupRequested", map[string]any{"email": "a@example.com"}))
	if code(err) != node.ErrCodePermanent {
		t.Errorf("invoice lookup: %v", err)
	}
	// The digest and the pace work on the first reads alone.
	for _, id := range []string{"flowdsl/shop-shipping-digest", "flowdsl/shop-order-pace", "flowdsl/shop-coupon-check"} {
		if _, err := initH(t, hs[id], nil).Handle(ctx, node.NewMockInput("ShopReportRequested", map[string]any{})); err != nil {
			t.Errorf("%s: %v", id, err)
		}
	}
}

var _ shopops.Carts = (*moreFake)(nil)

// withMore makes the fake provider answer with f (after withReports, whose
// cleanup puts the usual fake back).
func withMore(t *testing.T, f *moreFake) {
	t.Helper()
	shop.Register(fakeProvider, func(context.Context, connect.Account) (shop.Shop, error) { return f, nil })
}
