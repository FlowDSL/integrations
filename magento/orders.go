package magento

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

// Field names below are those of Magento's service contracts:
// Sales/Api/Data/OrderInterface, OrderItemInterface, ShipmentInterface and
// ShipmentTrackInterface (magento/magento2, 2.4-develop, read 2026-12-11).

// mOrder is all the client decodes of an order. Addresses, payment and the
// customer's other details are in Magento's answer but not here, so they
// are never decoded.
type mOrder struct {
	EntityID            json.Number  `json:"entity_id"`
	IncrementID         string       `json:"increment_id"`
	State               string       `json:"state"`
	Status              string       `json:"status"`
	CustomerEmail       string       `json:"customer_email"`
	CreatedAt           string       `json:"created_at"`
	ShippingDescription string       `json:"shipping_description"`
	Items               []mOrderItem `json:"items"`
}

type mOrderItem struct {
	Name         string      `json:"name"`
	QtyOrdered   json.Number `json:"qty_ordered"`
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
	page     int // from 1; 0 is 1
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
	page := s.page
	if page < 1 {
		page = 1
	}
	q.Set("searchCriteria[currentPage]", strconv.Itoa(page))
	return q
}

// OrdersByNumber returns the orders with that increment id. A store with
// several store views numbers each one separately, so two orders can share
// a number; shop.Lookup keeps the one with the asker's email.
func (c *Client) OrdersByNumber(ctx context.Context, number string) ([]shop.Order, error) {
	var list mList[mOrder]
	if err := c.get(ctx, "/orders", search{groups: [][]filter{{{"increment_id", number, "eq"}}}, pageSize: 10}.values(), &list); err != nil {
		return nil, err
	}
	return c.orders(ctx, list.Items), nil
}

// OrdersByEmail returns the newest orders placed with that email, at most
// limit. Magento's search matches the email ignoring case (MySQL's
// default collation); shop.Lookup checks it exactly.
func (c *Client) OrdersByEmail(ctx context.Context, email string, limit int) ([]shop.Order, error) {
	if limit < 1 || limit > 20 {
		limit = 20
	}
	var list mList[mOrder]
	q := search{groups: [][]filter{{{"customer_email", email, "eq"}}}, sort: "created_at", desc: true, pageSize: limit}.values()
	if err := c.get(ctx, "/orders", q, &list); err != nil {
		return nil, err
	}
	return c.orders(ctx, list.Items), nil
}

// Track adds the order's shipments and their tracking numbers. Without
// Magento_Sales::shipment the order stays as it is: a status, no tracking.
func (c *Client) Track(ctx context.Context, o *shop.Order) error {
	var ships mList[mShipment]
	err := c.get(ctx, "/shipments", search{groups: [][]filter{{{"order_id", o.ID, "eq"}}}, sort: "created_at", pageSize: 50}.values(), &ships)
	if errors.Is(err, ErrNotAllowed) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, s := range ships.Items {
		shipped := parseTime(s.CreatedAt)
		for _, t := range s.Tracks {
			sh := packet.Shipment{Carrier: first(t.Title, t.CarrierCode), TrackingNumber: t.TrackNumber, ShippedAt: shipped}
			o.Shipments = append(o.Shipments, sh)
		}
		if len(s.Tracks) == 0 {
			o.Shipments = append(o.Shipments, packet.Shipment{ShippedAt: shipped})
		}
	}
	if len(ships.Items) > 0 && o.Status == packet.OrderProcessing {
		o.Status = packet.OrderPartlyShipped
	}
	return nil
}

func (c *Client) orders(ctx context.Context, list []mOrder) []shop.Order {
	out := make([]shop.Order, 0, len(list))
	for i := range list {
		out = append(out, c.order(ctx, &list[i]))
	}
	return out
}

func (c *Client) order(ctx context.Context, m *mOrder) shop.Order {
	o := shop.Order{ID: m.EntityID.String(), Email: m.CustomerEmail}
	o.Number, o.ShopStatus, o.ShippingMethod = m.IncrementID, m.Status, m.ShippingDescription
	o.Status = status(m.State)
	o.PlacedAt = parseTime(m.CreatedAt)
	for _, it := range m.Items {
		if it.ParentItemID.String() != "" && it.ParentItemID.String() != "0" {
			continue // the child of a configurable or bundle product: its parent is listed
		}
		q, _ := it.QtyOrdered.Float64()
		o.Items = append(o.Items, packet.OrderItem{Name: it.Name, Quantity: int(q)})
	}
	return o
}

// status maps Magento's order states (Sales/Model/Order.php: new,
// pending_payment, processing, complete, closed, canceled, holded,
// payment_review) to the shared ones. "new" is an order placed and not yet
// invoiced (e.g. bank transfer, cash on delivery): being processed for the
// customer. "complete" is invoiced and shipped; Magento records no
// delivery. Track turns processing with a shipment into partly_shipped.
func status(state string) string {
	switch state {
	case "pending_payment", "payment_review":
		return packet.OrderPendingPayment
	case "new", "processing":
		return packet.OrderProcessing
	case "complete":
		return packet.OrderShipped
	case "closed":
		return packet.OrderRefunded
	case "canceled":
		return packet.OrderCancelled
	case "holded":
		return packet.OrderOnHold
	}
	return packet.OrderUnknown
}

func first(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// parseTime reads Magento's "2026-12-01 10:15:00" (UTC) and RFC 3339.
func parseTime(s string) *time.Time {
	for _, layout := range []string{"2006-01-02 15:04:05", time.RFC3339} {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			t = t.UTC()
			return &t
		}
	}
	return nil
}

func num(n json.Number) float64 {
	f, _ := n.Float64()
	return f
}
