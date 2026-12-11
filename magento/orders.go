package magento

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

// Field names below are those of Magento's service contracts:
// Sales/Api/Data/OrderInterface, OrderItemInterface, ShipmentInterface and
// ShipmentTrackInterface (magento/magento2, 2.4-develop, read 2026-12-11).

type mOrder struct {
	EntityID          json.Number  `json:"entity_id"`
	IncrementID       string       `json:"increment_id"`
	State             string       `json:"state"`
	Status            string       `json:"status"`
	CustomerEmail     string       `json:"customer_email"`
	CustomerFirstname string       `json:"customer_firstname"`
	OrderCurrencyCode string       `json:"order_currency_code"`
	GrandTotal        json.Number  `json:"grand_total"`
	TotalRefunded     json.Number  `json:"total_refunded"`
	StoreID           json.Number  `json:"store_id"`
	StoreName         string       `json:"store_name"`
	CreatedAt         string       `json:"created_at"`
	UpdatedAt         string       `json:"updated_at"`
	Items             []mOrderItem `json:"items"`
}

type mOrderItem struct {
	SKU          string      `json:"sku"`
	Name         string      `json:"name"`
	QtyOrdered   json.Number `json:"qty_ordered"`
	QtyShipped   json.Number `json:"qty_shipped"`
	QtyRefunded  json.Number `json:"qty_refunded"`
	Price        json.Number `json:"price"`
	ParentItemID json.Number `json:"parent_item_id"`
}

type mShipment struct {
	IncrementID string   `json:"increment_id"`
	CreatedAt   string   `json:"created_at"`
	Tracks      []mTrack `json:"tracks"`
}

type mTrack struct {
	TrackNumber string `json:"track_number"`
	CarrierCode string `json:"carrier_code"`
	Title       string `json:"title"`
}

type mList[T any] struct {
	Items      []T `json:"items"`
	TotalCount int `json:"total_count"`
}

// search is a searchCriteria query: filter groups are ANDed, filters in a
// group ORed (developer.adobe.com/commerce/webapi/rest/use-rest/
// performing-searches).
type search struct {
	groups   [][]filter
	sort     string
	desc     bool
	pageSize int
}

type filter struct{ field, value, cond string }

func (s search) values() url.Values {
	q := url.Values{}
	for g, fs := range s.groups {
		for i, f := range fs {
			p := fmt.Sprintf("searchCriteria[filter_groups][%d][filters][%d]", g, i)
			q.Set(p+"[field]", f.field)
			q.Set(p+"[value]", f.value)
			q.Set(p+"[condition_type]", f.cond)
		}
	}
	if s.sort != "" {
		dir := "ASC"
		if s.desc {
			dir = "DESC"
		}
		q.Set("searchCriteria[sortOrders][0][field]", s.sort)
		q.Set("searchCriteria[sortOrders][0][direction]", dir)
	}
	ps := s.pageSize
	if ps <= 0 || ps > MaxPageSize {
		ps = MaxPageSize
	}
	q.Set("searchCriteria[pageSize]", strconv.Itoa(ps))
	q.Set("searchCriteria[currentPage]", "1")
	return q
}

// An order number as a customer writes it: "#000000145", "145", "ORD-7".
var orderNumberRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// LookupOrder finds the order of the person who asked (see shop.Shop).
//
// By number: the order with that increment id. A store with several store
// views numbers each one separately, so the same number can belong to two
// orders; the one with the asker's email is taken. Customers often leave
// out the leading zeros ("145" for "000000145"): when no order has the
// number as written, the asker's own recent orders are compared with the
// zeros removed, so a short number never finds someone else's order.
//
// By email: the asker's newest order, and how many they have.
func (c *Client) LookupOrder(ctx context.Context, req packet.OrderLookupRequested, opt shop.LookupOptions) (packet.OrderLookup, error) {
	email := strings.TrimSpace(req.Email)
	out := packet.OrderLookup{Email: email, Match: packet.OrderNotFound, LookedUpBy: "email"}
	if email == "" || strings.ContainsAny(email, " ,%") || !strings.Contains(email, "@") {
		return out, fmt.Errorf("magento: %q is not an email address", email)
	}
	byEmail := search{groups: [][]filter{{{"customer_email", email, "eq"}}}, sort: "created_at", desc: true}

	var found *mOrder
	if raw := strings.TrimSpace(req.OrderNumber); raw != "" {
		out.LookedUpBy, out.OrderNumber = "orderNumber", raw
		num := strings.TrimPrefix(strings.ReplaceAll(raw, " ", ""), "#")
		if !orderNumberRE.MatchString(num) {
			return out, nil
		}
		var exact mList[mOrder]
		if err := c.get(ctx, "/orders", search{groups: [][]filter{{{"increment_id", num, "eq"}}}, pageSize: 20}.values(), &exact); err != nil {
			return out, err
		}
		for i := range exact.Items {
			if shop.SameEmail(exact.Items[i].CustomerEmail, email) {
				found = &exact.Items[i]
				break
			}
		}
		if found == nil && len(exact.Items) > 0 {
			out.Match = packet.OrderEmailMismatch
			return out, nil
		}
		if found == nil {
			byEmail.pageSize = 50
			var mine mList[mOrder]
			if err := c.get(ctx, "/orders", byEmail.values(), &mine); err != nil {
				return out, err
			}
			want := strings.TrimLeft(num, "0")
			for i := range mine.Items {
				o := &mine.Items[i]
				if want != "" && strings.TrimLeft(o.IncrementID, "0") == want && shop.SameEmail(o.CustomerEmail, email) {
					found = o
					break
				}
			}
		}
	} else {
		byEmail.pageSize = 1
		var mine mList[mOrder]
		if err := c.get(ctx, "/orders", byEmail.values(), &mine); err != nil {
			return out, err
		}
		out.OrdersForEmail = mine.TotalCount
		if len(mine.Items) > 0 && shop.SameEmail(mine.Items[0].CustomerEmail, email) {
			found = &mine.Items[0]
		}
	}
	if found == nil {
		return out, nil
	}
	o, err := c.order(ctx, found, opt)
	if err != nil {
		return out, err
	}
	out.Match, out.Order = packet.OrderMatch, o
	return out, nil
}

func (c *Client) order(ctx context.Context, m *mOrder, opt shop.LookupOptions) (*packet.ShopOrder, error) {
	o := &packet.ShopOrder{
		Number:            m.IncrementID,
		StatusCode:        m.Status,
		PlacedAt:          parseTime(m.CreatedAt),
		Currency:          strings.ToUpper(m.OrderCurrencyCode),
		GrandTotal:        m.GrandTotal.String(),
		CustomerFirstName: m.CustomerFirstname,
		Items:             []packet.OrderItem{},
		Shipments:         []packet.ShopShipment{},
		Tracking:          "included",
	}
	if t := parseTime(m.UpdatedAt); !t.IsZero() {
		o.UpdatedAt = &t
	}
	if r := m.TotalRefunded.String(); r != "" && num(m.TotalRefunded) > 0 {
		o.RefundedTotal = r
	}
	if lines := strings.Split(strings.TrimSpace(m.StoreName), "\n"); len(lines) > 0 {
		o.StoreName = strings.TrimSpace(lines[len(lines)-1])
	}
	if id, err := m.StoreID.Int64(); err == nil {
		o.StoreCode = c.storeCode(ctx, int(id))
	}
	shippedAny := false
	for _, it := range m.Items {
		if it.ParentItemID.String() != "" && it.ParentItemID.String() != "0" {
			continue // the child of a configurable or bundle product: its parent is listed
		}
		if len(o.Items) == 100 {
			break
		}
		li := packet.OrderItem{SKU: it.SKU, Name: it.Name, QtyOrdered: num(it.QtyOrdered), QtyShipped: num(it.QtyShipped), QtyRefunded: num(it.QtyRefunded), Price: it.Price.String()}
		if li.QtyShipped > 0 {
			shippedAny = true
		}
		o.Items = append(o.Items, li)
	}
	var ships mList[mShipment]
	err := c.get(ctx, "/shipments", search{groups: [][]filter{{{"order_id", m.EntityID.String(), "eq"}}}, sort: "created_at", pageSize: 50}.values(), &ships)
	switch {
	case errors.Is(err, ErrNotAllowed):
		o.Tracking = "not_allowed"
	case err != nil:
		return nil, err
	}
	for _, s := range ships.Items {
		sh := packet.ShopShipment{Number: s.IncrementID, ShippedAt: parseTime(s.CreatedAt), Tracks: []packet.ShopTrack{}}
		for _, t := range s.Tracks {
			if len(sh.Tracks) == 20 {
				break
			}
			tr := packet.ShopTrack{Carrier: t.Title, CarrierCode: t.CarrierCode, Number: t.TrackNumber}
			if tr.Carrier == "" {
				tr.Carrier = t.CarrierCode
			}
			tr.URL = shop.TrackingURL(opt.TrackingLinks[t.CarrierCode], t.TrackNumber)
			sh.Tracks = append(sh.Tracks, tr)
		}
		o.Shipments = append(o.Shipments, sh)
		shippedAny = true
	}
	o.Status = status(m.State, shippedAny)
	return o, nil
}

// status maps Magento's order states (Sales/Model/Order.php: new,
// pending_payment, processing, complete, closed, canceled, holded,
// payment_review) to the shared ones. Magento records no delivery:
// "complete" means invoiced and shipped.
func status(state string, shippedAny bool) string {
	switch state {
	case "new", "pending_payment", "payment_review":
		return packet.StatusPending
	case "processing":
		if shippedAny {
			return packet.StatusPartlyShipped
		}
		return packet.StatusProcessing
	case "complete":
		return packet.StatusShipped
	case "closed":
		return packet.StatusRefunded
	case "canceled":
		return packet.StatusCancelled
	case "holded":
		return packet.StatusOnHold
	}
	return packet.StatusUnknown
}

// parseTime reads Magento's "2026-12-01 10:15:00" (UTC) and RFC 3339.
func parseTime(s string) time.Time {
	for _, layout := range []string{"2006-01-02 15:04:05", time.RFC3339} {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func num(n json.Number) float64 {
	f, _ := n.Float64()
	return f
}
