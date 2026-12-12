package magento

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shopops"
)

var ok = packet.Approval{By: "owner-1", At: time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)}

func posts(f *fakeStore) []string {
	var out []string
	for _, s := range f.edits.sent {
		if !strings.HasSuffix(s.path, "-information") {
			out = append(out, s.method+" "+s.view+" "+s.path)
		}
	}
	return out
}

func TestCancelOrder(t *testing.T) {
	ctx := context.Background()
	f := newFakeStore(t)
	f.enableEdits()
	c := f.client(t)
	cancel := func(number, email string) (packet.OrderCancelResult, error) {
		return shopops.CancelOrder(ctx, c, packet.OrderCancelApproved{OrderNumber: number, Email: email, Approval: ok, IdempotencyKey: "k1"})
	}

	// Not the asker's order: refused before anything is sent.
	if _, err := cancel("000000151", "someone@example.com"); !errors.Is(err, shopops.ErrNotTheBuyer) {
		t.Fatalf("other email: %v", err)
	}
	if _, err := cancel("000000999", "jonas.k@example.com"); !errors.Is(err, shopops.ErrOrderNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	if got := posts(f); len(got) != 0 {
		t.Fatalf("sent %v", got)
	}

	res, err := cancel("#000000151", " Jonas.K@Example.com ")
	if err != nil || res.Outcome != packet.OutcomeDone || res.Status != packet.OrderCancelled {
		t.Fatalf("cancel: %+v %v", res, err)
	}
	if got := posts(f); len(got) != 1 || got[0] != "POST  /orders/15/cancel" {
		t.Fatalf("sent %v", got)
	}
	res, err = cancel("000000151", "jonas.k@example.com") // a retried run
	if err != nil || res.Outcome != packet.OutcomeAlready || len(posts(f)) != 1 {
		t.Fatalf("again: %+v %v %v", res, err, posts(f))
	}

	// Complete: closed. Invoiced: paid (a refund, by hand). Shipped first.
	if res, _ := cancel("000000145", "jonas.k@example.com"); res.Outcome != packet.OutcomeRefused || res.Reason != packet.WhyClosed {
		t.Errorf("complete: %+v", res)
	}
	f.orders[1]["items"].([]any)[0].(map[string]any)["qty_invoiced"] = 1
	if res, _ := cancel("000000146", "other.person@example.com"); res.Outcome != packet.OutcomeRefused || res.Reason != packet.WhyPaid {
		t.Errorf("paid: %+v", res)
	}
	f.orders[1]["items"].([]any)[0].(map[string]any)["qty_shipped"] = 1
	if res, _ := cancel("000000146", "other.person@example.com"); res.Reason != packet.WhyShipped {
		t.Errorf("shipped: %+v", res)
	}
	if got := posts(f); len(got) != 1 {
		t.Fatalf("sent %v", got)
	}

	// The same number in two store views: only the asker's order counts.
	if res, err := cancel("000000150", "anna@example.com"); err != nil || res.Outcome != packet.OutcomeDone {
		t.Errorf("anna: %+v %v", res, err)
	}
	if f.orders[2]["state"] != "canceled" || f.orders[3]["state"] != "complete" {
		t.Errorf("states: %v %v", f.orders[2]["state"], f.orders[3]["state"])
	}

	// Magento declines (canCancel false): refused, nothing changed.
	f.orders[4]["state"] = "processing"
	f.orders[4]["items"].([]any)[0].(map[string]any)["qty_invoiced"] = 0
	f.orders[4]["items"].([]any)[0].(map[string]any)["qty_ordered"] = 0
	if res, _ := cancel("000000151", "jonas.k@example.com"); res.Outcome != packet.OutcomeRefused || res.Reason != packet.WhyShopRefused {
		t.Errorf("declined: %+v", res)
	}

	f.denied[ResCancel] = true
	f.orders[1]["items"].([]any)[0].(map[string]any)["qty_invoiced"] = 0
	f.orders[1]["items"].([]any)[0].(map[string]any)["qty_shipped"] = 0
	if _, err := cancel("000000146", "other.person@example.com"); !errors.Is(err, ErrNotAllowed) || !strings.Contains(err.Error(), ResCancel) {
		t.Errorf("not allowed: %v", err)
	}
}

func TestHoldOrder(t *testing.T) {
	ctx := context.Background()
	f := newFakeStore(t)
	f.enableEdits()
	c := f.client(t)
	hold := func(number string) (packet.OrderHoldResult, error) {
		return shopops.HoldOrder(ctx, c, packet.OrderHoldApproved{OrderNumber: number, Approval: ok, IdempotencyKey: "k"})
	}
	if res, err := hold("000000146"); err != nil || res.Outcome != packet.OutcomeDone || res.Status != packet.OrderOnHold {
		t.Fatalf("hold: %+v %v", res, err)
	}
	if res, _ := hold("000000146"); res.Outcome != packet.OutcomeAlready {
		t.Errorf("again: %+v", res)
	}
	if _, err := hold("000000150"); !errors.Is(err, shopops.ErrAmbiguousOrder) {
		t.Errorf("two orders: %v", err)
	}
	if res, _ := hold("000000145"); res.Outcome != packet.OutcomeRefused || res.Reason != packet.WhyClosed {
		t.Errorf("complete: %+v", res)
	}
	f.orders[4]["state"] = "payment_review"
	if res, _ := hold("000000151"); res.Reason != packet.WhyPaymentReview {
		t.Errorf("review: %+v", res)
	}
	if got := posts(f); len(got) != 1 || got[0] != "POST  /orders/12/hold" {
		t.Errorf("sent %v", got)
	}
}

func TestRiskyOrders(t *testing.T) {
	f := newFakeStore(t)
	f.enableEdits()
	f.orders[4]["status"] = "fraud"
	rules := shopops.RiskRules{HighValue: "25", FirstOrder: true, CountriesDiffer: true}
	since, until := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	got, err := shopops.Risky(context.Background(), f.client(t), rules, since, until)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"000000146": "countries_differ,first_order",
		"000000150": "high_value,first_order",
		"000000151": "flagged_fraud",
	}
	if len(got.Orders) != len(want) {
		t.Fatalf("orders %+v", got.Orders)
	}
	for _, o := range got.Orders {
		if strings.Join(o.Reasons, ",") != want[o.Number] {
			t.Errorf("%s: %v", o.Number, o.Reasons)
		}
	}
	if o := got.Orders[0]; o.Number != "000000146" || o.BillingCountry != "DE" || o.ShippingCountry != "NG" {
		t.Errorf("first: %+v", o)
	}
	raw, _ := json.Marshal(got)
	for _, leak := range []string{"@", "Secret", "Private", "4242"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("packet carries %q: %s", leak, raw)
		}
	}
	if _, err := shopops.Risky(context.Background(), f.client(t), shopops.RiskRules{HighValue: "-1"}, since, until); err == nil {
		t.Error("negative high value accepted")
	}
}

func TestProductTexts(t *testing.T) {
	ctx := context.Background()
	f := newFakeStore(t)
	e := f.enableEdits()
	c := f.client(t)

	items, unknown, err := c.ProductTexts(ctx, "", []string{"MUG-01", "NOPE"})
	if err != nil || len(items) != 1 || strings.Join(unknown, ",") != "NOPE" {
		t.Fatalf("read: %+v %v %v", items, unknown, err)
	}
	mug := items[0]
	if mug.Description != "<p>A mug.</p>" || mug.Name != "Enamel mug" {
		t.Errorf("mug: %+v", mug)
	}
	if facts, _ := json.Marshal(mug.Facts); string(facts) != `[{"code":"color","value":"Blue"},{"code":"material","value":"Enamel"}]` {
		t.Errorf("facts: %s", facts)
	}
	if v := f.views[len(f.views)-1]; v != "all" {
		t.Errorf("read in %q, want all", v)
	}
	de, _, _ := c.ProductTexts(ctx, "ch_de", []string{"MUG-01"})
	if de[0].Name != "Emaille-Becher" || de[0].Description != "<p>A mug.</p>" {
		t.Errorf("ch_de: %+v", de[0])
	}

	save := func(view string, ch ...packet.ProductTextChange) (packet.ProductTextsSaved, error) {
		return shopops.SaveTexts(ctx, c, packet.ProductTextsApproved{SKU: "MUG-01", StoreView: view, Changes: ch, Approval: ok, IdempotencyKey: "k"})
	}
	res, err := save("",
		packet.ProductTextChange{Field: packet.FieldMetaTitle, Value: "Blue enamel mug | Roastery", Was: ""},
		packet.ProductTextChange{Field: packet.FieldDescription, Value: "<p>A blue enamel mug.</p>", Was: "<p>A mug.</p>\r\n"})
	if err != nil || res.Outcome != packet.SaveSaved || strings.Join(res.Saved, ",") != "description,metaTitle" {
		t.Fatalf("save: %+v %v", res, err)
	}
	if v := e.values["all"]["MUG-01"]; v["meta_title"] != "Blue enamel mug | Roastery" || v["description"] != "<p>A blue enamel mug.</p>" || v["color"] != "Blue" {
		t.Errorf("stored: %v", v)
	}
	if got := posts(f); len(got) != 1 || got[0] != "PUT all /products/MUG-01" {
		t.Errorf("sent %v", got)
	}
	// Only the changed values are sent.
	body, _ := json.Marshal(e.sent[0].body)
	if strings.Contains(string(body), "color") || strings.Contains(string(body), `"name"`) {
		t.Errorf("body: %s", body)
	}

	// Again: unchanged, nothing sent. Changed since the OK: nothing saved.
	if res, _ := save("", packet.ProductTextChange{Field: packet.FieldMetaTitle, Value: "Blue enamel mug | Roastery", Was: ""}); res.Outcome != packet.SaveUnchanged {
		t.Errorf("again: %+v", res)
	}
	res, _ = save("",
		packet.ProductTextChange{Field: packet.FieldMetaTitle, Value: "New", Was: "Old title"},
		packet.ProductTextChange{Field: packet.FieldShortDescription, Value: "Short", Was: ""})
	if res.Outcome != packet.SaveConflict || strings.Join(res.Conflicts, ",") != "metaTitle" || len(res.Saved) != 0 {
		t.Errorf("conflict: %+v", res)
	}
	if got := posts(f); len(got) != 1 {
		t.Errorf("sent %v", got)
	}

	// A store view's own name; the shared values stay.
	if res, err := save("ch_de", packet.ProductTextChange{Field: packet.FieldName, Value: "Blauer Emaille-Becher", Was: "Emaille-Becher"}); err != nil || res.Outcome != packet.SaveSaved {
		t.Fatalf("ch_de: %+v %v", res, err)
	}
	if e.values["ch_de"]["MUG-01"]["name"] != "Blauer Emaille-Becher" || e.values["all"]["MUG-01"]["name"] != "Enamel mug" {
		t.Errorf("views: %v %v", e.values["ch_de"]["MUG-01"], e.values["all"]["MUG-01"])
	}
	if _, err := save("admin", packet.ProductTextChange{Field: packet.FieldName, Value: "x", Was: "y"}); err == nil {
		t.Error("admin store code accepted")
	}
	if _, err := save("", packet.ProductTextChange{Field: "price", Value: "1", Was: "2"}); err == nil {
		t.Error("unknown field accepted")
	}
}

func TestImageAltText(t *testing.T) {
	ctx := context.Background()
	f := newFakeStore(t)
	e := f.enableEdits()
	c := f.client(t)

	sets, _, err := c.ProductImages(ctx, "", []string{"MUG-01"})
	if err != nil || len(sets) != 1 || len(sets[0].Images) != 2 {
		t.Fatalf("images: %+v %v", sets, err)
	}
	front := sets[0].Images[0]
	if front.ID != "21" || front.Label != "" || front.URL != "https://example.com/media/catalog/product/m/u/mug-01.jpg" || strings.Join(front.Roles, ",") != "image,small_image,thumbnail" {
		t.Errorf("front: %+v", front)
	}

	save := func(ch ...packet.ImageAltChange) (packet.ImageAltSaved, error) {
		return shopops.SaveAltTexts(ctx, c, packet.ImageAltApproved{SKU: "MUG-01", Changes: ch, Approval: ok, IdempotencyKey: "k"})
	}
	res, err := save(packet.ImageAltChange{ImageID: "21", Label: "Blue enamel mug, front", Was: ""},
		packet.ImageAltChange{ImageID: "22", Label: "Blue enamel mug, side", Was: "Mug, side"})
	if err != nil || res.Outcome != packet.SaveSaved || strings.Join(res.Saved, ",") != "21,22" {
		t.Fatalf("save: %+v %v", res, err)
	}
	if e.labels["all"]["MUG-01"]["21"] != "Blue enamel mug, front" {
		t.Errorf("labels: %v", e.labels["all"]["MUG-01"])
	}
	if got := posts(f); len(got) != 2 || got[0] != "PUT all /products/MUG-01/media/21" {
		t.Errorf("sent %v", got)
	}
	// The entry goes back whole: file and roles kept.
	entry := e.sent[0].body["entry"].(map[string]any)
	if entry["file"] != "/m/u/mug-01.jpg" || len(entry["types"].([]any)) != 3 {
		t.Errorf("entry: %v", entry)
	}
	if res, _ := save(packet.ImageAltChange{ImageID: "22", Label: "Other", Was: "Mug, side"}); res.Outcome != packet.SaveConflict {
		t.Errorf("conflict: %+v", res)
	}
	if res, _ := save(packet.ImageAltChange{ImageID: "99", Label: "Gone", Was: ""}); res.Outcome != packet.SaveConflict {
		t.Errorf("removed image: %+v", res)
	}
	f.denied[ResCatalog] = true
	if _, err := save(packet.ImageAltChange{ImageID: "21", Label: "x", Was: "Blue enamel mug, front"}); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("not allowed: %v", err)
	}
}

func TestPrices(t *testing.T) {
	ctx := context.Background()
	f := newFakeStore(t)
	e := f.enableEdits()
	c := f.client(t)

	items, unknown, err := c.Prices(ctx, "", []string{"MUG-01", "FILTER-2", "MUG-SET", "NOPE"})
	if err != nil || len(items) != 2 || strings.Join(unknown, ",") != "MUG-SET,NOPE" {
		t.Fatalf("prices: %+v %v %v", items, unknown, err)
	}
	if m := items[0]; m.Price != "19.95" || m.Currency != "EUR" || len(m.Special) != 1 || m.Special[0].Price != "15" || m.Special[0].From.Day() != 20 {
		t.Errorf("mug: %+v", m)
	}
	if !items[1].PerWebsite {
		t.Errorf("filter: %+v", items[1])
	}
	if _, _, err := c.Prices(ctx, "Wholesale", []string{"MUG-01"}); !errors.Is(err, shopops.ErrNotSupported) {
		t.Errorf("price list: %v", err)
	}

	from, to := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	update := func(ch ...packet.PriceChange) (packet.PricesUpdated, error) {
		return shopops.UpdatePrices(ctx, c, packet.PriceChangesApproved{Changes: ch, Approval: ok, IdempotencyKey: "k"})
	}
	// One price changed since the OK: nothing is saved.
	res, err := update(packet.PriceChange{SKU: "MUG-01", Price: "21.50", Was: "19.95"}, packet.PriceChange{SKU: "BEAN-1K", Price: "52", Was: "48"})
	if err != nil || res.Count != 0 || len(res.Conflicts) != 1 || res.Conflicts[0].Now != "49.99" || len(posts(f)) != 0 {
		t.Fatalf("conflict: %+v %v %v", res, err, posts(f))
	}
	res, err = update(
		packet.PriceChange{SKU: "MUG-01", Price: "21.50", Was: "19.950"},
		packet.PriceChange{SKU: "MUG-01", Kind: packet.PriceSpecial, Price: "14", Was: "15", From: &from, To: &to},
		packet.PriceChange{SKU: "BEAN-1K", Price: "49.99", Was: "45"})
	if err != nil || res.Count != 2 || res.Unchanged != 1 || len(res.Conflicts) != 0 {
		t.Fatalf("update: %+v %v", res, err)
	}
	if got := posts(f); strings.Join(got, ";") != "POST  /products/base-prices;POST  /products/special-price" {
		t.Errorf("sent %v", got)
	}
	if p := e.base["MUG-01"][0]["price"]; p != 21.5 {
		t.Errorf("base: %v", p)
	}
	if sp := e.special["MUG-01"]; len(sp) != 1 || sp[0]["price"] != float64(14) {
		t.Errorf("special: %v", sp)
	}
	if body := e.sent[len(e.sent)-1].body["prices"].([]any)[0].(map[string]any); body["price_from"] != "2026-12-20 00:00:00" || body["store_id"] != float64(0) {
		t.Errorf("special body: %v", body)
	}

	if _, err := update(packet.PriceChange{SKU: "FILTER-2", Price: "11", Was: "12"}); !errors.Is(err, shopops.ErrPerWebsitePrice) {
		t.Errorf("per website: %v", err)
	}
	if _, err := update(packet.PriceChange{SKU: "MUG-01", Price: "0", Was: "21.5"}); err == nil {
		t.Error("zero price accepted")
	}
	if _, err := update(packet.PriceChange{SKU: "MUG-01", Kind: packet.PriceSpecial, Price: "9", Was: "", From: &to, To: &from}); err == nil {
		t.Error("from after to accepted")
	}
	e.refuse = "BEAN-1K"
	res, err = update(packet.PriceChange{SKU: "BEAN-1K", Price: "55", Was: "49.99"})
	if err != nil || res.Count != 0 || len(res.Failed) != 1 || res.Failed[0].SKU != "BEAN-1K" || !strings.HasPrefix(res.Failed[0].Reason, "Invalid attribute") {
		t.Errorf("refused: %+v %v", res, err)
	}
	f.denied[ResCatalog] = true
	if _, err := update(packet.PriceChange{SKU: "MUG-01", Price: "22", Was: "21.5"}); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("not allowed: %v", err)
	}
}
