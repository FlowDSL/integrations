package magento

import (
	"errors"
	"testing"
	"time"

	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
	"github.com/flowdsl/integrations/shopops"
)

// The Magento client is a shopops.Reports through shop.Open, so the shared
// report nodes and rules work for Magento stores.
func TestReportsThroughSharedRules(t *testing.T) {
	f := newFakeStore(t)
	c := f.client(t)
	var s shop.Shop = c
	r, ok := s.(shopops.Reports)
	if !ok {
		t.Fatal("the magento client is not a shopops.Reports")
	}
	now := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	since := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	open, more, err := r.OpenOrders(ctx, since, 50)
	if err != nil || more {
		t.Fatal(err, more)
	}
	if len(open) != 3 { // 000000146, 000000150 (anna), 000000151: processing
		t.Fatalf("open orders %d: %+v", len(open), open)
	}
	if o := open[0]; o.Status != packet.OrderProcessing || o.Total == nil || o.Total.Currency != "EUR" || o.Paid {
		t.Errorf("first open %+v", o)
	}

	sum, err := shopops.Sales(ctx, r, since, now)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Orders != 5 || len(sum.Totals) != 2 {
		t.Errorf("sales %+v (want EUR and CHF totals)", sum)
	}

	low, err := shopops.Low(ctx, r, 5, 10, now)
	if err != nil || len(low.Items) != 2 || low.Items[0].Threshold != 5 {
		t.Fatalf("low %+v %v", low, err)
	}
	for _, it := range low.Items {
		if it.SKU == "MUG-01" && it.Supplier != "Enamelworks" {
			t.Errorf("supplier %+v", it)
		}
	}

	// Magento Open Source: no returns, no B2B.
	if _, _, err := r.Returns(ctx, since, 10); !errors.Is(err, shopops.ErrNotSupported) {
		t.Errorf("returns on Open Source: %v", err)
	}
	if _, _, err := r.CompanyAccounts(ctx, now, 10); !errors.Is(err, shopops.ErrNotSupported) {
		t.Errorf("companies on Open Source: %v", err)
	}
}

// Single stock: a product's own notify level is its threshold; a product
// above its own level is not low even when it is under the node's level.
func TestLowStockOwnLevel(t *testing.T) {
	f := newFakeStore(t)
	f.noMSI = true
	items, _, err := f.client(t).LowStock(ctx, 5, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].SKU != "MUG-01" || items[0].Threshold != 5 {
		t.Fatalf("BEAN-1K (3, own level 2) must not be low; MUG-01 uses the node's level: %+v", items)
	}
}

func TestAdobeCommerceReturnsAndCompanies(t *testing.T) {
	f := newFakeStore(t)
	f.returns = []map[string]any{
		{"entity_id": 1, "increment_id": "R000001", "order_increment_id": "000000145", "status": "pending", "date_requested": "2026-12-05 10:00:00"},
		{"entity_id": 2, "increment_id": "R000002", "order_increment_id": "000000150", "status": "authorized", "date_requested": "2026-12-06 10:00:00"},
	}
	f.companies = []map[string]any{
		{"id": 31, "company_name": "Acme GmbH", "status": 1, "vat_tax_id": "DE123", "customer_group_id": 2},
		{"id": 32, "company_name": "New Co", "status": 0, "customer_group_id": 2, "super_user_id": 8},
		{"id": 33, "company_name": "Overdrawn AG", "status": 1, "customer_group_id": 2},
	}
	f.credits = []map[string]any{
		{"id": 1, "company_id": 31, "credit_limit": "1000.00", "balance": "-250.00", "available_limit": "750.00", "currency_code": "EUR"},
		{"id": 3, "company_id": 33, "credit_limit": "500.00", "balance": "-620.00", "available_limit": "-120.00", "currency_code": "CHF"},
	}
	c := f.client(t)
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	rets, _, err := c.Returns(ctx, since, 10)
	if err != nil || len(rets) != 2 || rets[0].Status != packet.ReturnRequested || rets[1].Status != packet.ReturnApproved || rets[0].OrderNumber != "000000145" {
		t.Fatalf("returns %+v %v", rets, err)
	}
	acc, _, err := c.CompanyAccounts(ctx, time.Now(), 10)
	if err != nil || len(acc) != 3 {
		t.Fatalf("companies %+v %v", acc, err)
	}
	if a := acc[0]; !a.Active || a.Unpaid == nil || a.Unpaid.Amount != "250.00" || a.OverLimit || a.Risk != packet.RiskNone || a.RegistrationNumber != "DE123" {
		t.Errorf("acme %+v", a)
	}
	if a := acc[1]; a.Active || a.CreditLimit != nil || a.Risk != packet.RiskUnknown || a.CreatedAt == nil || a.CreatedAt.Format("2006-01-02") != "2025-05-01" {
		t.Errorf("pending company, dated by its admin's account: %+v", a)
	}
	got, err := shopops.Accounts(ctx, c, time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC), time.Now())
	if err != nil || len(got.New) != 1 || got.New[0].Company != "New Co" || len(got.Attention) != 1 || got.Attention[0].Company != "Overdrawn AG" {
		t.Errorf("shared rule: new %+v attention %+v (%v)", got.New, got.Attention, err)
	}
	if a := acc[2]; !a.OverLimit || a.Unpaid.Amount != "620.00" || a.Unpaid.Currency != "CHF" || a.Risk != packet.RiskHigh {
		t.Errorf("over limit %+v", a)
	}
}
