package nodes

import (
	"context"
	"fmt"
	"net/mail"
	"regexp"
	"strings"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

func openShop(ctx context.Context, d Deps, profileID string) (shop.Shop, error) {
	a, err := resolve(ctx, d, profileID)
	if err != nil {
		return nil, err
	}
	s, err := shop.Open(ctx, a)
	if err != nil {
		return nil, classify(ctx, d, profileID, err)
	}
	return s, nil
}

func emailField(port, v string) error {
	a, err := mail.ParseAddress(strings.TrimSpace(v))
	if err != nil || a.Name != "" || a.Address != strings.TrimSpace(v) {
		return node.NewNodeError(node.ErrCodeValidation, "input "+port+": email is not an email address", err)
	}
	return nil
}

// ShopOrderLookup is flowdsl/shop-order-lookup: OrderLookupRequested →
// OrderLookup. Returns the order only when its email matches the asker's.
type ShopOrderLookup struct {
	deps    Deps
	account string
	links   map[string]string
}

func (*ShopOrderLookup) NodeID() string      { return "flowdsl/shop-order-lookup" }
func (*ShopOrderLookup) OperationID() string { return "shop_order_lookup" }

var carrierCodeRE = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)

func (h *ShopOrderLookup) Init(s node.Settings) (err error) {
	h.links = map[string]string{}
	if raw, ok := s["trackingLinks"]; ok && raw != nil {
		m, ok := raw.(map[string]any)
		if !ok || len(m) > 30 {
			return node.NewNodeError(node.ErrCodeValidation, `setting "trackingLinks" must map up to 30 carrier codes to links`, nil)
		}
		for code, v := range m {
			t, _ := v.(string)
			if !carrierCodeRE.MatchString(code) || shop.TrackingURL(t, "1") == "" || len(t) > 500 {
				return node.NewNodeError(node.ErrCodeValidation, fmt.Sprintf(`setting "trackingLinks": %q needs an https link with {number} in it`, code), nil)
			}
			h.links[code] = t
		}
	}
	h.account, err = account(s)
	return err
}

func (h *ShopOrderLookup) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.OrderLookupRequested](in, "OrderLookupRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if err := emailField("OrderLookupRequested", req.Email); err != nil {
		return node.NodeOutput{}, err
	}
	if shop.ReplyElsewhere(req) {
		// An answer would go to someone else: the shop is not even asked.
		lookedUpBy := "email"
		if strings.TrimSpace(req.OrderNumber) != "" {
			lookedUpBy = "orderNumber"
		}
		return emit("OrderLookup", packet.OrderLookup{Match: packet.OrderReplyElsewhere, LookedUpBy: lookedUpBy,
			Email: strings.TrimSpace(req.Email), OrderNumber: strings.TrimSpace(req.OrderNumber)})
	}
	s, err := openShop(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	res, err := s.LookupOrder(ctx, req, shop.LookupOptions{TrackingLinks: h.links})
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	if res.Order != nil && res.Match != packet.OrderMatch {
		// A provider must never hand over an order that isn't the asker's.
		res.Order = nil
	}
	return emit("OrderLookup", res)
}

// ShopLowStock is flowdsl/shop-low-stock: StockRequested → StockLevels.
type ShopLowStock struct {
	deps    Deps
	account string
	opt     shop.StockOptions
}

func (*ShopLowStock) NodeID() string      { return "flowdsl/shop-low-stock" }
func (*ShopLowStock) OperationID() string { return "shop_low_stock" }

var attributeCodeRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,59}$`)

func (h *ShopLowStock) Init(s node.Settings) (err error) {
	if h.opt.MaxItems, err = intSetting(s, "maxItems", 100, 1, 300); err != nil {
		return err
	}
	h.opt.Attributes = nil
	if raw, ok := s["attributes"]; ok && raw != nil {
		list, ok := raw.([]any)
		if !ok || len(list) > 5 {
			return node.NewNodeError(node.ErrCodeValidation, `setting "attributes" must list up to 5 attribute codes`, nil)
		}
		for _, v := range list {
			code, _ := v.(string)
			if !attributeCodeRE.MatchString(code) {
				return node.NewNodeError(node.ErrCodeValidation, fmt.Sprintf(`setting "attributes": %q is not an attribute code`, code), nil)
			}
			h.opt.Attributes = append(h.opt.Attributes, code)
		}
	}
	h.account, err = account(s)
	return err
}

func (h *ShopLowStock) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.StockRequested](in, "StockRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if len(req.SKUs) > 100 {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input StockRequested: at most 100 skus", nil)
	}
	s, err := openShop(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	res, err := s.LowStock(ctx, req, h.opt)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("StockLevels", res)
}

// ShopCustomer is flowdsl/shop-customer: CustomerLookupRequested →
// CustomerLookup.
type ShopCustomer struct {
	deps    Deps
	account string
}

func (*ShopCustomer) NodeID() string      { return "flowdsl/shop-customer" }
func (*ShopCustomer) OperationID() string { return "shop_customer" }

func (h *ShopCustomer) Init(s node.Settings) (err error) {
	h.account, err = account(s)
	return err
}

func (h *ShopCustomer) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.CustomerLookupRequested](in, "CustomerLookupRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if err := emailField("CustomerLookupRequested", req.Email); err != nil {
		return node.NodeOutput{}, err
	}
	s, err := openShop(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	res, err := s.Customer(ctx, req)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("CustomerLookup", res)
}
