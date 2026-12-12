package magento

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shopops"
)

// The owner's own reads (shopops.Reports), so the shared shop-* report
// nodes and their rules work for Magento stores. Everything here is GET.
//
//   - OpenOrders, OrdersPlaced: /V1/orders (Magento_Sales::actions_view).
//   - LowStock: see LowStock (Magento_InventoryApi::source, or
//     Magento_Catalog::catalog_inventory, and Magento_Catalog::products).
//   - Returns: /V1/returns, Adobe Commerce's returns (RMA). Magento Open
//     Source has no such route: shopops.ErrNotSupported.
//   - CompanyAccounts: /V1/company and /V1/companyCredits, Adobe Commerce
//     B2B. Without B2B: shopops.ErrNotSupported.
var _ shopops.Reports = (*Client)(nil)

// mOwnerOrder is what the owner's reads decode of an order: no address,
// payment or contact details.
type mOwnerOrder struct {
	EntityID          json.Number     `json:"entity_id"`
	IncrementID       string          `json:"increment_id"`
	State             string          `json:"state"`
	Status            string          `json:"status"`
	CustomerID        json.Number     `json:"customer_id"`
	CreatedAt         string          `json:"created_at"`
	UpdatedAt         string          `json:"updated_at"`
	GrandTotal        json.Number     `json:"grand_total"`
	TotalPaid         json.Number     `json:"total_paid"`
	OrderCurrencyCode string          `json:"order_currency_code"`
	TotalQtyOrdered   json.Number     `json:"total_qty_ordered"`
	CouponCode        string          `json:"coupon_code"`
	DiscountAmount    json.Number     `json:"discount_amount"` // negative in Magento's answers (to be confirmed); read as its size
	Subtotal          json.Number     `json:"subtotal"`
	CustomerIsGuest   json.RawMessage `json:"customer_is_guest"` // 0 or 1; a boolean is read too
	Items             []struct {
		SKU            string      `json:"sku"`
		Name           string      `json:"name"`
		QtyOrdered     json.Number `json:"qty_ordered"`
		QtyShipped     json.Number `json:"qty_shipped"`
		QtyCanceled    json.Number `json:"qty_canceled"`
		QtyRefunded    json.Number `json:"qty_refunded"`
		QtyBackordered json.Number `json:"qty_backordered"`
		ParentItemID   json.Number `json:"parent_item_id"`
	} `json:"items"`
	ExtensionAttributes struct {
		// Adobe Commerce B2B: the company the order was placed for.
		CompanyOrderAttributes *struct {
			CompanyName string `json:"company_name"`
		} `json:"company_order_attributes"`
	} `json:"extension_attributes"`
}

// openStates are the order states that are not finished.
const openStates = "new,pending_payment,payment_review,processing,holded"

// OpenOrders: orders placed at or after since and still open, oldest first.
func (c *Client) OpenOrders(ctx context.Context, since time.Time, limit int) ([]shopops.Order, bool, error) {
	return c.ownerOrders(ctx, [][]filter{
		{{"created_at", magentoTime(since), "gteq"}},
		{{"state", openStates, "in"}},
	}, limit)
}

// OrdersPlaced: orders placed in [since, until), with their lines.
func (c *Client) OrdersPlaced(ctx context.Context, since, until time.Time, limit int) ([]shopops.Order, bool, error) {
	return c.ownerOrders(ctx, [][]filter{
		{{"created_at", magentoTime(since), "gteq"}},
		{{"created_at", magentoTime(until), "lt"}},
	}, limit)
}

func (c *Client) ownerOrders(ctx context.Context, groups [][]filter, limit int) ([]shopops.Order, bool, error) {
	if limit < 1 || limit > MaxPageSize {
		limit = MaxPageSize
	}
	var list mList[mOwnerOrder]
	if err := c.get(ctx, "/orders", search{groups: groups, sort: "created_at", pageSize: limit}.values(), &list); err != nil {
		return nil, false, err
	}
	out := make([]shopops.Order, 0, len(list.Items))
	for _, m := range list.Items {
		out = append(out, ownerOrder(m))
	}
	return out, list.TotalCount > len(list.Items), nil
}

func ownerOrder(m mOwnerOrder) shopops.Order {
	o := shopops.Order{CustomerID: zeroless(m.CustomerID.String())}
	o.Number, o.ShopStatus, o.Status = m.IncrementID, m.Status, status(m.State)
	o.PlacedAt, o.UpdatedAt = parseTime(m.CreatedAt), parseTime(m.UpdatedAt)
	if t := m.GrandTotal.String(); t != "" {
		o.Total = &packet.Money{Amount: t, Currency: strings.ToUpper(m.OrderCurrencyCode)}
	}
	o.Paid = num(m.GrandTotal) > 0 && num(m.TotalPaid) >= num(m.GrandTotal)
	o.OnHold = m.State == "holded"
	o.Failed = m.Status == "fraud"
	o.Items = int(num(m.TotalQtyOrdered))
	if ca := m.ExtensionAttributes.CompanyOrderAttributes; ca != nil {
		o.Company = ca.CompanyName
	}
	for _, it := range m.Items {
		if p := it.ParentItemID.String(); p != "" && p != "0" {
			continue
		}
		if num(it.QtyBackordered) > 0 {
			o.Backorder = true
		}
		o.Lines = append(o.Lines, packet.SalesLine{SKU: it.SKU, Name: it.Name, Quantity: int(num(it.QtyOrdered))})
		left := int(num(it.QtyOrdered) - num(it.QtyShipped) - num(it.QtyCanceled) - num(it.QtyRefunded))
		if o.ToShip == nil {
			o.ToShip = []packet.SalesLine{}
		}
		if left > 0 {
			o.ToShip = append(o.ToShip, packet.SalesLine{SKU: it.SKU, Name: it.Name, Quantity: left})
		}
	}
	cur := strings.ToUpper(m.OrderCurrencyCode)
	o.Coupon = strings.TrimSpace(m.CouponCode)
	if d := strings.TrimPrefix(m.DiscountAmount.String(), "-"); d != "" && num(m.DiscountAmount) != 0 {
		o.Discount = &packet.Money{Amount: d, Currency: cur}
	}
	if s := m.Subtotal.String(); s != "" {
		o.Subtotal = &packet.Money{Amount: s, Currency: cur}
	}
	o.Guest = truthy(m.CustomerIsGuest)
	return o
}

// supplierAttribute is the product attribute read as the supplier, when a
// store has one by that code.
const supplierAttribute = "supplier"

// LowStock (shopops.Reports): items at or below their own low-stock level
// where Magento has one, else atOrBelow. Threshold says which was used.
//   - Single stock: a product's own "notify for quantity below" level
//     (notify_stock_qty, when it doesn't use the store default). Magento's
//     low-stock route is asked for atOrBelow, so a product whose own level
//     is higher than atOrBelow and whose quantity lies between the two is
//     not found.
//   - Stock per source: the source items' notify levels are not in the
//     source-item read, so atOrBelow is the threshold. A product low in a
//     source other than the default one names the source as its variant.
//
// Quantities are rounded down to whole units (packet.StockItem.Quantity).
func (c *Client) LowStock(ctx context.Context, atOrBelow, limit int) ([]packet.StockItem, bool, error) {
	lv, err := c.StockAtOrBelow(ctx, float64(atOrBelow), StockOptions{MaxItems: limit, Attributes: []string{supplierAttribute}})
	if err != nil {
		return nil, false, err
	}
	out := make([]packet.StockItem, 0, len(lv.Items))
	for _, it := range lv.Items {
		s := packet.StockItem{SKU: it.SKU, Name: first(it.Name, it.SKU), Quantity: int(math.Floor(it.Quantity)), Threshold: atOrBelow, Supplier: it.Attributes[supplierAttribute]}
		if it.Level > 0 {
			s.Threshold = int(math.Floor(it.Level))
			if s.Quantity > s.Threshold {
				continue
			}
		}
		if it.Source != "" && it.Source != "default" {
			s.Variant = "source " + it.Source
		}
		out = append(out, s)
	}
	return out, lv.Truncated, nil
}

// mReturn is an Adobe Commerce return (Magento_Rma). The field names follow
// Adobe's RMA REST schema; they are to be confirmed on an Adobe Commerce
// store (docs/14 §3).
type mReturn struct {
	EntityID         json.Number `json:"entity_id"`
	IncrementID      string      `json:"increment_id"`
	OrderIncrementID string      `json:"order_increment_id"`
	Status           string      `json:"status"`
	DateRequested    string      `json:"date_requested"`
}

// Returns: Adobe Commerce returns requested at or after since, oldest
// first. Magento Open Source has no returns: shopops.ErrNotSupported.
func (c *Client) Returns(ctx context.Context, since time.Time, limit int) ([]packet.ShopReturn, bool, error) {
	if limit < 1 || limit > MaxPageSize {
		limit = MaxPageSize
	}
	var list mList[mReturn]
	q := search{groups: [][]filter{{{"date_requested", magentoTime(since), "gteq"}}}, sort: "date_requested", pageSize: limit}.values()
	err := c.get(ctx, "/returns", q, &list)
	var me *Error
	if errors.As(err, &me) && me.NotFound() {
		return nil, false, shopops.ErrNotSupported
	}
	if err != nil {
		return nil, false, err
	}
	out := make([]packet.ShopReturn, 0, len(list.Items))
	for _, m := range list.Items {
		out = append(out, packet.ShopReturn{
			ID: first(m.IncrementID, m.EntityID.String()), OrderNumber: m.OrderIncrementID,
			Status: returnStatus(m.Status), ShopStatus: m.Status, RequestedAt: parseTime(m.DateRequested),
		})
	}
	return out, list.TotalCount > len(list.Items), nil
}

// returnStatus maps Adobe Commerce return statuses to the shared ones.
func returnStatus(s string) string {
	switch s {
	case "pending":
		return packet.ReturnRequested
	case "authorized", "partially_authorized":
		return packet.ReturnApproved
	case "received", "received_on_item":
		return packet.ReturnReceived
	case "rejected", "rejected_on_item", "denied":
		return packet.ReturnDenied
	case "closed", "processed_closed", "approved_on_item":
		return packet.ReturnCompleted
	}
	return packet.ReturnUnknown
}

// mCompany and mCredit follow Adobe Commerce B2B's Company and
// CompanyCredit REST schemas (docs/14 §5); to be confirmed on a B2B store.
type mCompany struct {
	ID              json.Number `json:"id"`
	CompanyName     string      `json:"company_name"`
	LegalName       string      `json:"legal_name"`
	Status          json.Number `json:"status"` // 0 pending approval, 1 active, 2 rejected, 3 blocked
	VatTaxID        string      `json:"vat_tax_id"`
	ResellerID      string      `json:"reseller_id"`
	CustomerGroupID json.Number `json:"customer_group_id"`
	SuperUserID     json.Number `json:"super_user_id"`
}

type mCredit struct {
	CompanyID      json.Number `json:"company_id"`
	CreditLimit    json.Number `json:"credit_limit"`
	Balance        json.Number `json:"balance"`
	AvailableLimit json.Number `json:"available_limit"`
	CurrencyCode   string      `json:"currency_code"`
}

// CompanyAccounts: Adobe Commerce B2B companies with their credit. A
// company waiting for approval (status 0) is not active; a blocked one
// (3) is high risk. Unpaid is what the company owes on its credit: the
// limit minus what is still available (Adobe documents credit_limit,
// balance and available_limit; the sign of balance is to be confirmed on
// a B2B store, available_limit is not ambiguous). OverLimit when nothing
// is available and something is owed beyond the limit. Magento's company
// credit has no payment days, so Overdue stays false. Without B2B:
// shopops.ErrNotSupported.
func (c *Client) CompanyAccounts(ctx context.Context, now time.Time, limit int) ([]packet.CompanyAccount, bool, error) {
	if limit < 1 || limit > MaxPageSize {
		limit = MaxPageSize
	}
	var companies mList[mCompany]
	err := c.get(ctx, "/company/", search{pageSize: limit}.values(), &companies)
	var me *Error
	if errors.As(err, &me) && me.NotFound() {
		return nil, false, shopops.ErrNotSupported
	}
	if err != nil {
		return nil, false, err
	}
	credits := map[string]mCredit{}
	var cl mList[mCredit]
	switch err := c.get(ctx, "/companyCredits/", search{pageSize: MaxPageSize}.values(), &cl); {
	case err == nil:
		for _, cr := range cl.Items {
			credits[cr.CompanyID.String()] = cr
		}
	case errors.Is(err, ErrNotAllowed), errors.As(err, &me) && me.NotFound():
		// No credit: accounts come without limits.
	default:
		return nil, false, err
	}
	out := make([]packet.CompanyAccount, 0, len(companies.Items))
	for _, m := range companies.Items {
		st, _ := m.Status.Int64()
		a := packet.CompanyAccount{
			ID: m.ID.String(), Company: first(m.CompanyName, m.LegalName), RegistrationNumber: m.VatTaxID,
			Group: zeroless(m.CustomerGroupID.String()), Active: st == 1, Risk: packet.RiskUnknown,
		}
		if cr, ok := credits[a.ID]; ok {
			cur := strings.ToUpper(cr.CurrencyCode)
			if cr.CreditLimit.String() != "" {
				a.CreditLimit = &packet.Money{Amount: cr.CreditLimit.String(), Currency: cur}
			}
			if cr.CreditLimit.String() != "" && cr.AvailableLimit.String() != "" {
				lim, ok1 := new(big.Rat).SetString(cr.CreditLimit.String())
				av, ok2 := new(big.Rat).SetString(cr.AvailableLimit.String())
				if ok1 && ok2 {
					if owed := new(big.Rat).Sub(lim, av); owed.Sign() > 0 {
						a.Unpaid = &packet.Money{Amount: owed.FloatString(2), Currency: cur}
					}
				}
				a.OverLimit = num(cr.AvailableLimit) < 0
			}
			a.Risk = packet.RiskNone
			if a.OverLimit {
				a.Risk = packet.RiskHigh
			}
		}
		if st == 3 {
			a.Risk = packet.RiskHigh
		}
		if st == 0 {
			// A request waiting for approval. Magento's company read has no
			// date; the company admin's account is made with the request,
			// so its creation date dates the request (shopops.Accounts
			// lists accounts created in the period as new).
			a.CreatedAt = c.customerCreated(ctx, m.SuperUserID.String())
		}
		out = append(out, a)
	}
	return out, companies.TotalCount > len(companies.Items), nil
}

// customerCreated is a customer's created_at, or nil without access.
func (c *Client) customerCreated(ctx context.Context, id string) *time.Time {
	if _, err := strconv.ParseUint(id, 10, 63); err != nil || id == "0" {
		return nil
	}
	var cu struct {
		CreatedAt string `json:"created_at"`
	}
	if err := c.get(ctx, "/customers/"+id, nil, &cu); err != nil {
		return nil
	}
	return parseTime(cu.CreatedAt)
}

// magentoTime is a time as Magento's filters take it (UTC, no zone).
func magentoTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") }

func zeroless(s string) string {
	if s == "0" {
		return ""
	}
	return s
}
