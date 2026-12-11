package shopops

import (
	"testing"
	"time"

	"github.com/flowdsl/integrations/packet"
)

func TestCreditMixedCurrenciesNotAddedUp(t *testing.T) {
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	old := now.AddDate(0, 0, -40)
	a := packet.CompanyAccount{CreditLimit: &packet.Money{Amount: "100"}, PaymentDays: 30}
	Credit(&a, []Order{
		{OwnerOrder: packet.OwnerOrder{Total: &packet.Money{Amount: "90", Currency: "EUR"}, PlacedAt: &old}},
		{OwnerOrder: packet.OwnerOrder{Total: &packet.Money{Amount: "90", Currency: "CHF"}, PlacedAt: &old}},
	}, now)
	if a.Unpaid != nil || a.OverLimit || !a.Overdue || a.UnpaidOrders != 2 || a.OldestUnpaidDays != 40 {
		t.Fatalf("%+v", a)
	}
	b := packet.CompanyAccount{CreditLimit: &packet.Money{Amount: "100"}}
	Credit(&b, []Order{
		{OwnerOrder: packet.OwnerOrder{Total: &packet.Money{Amount: "60.10", Currency: "EUR"}}},
		{OwnerOrder: packet.OwnerOrder{Total: &packet.Money{Amount: "40.00", Currency: "EUR"}}},
	}, now)
	if b.Unpaid.Amount != "100.10" || !b.OverLimit || b.Overdue {
		t.Fatalf("%+v", b)
	}
}
