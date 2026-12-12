package shopops

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/flowdsl/integrations/packet"
)

// placed is a Reports that only answers OrdersPlaced, from a list sorted
// by time, a page at a time.
type placed struct {
	orders []Order
	page   int
	calls  int
}

func (p *placed) OpenOrders(context.Context, time.Time, int) ([]Order, bool, error) {
	return nil, false, nil
}
func (p *placed) LowStock(context.Context, int, int) ([]packet.StockItem, bool, error) {
	return nil, false, nil
}
func (p *placed) Returns(context.Context, time.Time, int) ([]packet.ShopReturn, bool, error) {
	return nil, false, ErrNotSupported
}
func (p *placed) CompanyAccounts(context.Context, time.Time, int) ([]packet.CompanyAccount, bool, error) {
	return nil, false, ErrNotSupported
}
func (p *placed) OrdersPlaced(_ context.Context, since, until time.Time, limit int) ([]Order, bool, error) {
	p.calls++
	if p.page > 0 && limit > p.page {
		limit = p.page
	}
	var in []Order
	for _, o := range p.orders {
		if !o.PlacedAt.Before(since) && o.PlacedAt.Before(until) {
			in = append(in, o)
		}
	}
	if len(in) > limit {
		return in[:limit], true, nil
	}
	return in, false, nil
}

func at(t time.Time) *time.Time { return &t }

var t0 = time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC) // a Monday

func TestPlacedAllPagesByTime(t *testing.T) {
	p := &placed{page: 3}
	for i := 0; i < 7; i++ {
		// Two orders share each minute, so pages overlap at their edges.
		p.orders = append(p.orders, Order{OwnerOrder: packet.OwnerOrder{Number: fmt.Sprint(i), Status: packet.OrderProcessing, PlacedAt: at(t0.Add(time.Duration(i/2) * time.Minute))}})
	}
	got, more, err := placedAll(context.Background(), p, t0, t0.Add(time.Hour))
	if err != nil || more || len(got) != 7 {
		t.Fatalf("%d orders, more %v, %v (%d calls)", len(got), more, err, p.calls)
	}
}

func TestPace(t *testing.T) {
	now := t0.Add(3 * time.Hour)
	p := &placed{}
	add := func(weeksBack, n int) {
		for i := 0; i < n; i++ {
			p.orders = append(p.orders, Order{OwnerOrder: packet.OwnerOrder{Number: fmt.Sprintf("%d-%d", weeksBack, i), PlacedAt: at(now.Add(-time.Duration(weeksBack)*7*24*time.Hour - time.Duration(i+1)*time.Minute))}})
		}
	}
	add(1, 10)
	add(2, 12)
	add(3, 8)
	add(4, 11)
	rules := PaceRules{Window: 3 * time.Hour, Weeks: 4, MinUsual: 3, SpikeFactor: 3, LowPercent: 25}
	got, err := Pace(context.Background(), p, rules, now)
	if err != nil || got.Orders != 0 || got.Usual != 10 || got.Signal != packet.PaceStopped || len(got.Past) != 4 || got.Past[1] != 12 {
		t.Fatalf("stopped: %+v %v", got, err)
	}
	add(0, 2)
	if got, _ := Pace(context.Background(), p, rules, now); got.Signal != packet.PaceLow {
		t.Errorf("low: %+v", got)
	}
	add(0, 30) // "0-0".."0-29" again: 30 in the window
	if got, _ := Pace(context.Background(), p, rules, now); got.Signal != packet.PaceSpike {
		t.Errorf("spike: %+v", got)
	}
	quiet := &placed{}
	if got, _ := Pace(context.Background(), quiet, rules, now); got.Signal != packet.PaceTooFew {
		t.Errorf("a quiet shop is not judged: %+v", got)
	}
}

func TestCouponRulesOff(t *testing.T) {
	p := &placed{orders: []Order{
		{OwnerOrder: packet.OwnerOrder{Number: "1", Status: packet.OrderProcessing, PlacedAt: at(t0)}, Coupon: "SALE", Guest: true,
			Discount: &packet.Money{Amount: "50", Currency: "EUR"}, Subtotal: &packet.Money{Amount: "100", Currency: "EUR"}},
		{OwnerOrder: packet.OwnerOrder{Number: "2", Status: packet.OrderCancelled, PlacedAt: at(t0)}, Coupon: "SALE"},
		{OwnerOrder: packet.OwnerOrder{Number: "3", Status: packet.OrderProcessing, PlacedAt: at(t0)}},
	}}
	got, err := CouponCheck(context.Background(), p, CouponRules{}, t0, t0.Add(time.Hour))
	if err != nil || got.Orders != 3 || got.WithCoupon != 1 || got.Flagged != 0 || got.LimitsKnown || got.Coupons[0].TopDiscountPercent != 50 || len(got.Coupons[0].Reasons) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
}

// A shop without the wave-2 reads says so; nothing is made up.
func TestNotSupported(t *testing.T) {
	ctx, p := context.Background(), &placed{}
	if _, err := RefundsToMake(ctx, p, t0, t0.Add(time.Hour), time.Hour); !errors.Is(err, ErrNotSupported) {
		t.Error(err)
	}
	if _, err := SlowMovers(ctx, p, SlowRules{}, t0, t0.Add(time.Hour)); !errors.Is(err, ErrNotSupported) {
		t.Error(err)
	}
	if _, err := CatalogGaps(ctx, p, GapRules{}, nil, t0); !errors.Is(err, ErrNotSupported) {
		t.Error(err)
	}
	if _, err := CartsLeftBehind(ctx, p, t0, t0.Add(time.Hour), "", 10); !errors.Is(err, ErrNotSupported) {
		t.Error(err)
	}
	d, err := ShippingDigest(ctx, p, t0, t0.Add(time.Hour), time.Hour)
	if err != nil || len(d.Shipped) != 0 || d.Shipped == nil {
		t.Errorf("no shipping read: the pick list alone, %+v %v", d, err)
	}
}

func TestMissing(t *testing.T) {
	p := packet.CatalogProduct{DescriptionChars: 40, Images: 1, HasPrice: true, Physical: true}
	got := missing(p, GapRules{Require: []string{packet.GapDescription, packet.GapWeight, packet.GapPrice, packet.GapMetaTitle}, MinDescriptionChars: 80})
	if fmt.Sprint(got) != "[description weight meta_title]" {
		t.Fatal(got)
	}
}
