package shopops

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/flowdsl/integrations/packet"
)

type actions struct {
	orders []OrderState
	sent   int
}

func (a *actions) OrdersNumbered(context.Context, string) ([]OrderState, error) { return a.orders, nil }
func (a *actions) Cancel(context.Context, string) (bool, error)                 { a.sent++; return true, nil }
func (a *actions) Hold(context.Context, string) (bool, error)                   { a.sent++; return true, nil }

func TestCancelRefusals(t *testing.T) {
	ctx := context.Background()
	req := packet.OrderCancelApproved{OrderNumber: "100", Email: "a@example.com"}
	for _, c := range []struct {
		st  OrderState
		why string
	}{
		{OrderState{Review: true}, packet.WhyPaymentReview},
		{OrderState{OnHold: true}, packet.WhyOnHold},
		{OrderState{Shipped: true, Invoiced: true}, packet.WhyShipped},
		{OrderState{Invoiced: true}, packet.WhyPaid},
		{OrderState{Closed: true}, packet.WhyClosed},
	} {
		c.st.Email = "a@example.com"
		a := &actions{orders: []OrderState{c.st}}
		res, err := CancelOrder(ctx, a, req)
		if err != nil || res.Outcome != packet.OutcomeRefused || res.Reason != c.why || a.sent != 0 {
			t.Errorf("%+v: %+v %v sent %d", c.st, res, err, a.sent)
		}
	}
	a := &actions{orders: []OrderState{{Email: "a@example.com"}, {Email: "A@example.com"}}}
	if _, err := CancelOrder(ctx, a, req); !errors.Is(err, ErrAmbiguousOrder) {
		t.Errorf("two of the asker's: %v", err)
	}
	if _, err := CancelOrder(ctx, a, packet.OrderCancelApproved{OrderNumber: "1 OR 1=1", Email: "a@example.com"}); err == nil {
		t.Error("bad number accepted")
	}
}

func TestPriceChecks(t *testing.T) {
	from := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	to := from.Add(7 * 24 * time.Hour)
	for name, ch := range map[string][]packet.PriceChange{
		"twice":         {{SKU: "A", Price: "1", Was: "2"}, {SKU: "A", Price: "3", Was: "2"}},
		"base dated":    {{SKU: "A", Price: "1", Was: "2", From: &from}},
		"special open":  {{SKU: "A", Kind: packet.PriceSpecial, Price: "1", Was: "", From: &from}},
		"unknown kind":  {{SKU: "A", Kind: "tier", Price: "1", Was: "2"}},
		"not a decimal": {{SKU: "A", Price: "1,50", Was: "2"}},
	} {
		if _, err := UpdatePrices(context.Background(), nil, packet.PriceChangesApproved{Changes: ch}); !errors.As(err, new(*InvalidError)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	_ = to
	if !samePrice("19.9", "19.900") || samePrice("19.9", "19.91") || !samePrice("", " ") || samePrice("", "0") {
		t.Error("samePrice")
	}
}
