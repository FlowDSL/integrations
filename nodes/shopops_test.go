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

// reportsFake is a shop that also answers the owner's reads.
type reportsFake struct {
	*shoptest.Fake
	open    []shopops.Order
	returns []packet.ShopReturn
	noRet   bool
	since   time.Time
}

func (f *reportsFake) OpenOrders(_ context.Context, since time.Time, _ int) ([]shopops.Order, bool, error) {
	f.since = since
	return f.open, false, nil
}
func (f *reportsFake) LowStock(context.Context, int, int) ([]packet.StockItem, bool, error) {
	return []packet.StockItem{{Name: "Blue mug", Quantity: 2, Threshold: 5}}, false, nil
}
func (f *reportsFake) OrdersPlaced(_ context.Context, since, _ time.Time, _ int) ([]shopops.Order, bool, error) {
	f.since = since
	return f.open, false, nil
}
func (f *reportsFake) Returns(context.Context, time.Time, int) ([]packet.ShopReturn, bool, error) {
	if f.noRet {
		return nil, false, shopops.ErrNotSupported
	}
	return f.returns, false, nil
}
func (f *reportsFake) CompanyAccounts(context.Context, time.Time, int) ([]packet.CompanyAccount, bool, error) {
	return nil, false, nil
}

// withReports makes the fake provider answer the owner's reads for one test.
func withReports(t *testing.T, f *reportsFake) {
	t.Helper()
	shop.Register(fakeProvider, func(context.Context, connect.Account) (shop.Shop, error) { return f, nil })
	old := clock
	clock = func() time.Time { return now }
	t.Cleanup(func() {
		shop.Register(fakeProvider, func(context.Context, connect.Account) (shop.Shop, error) { return fakeStore, nil })
		clock = old
	})
}

func TestShopOrdersReview(t *testing.T) {
	placed := now.Add(-100 * time.Hour)
	f := &reportsFake{Fake: &shoptest.Fake{}, open: []shopops.Order{
		{OwnerOrder: packet.OwnerOrder{Number: "QWERTYUIO", Status: packet.OrderPendingPayment, PlacedAt: &placed}},
	}}
	withReports(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/shop-orders-review"], node.Settings{"lookbackDays": 10})
	out, err := h.Handle(ctx, node.NewMockInput("ShopReportRequested", map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	data := asJSON(t, out.Packet("OrdersToReview").Data())
	if !strings.Contains(data, `"reasons":["unpaid_too_long"]`) || !strings.Contains(data, `"ageHours":100`) {
		t.Errorf("%s", data)
	}
	if !f.since.Equal(now.Add(-240 * time.Hour)) {
		t.Errorf("lookback %v", f.since)
	}
	if err := hs["flowdsl/shop-orders-review"].Init(node.Settings{"account": "p", "lookbackDays": 999}); err == nil {
		t.Error("lookbackDays 999 accepted")
	}
}

func TestShopSalesSummaryDefaultsToADay(t *testing.T) {
	f := &reportsFake{Fake: &shoptest.Fake{}}
	withReports(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/shop-sales-summary"], nil)
	out, err := h.Handle(ctx, node.NewMockInput("ShopReportRequested", map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if !f.since.Equal(now.Add(-24*time.Hour)) || out.Packet("SalesSummary") == nil {
		t.Errorf("since %v", f.since)
	}
	_, err = h.Handle(ctx, node.NewMockInput("ShopReportRequested", map[string]any{"since": "2026-12-08T00:00:00Z", "until": "2026-12-01T00:00:00Z"}))
	if code(err) != node.ErrCodeValidation {
		t.Errorf("backwards period: %v", err)
	}
}

func TestShopReturnsListNotExposed(t *testing.T) {
	withReports(t, &reportsFake{Fake: &shoptest.Fake{}, noRet: true})
	_, hs := setup(t)
	out, err := initH(t, hs["flowdsl/shop-returns-list"], nil).Handle(ctx, node.NewMockInput("ShopReportRequested", map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if d := asJSON(t, out.Packet("ReturnsToReview").Data()); !strings.Contains(d, `"supported":false`) {
		t.Errorf("%s", d)
	}
}

// A shop whose connector has no owner's reads says so, permanently.
func TestShopReportsNotOffered(t *testing.T) {
	_, hs := setup(t)
	_, err := initH(t, hs["flowdsl/shop-stock-low"], nil).Handle(ctx, node.NewMockInput("ShopReportRequested", map[string]any{}))
	if code(err) != node.ErrCodePermanent {
		t.Errorf("%v", err)
	}
}
