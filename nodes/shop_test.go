package nodes

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
	"github.com/flowdsl/integrations/shop/shoptest"
)

var fakeStore = &shoptest.Fake{
	Orders: []shop.Order{
		{ID: "1", Email: "jonas.k@example.com", ShopOrder: packet.ShopOrder{Number: "4417", Status: packet.OrderShipped}},
		{ID: "2", Email: "mila@example.com", ShopOrder: packet.ShopOrder{Number: "4420", Status: packet.OrderOnHold, Items: []packet.OrderItem{{Name: "Linen apron", Quantity: 2}}}},
	},
	Tracking: map[string][]packet.Shipment{"1": {{Carrier: "An Post", TrackingNumber: "CP1", TrackingURL: "https://track.example/CP1"}}},
}

func init() {
	shop.Register(fakeProvider, func(context.Context, connect.Account) (shop.Shop, error) { return fakeStore, nil })
}

func TestShopOrderLookup(t *testing.T) {
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/shop-order-lookup"], nil)
	out, err := h.Handle(ctx, node.NewMockInput("OrderLookupRequested", asMap(t, packet.OrderLookupRequested{Email: "Jonas.K@example.com", OrderNumber: "#4417"})))
	if err != nil {
		t.Fatal(err)
	}
	p := out.Packet("OrderLookup")
	if p == nil || p.GetStringOr("match", "") != packet.OrderMatch {
		t.Fatalf("output %v", out.Packets())
	}
	orders, _ := p.Data()["orders"].([]any)
	if len(orders) != 1 || !strings.Contains(asJSON(t, orders), "CP1") {
		t.Errorf("orders %v", orders)
	}
}

func TestShopOrderLookupOtherCustomer(t *testing.T) {
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/shop-order-lookup"], nil)
	out, err := h.Handle(ctx, node.NewMockInput("OrderLookupRequested", asMap(t, packet.OrderLookupRequested{Email: "jonas.k@example.com", OrderNumber: "4420"})))
	if err != nil {
		t.Fatal(err)
	}
	data := asJSON(t, out.Packet("OrderLookup").Data())
	if !strings.Contains(data, `"match":"email_mismatch"`) || strings.Contains(data, "apron") || strings.Contains(data, "on_hold") {
		t.Errorf("output %s", data)
	}
}

func TestShopOrderLookupRefusesBadInput(t *testing.T) {
	creds, hs := setup(t)
	h := initH(t, hs["flowdsl/shop-order-lookup"], nil)
	_, err := h.Handle(ctx, node.NewMockInput("OrderLookupRequested", map[string]any{"email": "nobody"}))
	if code(err) != node.ErrCodeValidation || creds.accountCalls != 0 {
		t.Errorf("bad email: %v (account calls %d)", err, creds.accountCalls)
	}
	_, err = h.Handle(ctx, node.NewMockInput("OrderLookupRequested", map[string]any{"email": "a@b.co", "refund": true}))
	if code(err) != node.ErrCodeValidation {
		t.Errorf("unknown field: %v", err)
	}
	if err := hs["flowdsl/shop-order-lookup"].Init(node.Settings{"account": "p", "maxOrders": 9}); err == nil {
		t.Error("maxOrders 9 accepted")
	}
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
