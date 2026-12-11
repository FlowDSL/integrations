package nodes

import (
	"context"
	"errors"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shopops"
)

// clock is the time the owner's reads use for "now" (tests replace it).
var clock = time.Now

// reportNode is what the owner's read nodes share: the account and opening
// its shop's Reports.
type reportNode struct {
	deps    Deps
	account string
}

func (r *reportNode) init(s node.Settings) (err error) {
	r.account, err = account(s)
	return err
}

// period reads the request and returns [since, until), with since defaulting
// to until minus def.
func (r *reportNode) period(in node.NodeInput, def time.Duration) (time.Time, time.Time, error) {
	req, err := decode[packet.ShopReportRequested](in, "ShopReportRequested")
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	until := clock().UTC()
	if req.Until != nil {
		until = req.Until.UTC()
	}
	since := until.Add(-def)
	if req.Since != nil {
		since = req.Since.UTC()
	}
	if !since.Before(until) {
		return time.Time{}, time.Time{}, node.NewNodeError(node.ErrCodeValidation, "input ShopReportRequested: since must be before until", nil)
	}
	if until.Sub(since) > 366*24*time.Hour {
		return time.Time{}, time.Time{}, node.NewNodeError(node.ErrCodeValidation, "input ShopReportRequested: the period is longer than a year", nil)
	}
	return since, until, nil
}

func (r *reportNode) open(ctx context.Context) (shopops.Reports, error) {
	a, err := resolve(ctx, r.deps, r.account)
	if err != nil {
		return nil, err
	}
	rep, err := shopops.Open(ctx, a)
	if errors.Is(err, shopops.ErrNotSupported) {
		return nil, node.NewNodeError(node.ErrCodePermanent, "this shop's connector does not offer the owner's reports", err)
	}
	if err != nil {
		return nil, classify(ctx, r.deps, r.account, err)
	}
	return rep, nil
}

func (r *reportNode) fail(ctx context.Context, err error) error {
	if errors.Is(err, shopops.ErrNotSupported) {
		return node.NewNodeError(node.ErrCodePermanent, "this shop's connector does not offer this report", err)
	}
	return classify(ctx, r.deps, r.account, err)
}

// ShopOrdersReview is flowdsl/shop-orders-review: ShopReportRequested →
// OrdersToReview. It reads the open orders placed in the lookback and keeps
// those the owner's rules flag. until is "now" for the ages.
type ShopOrdersReview struct {
	reportNode
	rules    shopops.Rules
	lookback time.Duration
}

func (*ShopOrdersReview) NodeID() string      { return "flowdsl/shop-orders-review" }
func (*ShopOrdersReview) OperationID() string { return "shop_orders_review" }

func (h *ShopOrdersReview) Init(s node.Settings) error {
	unpaid, err := intSetting(s, "unpaidAfterHours", 72, 0, 2160)
	if err != nil {
		return err
	}
	unshipped, err := intSetting(s, "unshippedAfterHours", 48, 0, 2160)
	if err != nil {
		return err
	}
	days, err := intSetting(s, "lookbackDays", 30, 1, 180)
	if err != nil {
		return err
	}
	h.rules = shopops.Rules{
		UnpaidAfter: time.Duration(unpaid) * time.Hour, UnshippedAfter: time.Duration(unshipped) * time.Hour,
		PaymentErrors: boolSetting(s, "paymentErrors", true), Backorders: boolSetting(s, "backorders", true), OnHold: boolSetting(s, "onHold", true),
	}
	h.lookback = time.Duration(days) * 24 * time.Hour
	return h.init(s)
}

func (h *ShopOrdersReview) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	_, until, err := h.period(in, time.Hour)
	if err != nil {
		return node.NodeOutput{}, err
	}
	rep, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.Review(ctx, rep, h.rules, until, h.lookback)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	return emit("OrdersToReview", out)
}

// ShopStockLow is flowdsl/shop-stock-low: ShopReportRequested → LowStock.
type ShopStockLow struct {
	reportNode
	atOrBelow, maxItems int
}

func (*ShopStockLow) NodeID() string      { return "flowdsl/shop-stock-low" }
func (*ShopStockLow) OperationID() string { return "shop_stock_low" }

func (h *ShopStockLow) Init(s node.Settings) (err error) {
	if h.atOrBelow, err = intSetting(s, "atOrBelow", 5, 0, 100000); err != nil {
		return err
	}
	if h.maxItems, err = intSetting(s, "maxItems", 50, 1, shopops.MaxItems); err != nil {
		return err
	}
	return h.init(s)
}

func (h *ShopStockLow) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	_, until, err := h.period(in, time.Hour)
	if err != nil {
		return node.NodeOutput{}, err
	}
	rep, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.Low(ctx, rep, h.atOrBelow, h.maxItems, until)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	return emit("LowStock", out)
}

// ShopSalesSummary is flowdsl/shop-sales-summary: ShopReportRequested →
// SalesSummary, for [since, until), by default the last 24 hours.
type ShopSalesSummary struct{ reportNode }

func (*ShopSalesSummary) NodeID() string               { return "flowdsl/shop-sales-summary" }
func (*ShopSalesSummary) OperationID() string          { return "shop_sales_summary" }
func (h *ShopSalesSummary) Init(s node.Settings) error { return h.init(s) }

func (h *ShopSalesSummary) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	since, until, err := h.period(in, 24*time.Hour)
	if err != nil {
		return node.NodeOutput{}, err
	}
	rep, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.Sales(ctx, rep, since, until)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	return emit("SalesSummary", out)
}

// ShopReturnsList is flowdsl/shop-returns-list: ShopReportRequested →
// ReturnsToReview, the returns opened or changed since (default: a day).
type ShopReturnsList struct{ reportNode }

func (*ShopReturnsList) NodeID() string               { return "flowdsl/shop-returns-list" }
func (*ShopReturnsList) OperationID() string          { return "shop_returns_list" }
func (h *ShopReturnsList) Init(s node.Settings) error { return h.init(s) }

func (h *ShopReturnsList) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	since, until, err := h.period(in, 24*time.Hour)
	if err != nil {
		return node.NodeOutput{}, err
	}
	rep, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.ListReturns(ctx, rep, since, until)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	return emit("ReturnsToReview", out)
}

// ShopCompanyAccounts is flowdsl/shop-company-accounts: ShopReportRequested
// → CompanyAccounts: B2B accounts new since since (default: a week), and
// those over their limit, overdue or high risk.
type ShopCompanyAccounts struct{ reportNode }

func (*ShopCompanyAccounts) NodeID() string               { return "flowdsl/shop-company-accounts" }
func (*ShopCompanyAccounts) OperationID() string          { return "shop_company_accounts" }
func (h *ShopCompanyAccounts) Init(s node.Settings) error { return h.init(s) }

func (h *ShopCompanyAccounts) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	since, until, err := h.period(in, 7*24*time.Hour)
	if err != nil {
		return node.NodeOutput{}, err
	}
	rep, err := h.open(ctx)
	if err != nil {
		return node.NodeOutput{}, err
	}
	out, err := shopops.Accounts(ctx, rep, since, until)
	if err != nil {
		return node.NodeOutput{}, h.fail(ctx, err)
	}
	return emit("CompanyAccounts", out)
}
