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

// writesFake is a shop that offers every wave-3 interface and counts what
// it was asked to change.
type writesFake struct {
	*shoptest.Fake
	writes []string
	texts  packet.ProductText
}

func (f *writesFake) OrdersNumbered(_ context.Context, number string) ([]shopops.OrderState, error) {
	return []shopops.OrderState{{ID: "15", Number: number, Email: "jonas@example.com", Status: packet.OrderProcessing}}, nil
}
func (f *writesFake) Cancel(_ context.Context, id string) (bool, error) {
	f.writes = append(f.writes, "cancel "+id)
	return true, nil
}
func (f *writesFake) Hold(_ context.Context, id string) (bool, error) {
	f.writes = append(f.writes, "hold "+id)
	return true, nil
}
func (f *writesFake) RiskOrders(context.Context, time.Time, time.Time, int) ([]shopops.RiskOrder, bool, error) {
	at := now.Add(-time.Hour)
	o := shopops.RiskOrder{Review: true, Buyer: "jonas@example.com"}
	o.Number, o.Status, o.PlacedAt = "100", packet.OrderProcessing, &at
	return []shopops.RiskOrder{o}, false, nil
}
func (f *writesFake) EarlierOrder(context.Context, string, time.Time) (bool, error) { return true, nil }
func (f *writesFake) ProductTexts(_ context.Context, _ string, skus []string) ([]packet.ProductText, []string, error) {
	return []packet.ProductText{f.texts}, nil, nil
}
func (f *writesFake) SaveProductTexts(_ context.Context, view, sku string, values map[string]string) error {
	f.writes = append(f.writes, "texts "+sku)
	return nil
}
func (f *writesFake) ProductImages(context.Context, string, []string) ([]packet.ProductImageSet, []string, error) {
	return []packet.ProductImageSet{{SKU: "MUG", Images: []packet.ProductImage{{ID: "1", Label: ""}}}}, nil, nil
}
func (f *writesFake) SaveImageLabels(_ context.Context, _, sku string, _ map[string]string) error {
	f.writes = append(f.writes, "labels "+sku)
	return nil
}
func (f *writesFake) Prices(context.Context, string, []string) ([]packet.PriceItem, []string, error) {
	return []packet.PriceItem{{SKU: "MUG", Price: "10"}}, nil, nil
}
func (f *writesFake) SavePrices(context.Context, string, []packet.PriceChange) ([]packet.PriceFailure, error) {
	f.writes = append(f.writes, "prices")
	return nil, nil
}

func withWrites(t *testing.T, f *writesFake) {
	t.Helper()
	shop.Register(fakeProvider, func(context.Context, connect.Account) (shop.Shop, error) { return f, nil })
	old := clock
	clock = func() time.Time { return now }
	t.Cleanup(func() {
		shop.Register(fakeProvider, func(context.Context, connect.Account) (shop.Shop, error) { return fakeStore, nil })
		clock = old
	})
}

var approvedBody = map[string]any{"by": "owner-1", "at": "2026-12-12T09:00:00Z"}

// Every write node refuses a packet without the owner's approval, or
// without an idempotency key, and the shop is never asked.
func TestShopWritesRefuseWithoutApproval(t *testing.T) {
	f := &writesFake{Fake: &shoptest.Fake{}, texts: packet.ProductText{SKU: "MUG", Name: "Mug"}}
	withWrites(t, f)
	_, hs := setup(t)
	cases := []struct {
		id, port string
		body     map[string]any
	}{
		{"flowdsl/shop-order-cancel", "OrderCancelApproved", map[string]any{"orderNumber": "100", "email": "jonas@example.com"}},
		{"flowdsl/shop-order-hold", "OrderHoldApproved", map[string]any{"orderNumber": "100"}},
		{"flowdsl/shop-product-texts-update", "ProductTextsApproved", map[string]any{"sku": "MUG", "changes": []any{map[string]any{"field": "metaTitle", "value": "Mug", "was": ""}}}},
		{"flowdsl/shop-image-alt-update", "ImageAltApproved", map[string]any{"sku": "MUG", "changes": []any{map[string]any{"imageId": "1", "label": "A mug", "was": ""}}}},
		{"flowdsl/shop-prices-update", "PriceChangesApproved", map[string]any{"changes": []any{map[string]any{"sku": "MUG", "price": "12", "was": "10"}}}},
	}
	for _, c := range cases {
		h := initH(t, hs[c.id], nil)
		if _, err := h.Handle(ctx, node.NewMockInput(c.port, c.body)); code(err) != node.ErrCodePermanent || !strings.Contains(err.Error(), "no approval") {
			t.Errorf("%s without approval: %v", c.id, err)
		}
		body := map[string]any{"approval": approvedBody}
		for k, v := range c.body {
			body[k] = v
		}
		if _, err := h.Handle(ctx, node.NewMockInput(c.port, body)); code(err) != node.ErrCodeValidation || !strings.Contains(err.Error(), "idempotencyKey") {
			t.Errorf("%s without key: %v", c.id, err)
		}
		if len(f.writes) != 0 {
			t.Fatalf("%s: the shop was asked %v", c.id, f.writes)
		}
		body["idempotencyKey"] = "run-1:" + c.id
		out, err := h.Handle(ctx, node.NewMockInput(c.port, body))
		if err != nil {
			t.Errorf("%s approved: %v", c.id, err)
			continue
		}
		if len(f.writes) != 1 {
			t.Errorf("%s approved: writes %v (%s)", c.id, f.writes, asJSON(t, out))
		}
		f.writes = nil
	}
}

func TestShopOrderCancelBuyerCheck(t *testing.T) {
	f := &writesFake{Fake: &shoptest.Fake{}}
	withWrites(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/shop-order-cancel"], nil)
	_, err := h.Handle(ctx, node.NewMockInput("OrderCancelApproved", map[string]any{
		"orderNumber": "100", "email": "someone@example.com", "approval": approvedBody, "idempotencyKey": "k"}))
	if code(err) != node.ErrCodePermanent || !strings.Contains(err.Error(), "not the asker's") || len(f.writes) != 0 {
		t.Errorf("other email: %v %v", err, f.writes)
	}
	out, err := h.Handle(ctx, node.NewMockInput("OrderCancelApproved", map[string]any{
		"orderNumber": "100", "email": "Jonas@example.com", "approval": approvedBody, "idempotencyKey": "k"}))
	if err != nil || !strings.Contains(asJSON(t, out.Packet("OrderCancelResult").Data()), `"outcome":"done"`) {
		t.Errorf("cancel: %v", err)
	}
}

func TestShopProductTextsConflict(t *testing.T) {
	f := &writesFake{Fake: &shoptest.Fake{}, texts: packet.ProductText{SKU: "MUG", Name: "Mug", MetaTitle: "Changed by staff"}}
	withWrites(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/shop-product-texts-update"], nil)
	out, err := h.Handle(ctx, node.NewMockInput("ProductTextsApproved", map[string]any{
		"sku": "MUG", "changes": []any{map[string]any{"field": "metaTitle", "value": "Blue mug", "was": ""}},
		"approval": approvedBody, "idempotencyKey": "k"}))
	if err != nil {
		t.Fatal(err)
	}
	if d := asJSON(t, out.Packet("ProductTextsSaved").Data()); !strings.Contains(d, `"outcome":"conflict"`) || !strings.Contains(d, `"conflicts":["metaTitle"]`) || len(f.writes) != 0 {
		t.Errorf("%s %v", d, f.writes)
	}
}

func TestShopRiskyOrdersNode(t *testing.T) {
	f := &writesFake{Fake: &shoptest.Fake{}}
	withWrites(t, f)
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/shop-risky-orders"], node.Settings{"highValue": "500"})
	out, err := h.Handle(ctx, node.NewMockInput("ShopReportRequested", map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if d := asJSON(t, out.Packet("RiskyOrders").Data()); !strings.Contains(d, `"reasons":["flagged_review"]`) || strings.Contains(d, "@") {
		t.Errorf("%s", d)
	}
	h = initH(t, hs["flowdsl/shop-risky-orders"], node.Settings{"highValue": "lots"})
	if _, err := h.Handle(ctx, node.NewMockInput("ShopReportRequested", map[string]any{})); code(err) != node.ErrCodeValidation {
		t.Errorf("highValue lots: %v", err)
	}
}

// A shop whose connector only answers the order lookup can't be changed.
func TestShopWritesNotOffered(t *testing.T) {
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/shop-order-hold"], nil)
	_, err := h.Handle(ctx, node.NewMockInput("OrderHoldApproved", map[string]any{"orderNumber": "100", "approval": approvedBody, "idempotencyKey": "k"}))
	if code(err) != node.ErrCodePermanent || !strings.Contains(err.Error(), "does not hold orders") {
		t.Errorf("hold: %v", err)
	}
}
