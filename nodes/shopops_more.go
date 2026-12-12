package nodes

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
	"github.com/flowdsl/integrations/shopops"
)

// More of the owner's reads (shopops more.go). Like the first ones they
// read only, and a shop whose connector can't answer one fails with a
// permanent error that says so.

// stringsSetting reads a list of strings, each checked by ok.
func stringsSetting(s node.Settings, key string, def []string, maxLen int, ok func(string) bool) ([]string, error) {
	v, set := s[key]
	if !set || v == nil {
		return def, nil
	}
	list, isList := v.([]any)
	if ss, isStrings := v.([]string); isStrings {
		for _, x := range ss {
			list = append(list, x)
		}
		isList = true
	}
	if !isList || len(list) > maxLen {
		return nil, node.NewNodeError(node.ErrCodeValidation, fmt.Sprintf("setting %s: a list of at most %d", key, maxLen), nil)
	}
	out := make([]string, 0, len(list))
	for _, x := range list {
		str, isStr := x.(string)
		if !isStr || !ok(str) {
			return nil, node.NewNodeError(node.ErrCodeValidation, fmt.Sprintf("setting %s: %v is not allowed", key, x), nil)
		}
		out = append(out, str)
	}
	return out, nil
}

// ShopShippingDigest is flowdsl/shop-shipping-digest: ShopReportRequested →
// ShippingDigest: what to pick for the orders waiting to ship, and what
// shipped in the period (default: the last 24 hours).
type ShopShippingDigest struct {
	reportNode
	lookback time.Duration
}

func (*ShopShippingDigest) NodeID() string      { return "flowdsl/shop-shipping-digest" }
func (*ShopShippingDigest) OperationID() string { return "shop_shipping_digest" }

func (h *ShopShippingDigest) Init(s node.Settings) error {
	days, err := intSetting(s, "lookbackDays", 30, 1, 180)
	if err != nil {
		return err
	}
	h.lookback = time.Duration(days) * 24 * time.Hour
	return h.init(s)
}

func (h *ShopShippingDigest) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	since, until, err := h.period(in, 24*time.Hour)
	if err != nil {
		return node.NodeOutput{}, err
	}
	rep, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.ShippingDigest(ctx, rep, since, until, h.lookback)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	return emit("ShippingDigest", out)
}

// ShopRefundsList is flowdsl/shop-refunds-list: ShopReportRequested →
// RefundsToMake (made: the period, default a day; to refund: the lookback).
type ShopRefundsList struct {
	reportNode
	lookback time.Duration
}

func (*ShopRefundsList) NodeID() string      { return "flowdsl/shop-refunds-list" }
func (*ShopRefundsList) OperationID() string { return "shop_refunds_list" }

func (h *ShopRefundsList) Init(s node.Settings) error {
	days, err := intSetting(s, "lookbackDays", 30, 1, 180)
	if err != nil {
		return err
	}
	h.lookback = time.Duration(days) * 24 * time.Hour
	return h.init(s)
}

func (h *ShopRefundsList) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	since, until, err := h.period(in, 24*time.Hour)
	if err != nil {
		return node.NodeOutput{}, err
	}
	rep, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.RefundsToMake(ctx, rep, since, until, h.lookback)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	return emit("RefundsToMake", out)
}

// ShopInvoiceLookup is flowdsl/shop-invoice-lookup: OrderLookupRequested →
// InvoiceLookup. The buyer check is shop.Lookup's: no invoice of an order
// that isn't the asker's leaves the node.
type ShopInvoiceLookup struct {
	deps    Deps
	account string
}

func (*ShopInvoiceLookup) NodeID() string      { return "flowdsl/shop-invoice-lookup" }
func (*ShopInvoiceLookup) OperationID() string { return "shop_invoice_lookup" }

func (h *ShopInvoiceLookup) Init(s node.Settings) (err error) {
	h.account, err = account(s)
	return err
}

func (h *ShopInvoiceLookup) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.OrderLookupRequested](in, "OrderLookupRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if shop.NormalizeEmail(req.Email) == "" {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input OrderLookupRequested: email is not an email address", nil)
	}
	a, err := resolve(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	s, err := shop.Open(ctx, a)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	out, err := shopops.InvoiceLookup(ctx, s, req)
	switch {
	case errors.Is(err, shopops.ErrNotSupported):
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodePermanent, "this shop's connector does not read invoices", err)
	case errors.Is(err, shop.ErrWriteAccess):
		if h.deps.Credentials != nil {
			_ = h.deps.Credentials.Invalid(ctx, h.account, err)
		}
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodePermanent, "the shop access can change the shop; connect it again with read-only access", err)
	case err != nil:
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("InvoiceLookup", out)
}

// ShopSlowMovers is flowdsl/shop-slow-movers: ShopReportRequested →
// SlowMovers, sales over the period (default: 90 days).
type ShopSlowMovers struct {
	reportNode
	rules shopops.SlowRules
}

func (*ShopSlowMovers) NodeID() string      { return "flowdsl/shop-slow-movers" }
func (*ShopSlowMovers) OperationID() string { return "shop_slow_movers" }

func (h *ShopSlowMovers) Init(s node.Settings) (err error) {
	if h.rules.AtOrAbove, err = intSetting(s, "atOrAbove", 10, 1, 1000000); err != nil {
		return err
	}
	if h.rules.MaxSold, err = intSetting(s, "maxSold", 0, 0, 100000); err != nil {
		return err
	}
	if h.rules.MaxItems, err = intSetting(s, "maxItems", 50, 1, shopops.MaxItems); err != nil {
		return err
	}
	return h.init(s)
}

func (h *ShopSlowMovers) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	since, until, err := h.period(in, 90*24*time.Hour)
	if err != nil {
		return node.NodeOutput{}, err
	}
	rep, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.SlowMovers(ctx, rep, h.rules, since, until)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	return emit("SlowMovers", out)
}

var (
	gapFields   = map[string]bool{packet.GapDescription: true, packet.GapShortDescription: true, packet.GapImage: true, packet.GapWeight: true, packet.GapPrice: true, packet.GapMetaTitle: true, packet.GapMetaDescription: true}
	storeViewRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
)

// ShopCatalogGaps is flowdsl/shop-catalog-gaps: ShopReportRequested →
// CatalogGaps. The period is not used; the catalog is read as it is now.
type ShopCatalogGaps struct {
	reportNode
	rules shopops.GapRules
	views []string
}

func (*ShopCatalogGaps) NodeID() string      { return "flowdsl/shop-catalog-gaps" }
func (*ShopCatalogGaps) OperationID() string { return "shop_catalog_gaps" }

func (h *ShopCatalogGaps) Init(s node.Settings) (err error) {
	def := []string{packet.GapDescription, packet.GapImage, packet.GapWeight, packet.GapPrice}
	if h.rules.Require, err = stringsSetting(s, "require", def, len(gapFields), func(f string) bool { return gapFields[f] }); err != nil {
		return err
	}
	if h.views, err = stringsSetting(s, "storeViews", nil, 20, storeViewRE.MatchString); err != nil {
		return err
	}
	if h.rules.MinDescriptionChars, err = intSetting(s, "minDescriptionChars", 0, 0, 5000); err != nil {
		return err
	}
	if h.rules.MaxProducts, err = intSetting(s, "maxProducts", 1500, 1, shopops.MaxCatalogRows); err != nil {
		return err
	}
	h.rules.All = boolSetting(s, "includeHidden", false)
	return h.init(s)
}

func (h *ShopCatalogGaps) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	_, until, err := h.period(in, time.Hour)
	if err != nil {
		return node.NodeOutput{}, err
	}
	rep, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.CatalogGaps(ctx, rep, h.rules, h.views, until)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	return emit("CatalogGaps", out)
}

// ShopCouponCheck is flowdsl/shop-coupon-check: ShopReportRequested →
// CouponReport for the period (default: the last 24 hours).
type ShopCouponCheck struct {
	reportNode
	rules shopops.CouponRules
}

func (*ShopCouponCheck) NodeID() string      { return "flowdsl/shop-coupon-check" }
func (*ShopCouponCheck) OperationID() string { return "shop_coupon_check" }

func (h *ShopCouponCheck) Init(s node.Settings) (err error) {
	r := &h.rules
	for _, x := range []struct {
		key           string
		dst           *int
		def, min, max int
	}{
		{"maxUses", &r.MaxUses, 20, 0, 100000},
		{"newAccountDays", &r.NewAccountDays, 2, 0, 90},
		{"maxNewAccounts", &r.MaxNewAccounts, 3, 0, 10000},
		{"maxDiscountPercent", &r.MaxDiscountPercent, 30, 0, 100},
		{"maxGuestOrders", &r.MaxGuestOrders, 0, 0, 10000},
		{"nearLimitPercent", &r.NearLimitPercent, 80, 0, 100},
	} {
		if *x.dst, err = intSetting(s, x.key, x.def, x.min, x.max); err != nil {
			return err
		}
	}
	return h.init(s)
}

func (h *ShopCouponCheck) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	since, until, err := h.period(in, 24*time.Hour)
	if err != nil {
		return node.NodeOutput{}, err
	}
	rep, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.CouponCheck(ctx, rep, h.rules, since, until)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	return emit("CouponReport", out)
}

// ShopCartsLeft is flowdsl/shop-carts-left: ShopReportRequested → CartsLeft.
// By default the carts last changed between 25 and 1 hours ago, so a cart
// still being filled isn't counted as left.
type ShopCartsLeft struct {
	reportNode
	idle     time.Duration
	minValue string
	maxCarts int
}

func (*ShopCartsLeft) NodeID() string      { return "flowdsl/shop-carts-left" }
func (*ShopCartsLeft) OperationID() string { return "shop_carts_left" }

var decimalRE = regexp.MustCompile(`^\d{1,9}(\.\d{1,4})?$`)

func (h *ShopCartsLeft) Init(s node.Settings) (err error) {
	hours, err := intSetting(s, "idleHours", 1, 0, 72)
	if err != nil {
		return err
	}
	h.idle = time.Duration(hours) * time.Hour
	switch v := s["minValue"].(type) {
	case nil:
	case string:
		h.minValue = v
	case float64:
		h.minValue = strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		h.minValue = strconv.Itoa(v)
	default:
		return node.NewNodeError(node.ErrCodeValidation, "setting minValue: a decimal amount", nil)
	}
	if h.minValue != "" && !decimalRE.MatchString(h.minValue) {
		return node.NewNodeError(node.ErrCodeValidation, "setting minValue: a decimal amount", nil)
	}
	if h.maxCarts, err = intSetting(s, "maxCarts", 30, 1, shopops.MaxCarts); err != nil {
		return err
	}
	return h.init(s)
}

func (h *ShopCartsLeft) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.ShopReportRequested](in, "ShopReportRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	since, until, err := h.period(in, 24*time.Hour)
	if err != nil {
		return node.NodeOutput{}, err
	}
	if req.Until == nil { // a cart touched in the last idle hours may still become an order
		until = until.Add(-h.idle)
		if req.Since == nil {
			since = since.Add(-h.idle)
		}
		if !since.Before(until) {
			return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input ShopReportRequested: since must be before now minus idleHours", nil)
		}
	}
	rep, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.CartsLeftBehind(ctx, rep, since, until, h.minValue, h.maxCarts)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	return emit("CartsLeft", out)
}

// ShopOrderPace is flowdsl/shop-order-pace: ShopReportRequested → OrderPace:
// the orders in the window ending at until (default: now) against the same
// window in past weeks.
type ShopOrderPace struct {
	reportNode
	rules shopops.PaceRules
}

func (*ShopOrderPace) NodeID() string      { return "flowdsl/shop-order-pace" }
func (*ShopOrderPace) OperationID() string { return "shop_order_pace" }

func (h *ShopOrderPace) Init(s node.Settings) (err error) {
	hours, err := intSetting(s, "windowHours", 3, 1, 24)
	if err != nil {
		return err
	}
	h.rules.Window = time.Duration(hours) * time.Hour
	r := &h.rules
	for _, x := range []struct {
		key           string
		dst           *int
		def, min, max int
	}{
		{"weeks", &r.Weeks, 4, 1, 8},
		{"minUsual", &r.MinUsual, 3, 1, 100000},
		{"spikeFactor", &r.SpikeFactor, 3, 0, 100},
		{"lowPercent", &r.LowPercent, 25, 0, 100},
	} {
		if *x.dst, err = intSetting(s, x.key, x.def, x.min, x.max); err != nil {
			return err
		}
	}
	return h.init(s)
}

func (h *ShopOrderPace) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	_, until, err := h.period(in, time.Hour)
	if err != nil {
		return node.NodeOutput{}, err
	}
	rep, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.Pace(ctx, rep, h.rules, until)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	return emit("OrderPace", out)
}
