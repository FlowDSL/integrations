package nodes

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shopops"
)

// Store writes after the owner's OK, and the reads that feed them
// (shopops writes.go). Every write node refuses a packet without an
// approval before it resolves the account; each answers with what
// happened (done, already, refused; saved, unchanged, conflict), so a flow
// can tell the owner, and a retried run changes nothing twice.

// shopNode is what these nodes share: the account and opening its shop as
// the interface a node needs.
type shopNode struct {
	deps    Deps
	account string
}

func (n *shopNode) Init(s node.Settings) (err error) {
	n.account, err = account(s)
	return err
}

func openAs[T any](ctx context.Context, n *shopNode, what string) (T, error) {
	var zero T
	a, err := resolve(ctx, n.deps, n.account)
	if err != nil {
		return zero, err
	}
	t, err := shopops.OpenAs[T](ctx, a)
	if errors.Is(err, shopops.ErrNotSupported) {
		return zero, node.NewNodeError(node.ErrCodePermanent, "this shop's connector does not "+what, err)
	}
	if err != nil {
		return zero, classify(ctx, n.deps, n.account, err)
	}
	return t, nil
}

// failWrite turns the rules' refusals into node errors; nothing was
// changed when any of them is returned.
func (n *shopNode) failWrite(ctx context.Context, port string, err error) error {
	var inv *shopops.InvalidError
	switch {
	case errors.As(err, &inv):
		return node.NewNodeError(node.ErrCodeValidation, "input "+port+": "+inv.Reason, err)
	case errors.Is(err, shopops.ErrNotTheBuyer):
		return node.NewNodeError(node.ErrCodePermanent, "refused: the order's email is not the asker's; nothing was changed", err)
	case errors.Is(err, shopops.ErrOrderNotFound), errors.Is(err, shopops.ErrAmbiguousOrder),
		errors.Is(err, shopops.ErrProductNotFound), errors.Is(err, shopops.ErrPerWebsitePrice):
		return node.NewNodeError(node.ErrCodePermanent, strings.TrimPrefix(err.Error(), "shopops: ")+"; nothing was changed", err)
	case errors.Is(err, shopops.ErrNotSupported):
		return node.NewNodeError(node.ErrCodePermanent, "this shop's connector does not offer this", err)
	}
	return classify(ctx, n.deps, n.account, err)
}

// approved decodes a write packet and refuses it without the owner's OK
// or an idempotency key, before anything else.
func approved[T any](in node.NodeInput, port string, approval func(T) (packet.Approval, string)) (T, error) {
	req, err := decode[T](in, port)
	if err != nil {
		return req, err
	}
	a, key := approval(req)
	if err := approvedBy(port, a); err != nil {
		return req, err
	}
	if err := required(port, map[string]string{"idempotencyKey": key}); err != nil {
		return req, err
	}
	return req, nil
}

// ---- Reads ----

// ShopRiskyOrders is flowdsl/shop-risky-orders: ShopReportRequested →
// RiskyOrders, for the period (default: the last 24 hours).
type ShopRiskyOrders struct {
	shopNode
	rules shopops.RiskRules
}

func (*ShopRiskyOrders) NodeID() string      { return "flowdsl/shop-risky-orders" }
func (*ShopRiskyOrders) OperationID() string { return "shop_risky_orders" }

func (h *ShopRiskyOrders) Init(s node.Settings) error {
	h.rules = shopops.RiskRules{
		HighValue:       strings.TrimSpace(s.GetStringOr("highValue", "")),
		FirstOrder:      boolSetting(s, "firstOrder", true),
		CountriesDiffer: boolSetting(s, "countriesDiffer", true),
	}
	return h.shopNode.Init(s)
}

func (h *ShopRiskyOrders) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	r := reportNode{deps: h.deps, account: h.account}
	since, until, err := r.period(in, 24*time.Hour)
	if err != nil {
		return node.NodeOutput{}, err
	}
	rr, err := openAs[shopops.RiskReads](ctx, &h.shopNode, "read orders for risk")
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.Risky(ctx, rr, h.rules, since, until)
	if err != nil {
		return node.NodeOutput{}, h.failWrite(ctx, "settings", err)
	}
	return emit("RiskyOrders", out)
}

// ShopProductTexts is flowdsl/shop-product-texts: ProductsRequested →
// ProductTexts.
type ShopProductTexts struct{ shopNode }

func (*ShopProductTexts) NodeID() string      { return "flowdsl/shop-product-texts" }
func (*ShopProductTexts) OperationID() string { return "shop_product_texts" }

func (h *ShopProductTexts) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.ProductsRequested](in, "ProductsRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	skus, err := shopops.CheckSKUs(req.SKUs, shopops.MaxProducts)
	if err != nil {
		return node.NodeOutput{}, h.failWrite(ctx, "ProductsRequested", err)
	}
	pe, err := openAs[shopops.ProductEdits](ctx, &h.shopNode, "read product texts")
	if err != nil {
		return node.NodeOutput{}, err
	}
	items, unknown, err := pe.ProductTexts(ctx, req.StoreView, skus)
	if err != nil {
		return node.NodeOutput{}, h.failWrite(ctx, "ProductsRequested", err)
	}
	return emit("ProductTexts", packet.ProductTexts{StoreView: req.StoreView, Items: items, UnknownSKUs: unknown})
}

// ShopProductImages is flowdsl/shop-product-images: ProductsRequested →
// ProductImages.
type ShopProductImages struct{ shopNode }

func (*ShopProductImages) NodeID() string      { return "flowdsl/shop-product-images" }
func (*ShopProductImages) OperationID() string { return "shop_product_images" }

func (h *ShopProductImages) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.ProductsRequested](in, "ProductsRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	skus, err := shopops.CheckSKUs(req.SKUs, shopops.MaxProducts)
	if err != nil {
		return node.NodeOutput{}, h.failWrite(ctx, "ProductsRequested", err)
	}
	pe, err := openAs[shopops.ProductEdits](ctx, &h.shopNode, "read product images")
	if err != nil {
		return node.NodeOutput{}, err
	}
	items, unknown, err := pe.ProductImages(ctx, req.StoreView, skus)
	if err != nil {
		return node.NodeOutput{}, h.failWrite(ctx, "ProductsRequested", err)
	}
	return emit("ProductImages", packet.ProductImages{StoreView: req.StoreView, Items: items, UnknownSKUs: unknown})
}

// ShopPricesRead is flowdsl/shop-prices-read: PricesRequested → Prices.
type ShopPricesRead struct{ shopNode }

func (*ShopPricesRead) NodeID() string      { return "flowdsl/shop-prices-read" }
func (*ShopPricesRead) OperationID() string { return "shop_prices_read" }

func (h *ShopPricesRead) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.PricesRequested](in, "PricesRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	skus, err := shopops.CheckSKUs(req.SKUs, shopops.MaxPriceChanges)
	if err != nil {
		return node.NodeOutput{}, h.failWrite(ctx, "PricesRequested", err)
	}
	pe, err := openAs[shopops.PriceEdits](ctx, &h.shopNode, "read prices")
	if err != nil {
		return node.NodeOutput{}, err
	}
	items, unknown, err := pe.Prices(ctx, req.PriceList, skus)
	if err != nil {
		return node.NodeOutput{}, h.failWrite(ctx, "PricesRequested", err)
	}
	return emit("Prices", packet.Prices{Items: items, UnknownSKUs: unknown})
}

// ---- Writes, each after the owner's OK ----

// ShopOrderCancel is flowdsl/shop-order-cancel: OrderCancelApproved →
// OrderCancelResult. Only the asker's own order, and never a paid or
// shipped one.
type ShopOrderCancel struct{ shopNode }

func (*ShopOrderCancel) NodeID() string      { return "flowdsl/shop-order-cancel" }
func (*ShopOrderCancel) OperationID() string { return "shop_order_cancel" }

func (h *ShopOrderCancel) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := approved(in, "OrderCancelApproved", func(r packet.OrderCancelApproved) (packet.Approval, string) { return r.Approval, r.IdempotencyKey })
	if err != nil {
		return node.NodeOutput{}, err
	}
	a, err := openAs[shopops.OrderActions](ctx, &h.shopNode, "cancel orders")
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.CancelOrder(ctx, a, req)
	if err != nil {
		return node.NodeOutput{}, h.failWrite(ctx, "OrderCancelApproved", err)
	}
	return emit("OrderCancelResult", out)
}

// ShopOrderHold is flowdsl/shop-order-hold: OrderHoldApproved →
// OrderHoldResult.
type ShopOrderHold struct{ shopNode }

func (*ShopOrderHold) NodeID() string      { return "flowdsl/shop-order-hold" }
func (*ShopOrderHold) OperationID() string { return "shop_order_hold" }

func (h *ShopOrderHold) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := approved(in, "OrderHoldApproved", func(r packet.OrderHoldApproved) (packet.Approval, string) { return r.Approval, r.IdempotencyKey })
	if err != nil {
		return node.NodeOutput{}, err
	}
	a, err := openAs[shopops.OrderActions](ctx, &h.shopNode, "hold orders")
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.HoldOrder(ctx, a, req)
	if err != nil {
		return node.NodeOutput{}, h.failWrite(ctx, "OrderHoldApproved", err)
	}
	return emit("OrderHoldResult", out)
}

// ShopProductTextsUpdate is flowdsl/shop-product-texts-update:
// ProductTextsApproved → ProductTextsSaved.
type ShopProductTextsUpdate struct{ shopNode }

func (*ShopProductTextsUpdate) NodeID() string      { return "flowdsl/shop-product-texts-update" }
func (*ShopProductTextsUpdate) OperationID() string { return "shop_product_texts_update" }

func (h *ShopProductTextsUpdate) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := approved(in, "ProductTextsApproved", func(r packet.ProductTextsApproved) (packet.Approval, string) { return r.Approval, r.IdempotencyKey })
	if err != nil {
		return node.NodeOutput{}, err
	}
	pe, err := openAs[shopops.ProductEdits](ctx, &h.shopNode, "change product texts")
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.SaveTexts(ctx, pe, req)
	if err != nil {
		return node.NodeOutput{}, h.failWrite(ctx, "ProductTextsApproved", err)
	}
	return emit("ProductTextsSaved", out)
}

// ShopImageAltUpdate is flowdsl/shop-image-alt-update: ImageAltApproved →
// ImageAltSaved.
type ShopImageAltUpdate struct{ shopNode }

func (*ShopImageAltUpdate) NodeID() string      { return "flowdsl/shop-image-alt-update" }
func (*ShopImageAltUpdate) OperationID() string { return "shop_image_alt_update" }

func (h *ShopImageAltUpdate) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := approved(in, "ImageAltApproved", func(r packet.ImageAltApproved) (packet.Approval, string) { return r.Approval, r.IdempotencyKey })
	if err != nil {
		return node.NodeOutput{}, err
	}
	pe, err := openAs[shopops.ProductEdits](ctx, &h.shopNode, "change image alt text")
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.SaveAltTexts(ctx, pe, req)
	if err != nil {
		return node.NodeOutput{}, h.failWrite(ctx, "ImageAltApproved", err)
	}
	return emit("ImageAltSaved", out)
}

// ShopPricesUpdate is flowdsl/shop-prices-update: PriceChangesApproved →
// PricesUpdated (docs/15 §3).
type ShopPricesUpdate struct{ shopNode }

func (*ShopPricesUpdate) NodeID() string      { return "flowdsl/shop-prices-update" }
func (*ShopPricesUpdate) OperationID() string { return "shop_prices_update" }

func (h *ShopPricesUpdate) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := approved(in, "PriceChangesApproved", func(r packet.PriceChangesApproved) (packet.Approval, string) { return r.Approval, r.IdempotencyKey })
	if err != nil {
		return node.NodeOutput{}, err
	}
	pe, err := openAs[shopops.PriceEdits](ctx, &h.shopNode, "change prices")
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.UpdatePrices(ctx, pe, req)
	if err != nil {
		return node.NodeOutput{}, h.failWrite(ctx, "PriceChangesApproved", err)
	}
	return emit("PricesUpdated", out)
}
