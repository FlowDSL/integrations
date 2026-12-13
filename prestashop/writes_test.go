package prestashop

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shopops"
)

var ok = packet.Approval{By: "owner-1", At: time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)}

func writable(f *fakeWS, res ...string) {
	f.writable = map[string]bool{}
	for _, r := range res {
		f.writable[r] = true
	}
}

func TestCancelOrder(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	writable(f, "order_histories")
	c := client(t, f, connect.Account{})
	cancel := func(number, email string) (packet.OrderCancelResult, error) {
		return shopops.CancelOrder(ctx, c, packet.OrderCancelApproved{OrderNumber: number, Email: email, Approval: ok, IdempotencyKey: "k1"})
	}

	// Not the asker's order, or no such order: refused before anything is sent.
	if _, err := cancel("QWERTYUIO", "anna.weber@example.com"); !errors.Is(err, shopops.ErrNotTheBuyer) {
		t.Fatalf("other email: %v", err)
	}
	if _, err := cancel("NOTANORDR", "anna.weber@example.com"); !errors.Is(err, shopops.ErrOrderNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	// One reference, two orders of a split cart: ambiguous.
	if _, err := cancel("XKBKNABJK", "anna.weber@example.com"); !errors.Is(err, shopops.ErrAmbiguousOrder) {
		t.Fatalf("split cart: %v", err)
	}
	if got := f.sent(); len(got) != 0 {
		t.Fatalf("sent %v", got)
	}

	// Awaiting bank wire, nothing invoiced: cancelled with one order history row.
	res, err := cancel("#qwertyuio", " ACHATS@acme-btp.example ")
	if err != nil || res.Outcome != packet.OutcomeDone || res.Status != packet.OrderCancelled || res.OrderNumber != "QWERTYUIO" {
		t.Fatalf("cancel: %+v %v", res, err)
	}
	if got := f.sent(); !reflect.DeepEqual(got, []string{"POST order_histories"}) {
		t.Fatalf("sent %v", got)
	}
	w := f.writes[0]
	if !strings.Contains(w.body, "<id_order>4</id_order>") || !strings.Contains(w.body, "<id_order_state>6</id_order_state>") {
		t.Errorf("body %s", w.body)
	}
	if strings.Contains(w.query, "sendemail") {
		t.Errorf("the shop must not e-mail the customer: %s", w.query)
	}
	if f.record("orders", "4")["current_state"] != "6" {
		t.Errorf("state %v", f.record("orders", "4")["current_state"])
	}

	// A retried run changes nothing.
	c2 := client(t, f, connect.Account{})
	res, err = shopops.CancelOrder(ctx, c2, packet.OrderCancelApproved{OrderNumber: "QWERTYUIO", Email: "achats@acme-btp.example", Approval: ok, IdempotencyKey: "k1"})
	if err != nil || res.Outcome != packet.OutcomeAlready || len(f.sent()) != 1 {
		t.Fatalf("again: %+v %v %v", res, err, f.sent())
	}

	// Paid (payment accepted, invoiced): refused, money never moves.
	if res, _ := cancel("OHSATSERP", "bob@other.example"); res.Outcome != packet.OutcomeRefused || res.Reason != packet.WhyPaid {
		t.Errorf("paid: %+v", res)
	}
	// By order id, as PrestaShop also shows it: on backorder and paid.
	if res, _ := cancel("5", "achats@acme-btp.example"); res.Outcome != packet.OutcomeRefused || res.Reason != packet.WhyPaid || res.OrderNumber != "5" {
		t.Errorf("by id: %+v", res)
	}
	// Shipped.
	if res, _ := cancel("1", "anna.weber@example.com"); res.Outcome != packet.OutcomeRefused || res.Reason != packet.WhyShipped {
		t.Errorf("shipped: %+v", res)
	}
	// Already cancelled.
	if res, _ := cancel("AZERTYUIO", "bob@other.example"); res.Outcome != packet.OutcomeAlready {
		t.Errorf("cancelled: %+v", res)
	}
	if got := f.sent(); len(got) != 1 {
		t.Fatalf("sent %v", got)
	}

	// A key without POST on order_histories: the write says which box,
	// and the account is not marked for reconnecting.
	f2 := newFake(t)
	c3 := client(t, f2, connect.Account{})
	_, err = cancel2(ctx, c3, "MLKJHGFDS", "einkauf@baeckerei-mueller.example")
	var ae *AccessError
	if !errors.As(err, &ae) || !ae.Write || ae.Resource != "order_histories" || errors.Is(err, connect.ErrNeedsReconnect) {
		t.Fatalf("no POST: %v", err)
	}
	if !strings.Contains(err.Error(), "may not change order_histories") {
		t.Errorf("message: %v", err)
	}
}

func cancel2(ctx context.Context, c *Client, number, email string) (packet.OrderCancelResult, error) {
	return shopops.CancelOrder(ctx, c, packet.OrderCancelApproved{OrderNumber: number, Email: email, Approval: ok, IdempotencyKey: "k"})
}

func TestCancelNeedsOneCancelledState(t *testing.T) {
	f := newFake(t)
	writable(f, "order_histories")
	for _, s := range f.data["order_states"] {
		if s["id"] == "6" {
			delete(s, "template")
		}
	}
	c := client(t, f, connect.Account{})
	if _, err := c.Cancel(context.Background(), "4"); !errors.Is(err, ErrNoCancelState) {
		t.Fatalf("got %v", err)
	}
	if len(f.sent()) != 0 {
		t.Fatalf("sent %v", f.sent())
	}
}

func TestHoldNotOffered(t *testing.T) {
	f := newFake(t)
	c := client(t, f, connect.Account{})
	_, err := shopops.HoldOrder(context.Background(), c, packet.OrderHoldApproved{OrderNumber: "QWERTYUIO", Approval: ok, IdempotencyKey: "k"})
	if !errors.Is(err, shopops.ErrNotSupported) || len(f.sent()) != 0 {
		t.Fatalf("hold: %v %v", err, f.sent())
	}
}

func TestRiskyOrders(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	c := client(t, f, connect.Account{})
	since := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	until := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	got, err := shopops.Risky(ctx, c, shopops.RiskRules{HighValue: "100", FirstOrder: true, CountriesDiffer: true}, since, until)
	if err != nil {
		t.Fatal(err)
	}
	why := map[string][]string{}
	for _, o := range got.Orders {
		why[o.Number] = o.Reasons
	}
	// OHSATSERP: bob's first order, billed in DE and shipped to FR.
	// POIUYTREZ: jan's first order (payment error is open). AZERTYUIO is
	// cancelled: not listed.
	if !reflect.DeepEqual(why["OHSATSERP"], []string{packet.RiskCountriesDiffer, packet.RiskFirstOrder}) {
		t.Errorf("bob: %v (%+v)", why["OHSATSERP"], got)
	}
	if r := why["POIUYTREZ"]; len(r) == 0 || r[len(r)-1] != packet.RiskFirstOrder {
		t.Errorf("jan: %v", r)
	}
	if _, ok := why["AZERTYUIO"]; ok {
		t.Errorf("cancelled order listed")
	}
	for _, r := range f.requests {
		if r.URL.Path == "/api/addresses" && !strings.Contains(r.URL.RawQuery, "display=%5Bid%2Cid_country%5D") {
			t.Errorf("addresses read beyond the country: %s", r.URL.RawQuery)
		}
	}

	// Without addresses: the countries are left out, the rest still works.
	f2 := newFake(t)
	f2.allowed = map[string]bool{"orders": true, "order_states": true, "currencies": true, "customers": true}
	c2 := client(t, f2, connect.Account{})
	got, err = shopops.Risky(ctx, c2, shopops.RiskRules{FirstOrder: true, CountriesDiffer: true}, since, until)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range got.Orders {
		if o.BillingCountry != "" || o.ShippingCountry != "" {
			t.Errorf("countries without addresses: %+v", o)
		}
	}
}

func TestBaseValue(t *testing.T) {
	for _, c := range []struct{ total, rate, want string }{
		{"105.00", "1.05", "100.000000"}, {"10", "", "10.000000"}, {"10", "0", "10.000000"}, {"", "1", ""},
	} {
		if got := baseValue(c.total, c.rate); got != c.want {
			t.Errorf("%v: %q", c, got)
		}
	}
}

func TestProductTexts(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	writable(f, "products")
	c := client(t, f, connect.Account{})

	items, unknown, err := c.ProductTexts(ctx, "fr", []string{"MUG-1", "DUP", "NOPE", "has space"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(unknown, []string{"DUP", "NOPE", "has space"}) || len(items) != 1 {
		t.Fatalf("unknown %v items %+v", unknown, items)
	}
	if it := items[0]; it.Name != "Tasse bleue" || it.Description != "<p>Une tasse bleue en grès.</p>" || it.MetaKeywords != "tasse" ||
		len(it.Facts) != 1 || it.Facts[0].Value != "Atelier Céramique" {
		t.Errorf("fr: %+v", it)
	}
	if _, _, err := c.ProductTexts(ctx, "de", []string{"MUG-1"}); !errors.As(err, new(*shopops.InvalidError)) {
		t.Errorf("no German: %v", err)
	}
	if _, _, err := c.ProductTexts(ctx, "fr_FR", []string{"MUG-1"}); !errors.As(err, new(*shopops.InvalidError)) {
		t.Errorf("bad code: %v", err)
	}

	// Compare before saving: a changed meta title is a conflict, nothing sent.
	save := func(view string, ch ...packet.ProductTextChange) (packet.ProductTextsSaved, error) {
		return shopops.SaveTexts(ctx, c, packet.ProductTextsApproved{SKU: "MUG-1", StoreView: view, Changes: ch, Approval: ok, IdempotencyKey: "k"})
	}
	res, err := save("fr", packet.ProductTextChange{Field: packet.FieldMetaTitle, Value: "Tasse en grès bleue", Was: "Autre titre"})
	if err != nil || res.Outcome != packet.SaveConflict || len(f.sent()) != 0 {
		t.Fatalf("conflict: %+v %v %v", res, err, f.sent())
	}

	// Saved in French only; English keeps its text.
	res, err = save("fr",
		packet.ProductTextChange{Field: packet.FieldMetaTitle, Value: "Tasse en grès bleue", Was: "Tasse bleue"},
		packet.ProductTextChange{Field: packet.FieldShortDescription, Value: "Tasse bleue, 300 ml", Was: "Tasse bleue, 300 ml"})
	if err != nil || res.Outcome != packet.SaveSaved || !reflect.DeepEqual(res.Saved, []string{packet.FieldMetaTitle}) {
		t.Fatalf("save: %+v %v", res, err)
	}
	if got := f.sent(); !reflect.DeepEqual(got, []string{"PATCH products/10"}) {
		t.Fatalf("sent %v", got)
	}
	body := f.writes[0].body
	if !strings.Contains(body, `<meta_title><language id="2">Tasse en grès bleue</language></meta_title>`) ||
		strings.Contains(body, "description_short") || !strings.Contains(body, "<id>10</id>") {
		t.Errorf("body %s", body)
	}
	items, _, _ = c.ProductTexts(ctx, "en", []string{"MUG-1"})
	if items[0].MetaTitle != "Blue mug" {
		t.Errorf("English changed: %+v", items[0])
	}
	items, _, _ = c.ProductTexts(ctx, "fr", []string{"MUG-1"})
	if items[0].MetaTitle != "Tasse en grès bleue" {
		t.Errorf("French not saved: %+v", items[0])
	}

	// Saving again: unchanged, nothing sent. HTML is kept as it is.
	res, _ = save("fr", packet.ProductTextChange{Field: packet.FieldMetaTitle, Value: "Tasse en grès bleue", Was: "Tasse bleue"})
	if res.Outcome != packet.SaveUnchanged || len(f.sent()) != 1 {
		t.Errorf("again: %+v %v", res, f.sent())
	}
	res, err = save("", packet.ProductTextChange{Field: packet.FieldDescription, Value: "<p>A <b>blue</b> mug & saucer.</p>", Was: "<p>A blue stoneware mug.</p>"})
	if err != nil || res.Outcome != packet.SaveSaved || !strings.Contains(f.writes[1].body, `<language id="1">&lt;p&gt;A &lt;b&gt;blue&lt;/b&gt; mug &amp; saucer.&lt;/p&gt;</language>`) {
		t.Errorf("html: %+v %v %s", res, err, f.writes[1].body)
	}
}

func TestProductTextsOnOlderAndNewerShops(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	writable(f, "products")
	f.version = "1.7.8.11"
	c := client(t, f, connect.Account{})
	_, err := shopops.SaveTexts(ctx, c, packet.ProductTextsApproved{SKU: "TEE", Changes: []packet.ProductTextChange{{Field: packet.FieldMetaTitle, Value: "Tee", Was: ""}}, Approval: ok, IdempotencyKey: "k"})
	if !errors.Is(err, shopops.ErrNotSupported) || len(f.sent()) != 0 {
		t.Errorf("1.7: %v %v", err, f.sent())
	}

	f9 := newFake(t)
	writable(f9, "products")
	f9.version = "9.0.1"
	c9 := client(t, f9, connect.Account{})
	_, err = shopops.SaveTexts(ctx, c9, packet.ProductTextsApproved{SKU: "TEE", Changes: []packet.ProductTextChange{{Field: packet.FieldMetaKeywords, Value: "tee", Was: ""}}, Approval: ok, IdempotencyKey: "k"})
	if !errors.Is(err, shopops.ErrNotSupported) || len(f9.sent()) != 0 {
		t.Errorf("9 keywords: %v %v", err, f9.sent())
	}
}

func TestImagesNotOffered(t *testing.T) {
	c := client(t, newFake(t), connect.Account{})
	if _, _, err := c.ProductImages(context.Background(), "", []string{"MUG-1"}); !errors.Is(err, shopops.ErrNotSupported) {
		t.Errorf("images: %v", err)
	}
}

func TestPrices(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	writable(f, "products", "specific_prices")
	c := client(t, f, connect.Account{TimeZone: "Europe/Paris"})

	items, unknown, err := c.Prices(ctx, "", []string{"MUG-1", "TEE", "DUP"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(unknown, []string{"DUP"}) || len(items) != 2 {
		t.Fatalf("items %+v unknown %v", items, unknown)
	}
	mug := items[0]
	// Only the plain special price: not the group price, the 10% discount
	// or TEE's price from 10 units.
	if mug.Price != "12.5" || mug.Name != "Blue mug" || len(mug.Special) != 1 || mug.Special[0].Price != "10" ||
		!mug.Special[0].From.Equal(time.Date(2026, 12, 19, 23, 0, 0, 0, time.UTC)) || len(items[1].Special) != 0 {
		t.Fatalf("mug %+v tee %+v", mug, items[1])
	}

	from, to := mug.Special[0].From, mug.Special[0].To
	newFrom := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	newTo := time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC)
	upd := func(ch ...packet.PriceChange) (packet.PricesUpdated, error) {
		return shopops.UpdatePrices(ctx, c, packet.PriceChangesApproved{Changes: ch, Approval: ok, IdempotencyKey: "k"})
	}
	// One price changed since the OK: nothing is saved.
	res, err := upd(packet.PriceChange{SKU: "MUG-1", Price: "13.9", Was: "12.5"}, packet.PriceChange{SKU: "TEE", Price: "22", Was: "19"})
	if err != nil || len(res.Conflicts) != 1 || res.Conflicts[0].Now != "20" || len(f.sent()) != 0 {
		t.Fatalf("conflict: %+v %v %v", res, err, f.sent())
	}

	res, err = upd(
		packet.PriceChange{SKU: "MUG-1", Price: "13.9", Was: "12.500000"},
		packet.PriceChange{SKU: "MUG-1", Kind: packet.PriceSpecial, Price: "11", Was: "10", From: from, To: to},
		packet.PriceChange{SKU: "TEE", Kind: packet.PriceSpecial, Price: "18", Was: "", From: &newFrom, To: &newTo},
	)
	if err != nil || res.Count != 3 || len(res.Failed) != 0 {
		t.Fatalf("save: %+v %v", res, err)
	}
	want := []string{"PATCH products/10", "PATCH specific_prices/1", "POST specific_prices"}
	if got := f.sent(); !reflect.DeepEqual(got, want) {
		t.Fatalf("sent %v", got)
	}
	if b := f.writes[0].body; !strings.Contains(b, "<price>13.9</price>") || strings.Count(b, "<") > 9 {
		t.Errorf("product body sends more than the price: %s", b)
	}
	post := f.writes[2].body
	for _, s := range []string{"<id_product>11</id_product>", "<id_group>0</id_group>", "<from_quantity>1</from_quantity>",
		"<reduction>0</reduction>", "<from>2027-01-10 01:00:00</from>", "<to>2027-01-20 01:00:00</to>", "<price>18</price>"} {
		if !strings.Contains(post, s) {
			t.Errorf("POST lacks %s: %s", s, post)
		}
	}
	if f.record("specific_prices", "2")["price"] != "9.000000" {
		t.Errorf("group price changed")
	}

	// Again: unchanged, nothing sent.
	res, _ = upd(packet.PriceChange{SKU: "MUG-1", Price: "13.9", Was: "12.5"})
	if res.Unchanged != 1 || len(f.sent()) != 3 {
		t.Errorf("again: %+v %v", res, f.sent())
	}

	// The shop refuses one: listed, the other still saved.
	f.refuse = map[string]bool{"11": true}
	res, err = upd(packet.PriceChange{SKU: "MUG-1", Price: "14", Was: "13.9"}, packet.PriceChange{SKU: "TEE", Price: "21", Was: "20"})
	if err != nil || res.Count != 1 || len(res.Failed) != 1 || res.Failed[0].SKU != "TEE" || !strings.Contains(res.Failed[0].Reason, "code 85") {
		t.Errorf("refused: %+v %v", res, err)
	}
}

func TestPricesInOneShop(t *testing.T) {
	f := newFake(t)
	writable(f, "products", "specific_prices")
	c := client(t, f, connect.Account{StoreCode: "2"})
	from := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2027, 2, 2, 0, 0, 0, 0, time.UTC)
	_, err := shopops.UpdatePrices(context.Background(), c, packet.PriceChangesApproved{
		Changes: []packet.PriceChange{{SKU: "TEE", Kind: packet.PriceSpecial, Price: "18", From: &from, To: &to}}, Approval: ok, IdempotencyKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.writes[0]; !strings.Contains(w.body, "<id_shop>2</id_shop>") || !strings.Contains(w.query, "id_shop=2") {
		t.Errorf("shop: %+v", w)
	}
}

func TestMissingChanges(t *testing.T) {
	acc := Access{Resources: map[string]Methods{"products": {Get: true, Patch: true}, "specific_prices": {Get: true, Post: true}}}
	got := acc.MissingChanges(Changes["flowdsl/shop-prices-update"])
	if !reflect.DeepEqual(got, []string{"specific_prices PATCH"}) {
		t.Errorf("got %v", got)
	}
	for node := range Changes {
		if _, ok := Needs[node]; !ok {
			t.Errorf("%s changes but reads nothing", node)
		}
	}
}

func TestGroupPrices(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	writable(f, "specific_prices")
	c := client(t, f, connect.Account{TimeZone: "Europe/Paris"})

	for _, bad := range []string{"0", "x", "99"} {
		if _, _, err := c.Prices(ctx, bad, []string{"MUG-1"}); !errors.As(err, new(*shopops.InvalidError)) {
			t.Errorf("list %q: %v", bad, err)
		}
	}
	// Wholesale (group 4): MUG-1 has a fixed group price and a dated one;
	// the every-shop discount and the price for everyone are not the
	// group's. NB-A5 has no group price.
	items, _, err := c.Prices(ctx, "4", []string{"MUG-1", "NB-A5", "TEE"})
	if err != nil {
		t.Fatal(err)
	}
	mug, nb := items[0], items[1]
	if mug.Price != "9" || len(mug.Special) != 1 || mug.Special[0].Price != "8" || nb.Price != "" || len(nb.Special) != 0 {
		t.Fatalf("mug %+v nb %+v", mug, nb)
	}

	upd := func(ch ...packet.PriceChange) (packet.PricesUpdated, error) {
		return shopops.UpdatePrices(ctx, c, packet.PriceChangesApproved{PriceList: "4", Changes: ch, Approval: ok, IdempotencyKey: "k"})
	}
	res, err := upd(
		packet.PriceChange{SKU: "MUG-1", Price: "9.5", Was: "9"},
		packet.PriceChange{SKU: "NB-A5", Price: "24", Was: ""},
		packet.PriceChange{SKU: "TEE", Price: "17", Was: ""},
	)
	if err != nil || res.Count != 2 || len(res.Failed) != 1 || res.Failed[0].SKU != "TEE" || !strings.Contains(res.Failed[0].Reason, "discount") {
		t.Fatalf("save: %+v %v", res, err)
	}
	if got := f.sent(); !reflect.DeepEqual(got, []string{"PATCH specific_prices/2", "POST specific_prices"}) {
		t.Fatalf("sent %v", got)
	}
	post := f.writes[1].body
	for _, s := range []string{"<id_product>12</id_product>", "<id_group>4</id_group>", "<from>0000-00-00 00:00:00</from>", "<id_shop>0</id_shop>"} {
		if !strings.Contains(post, s) {
			t.Errorf("POST lacks %s: %s", s, post)
		}
	}
	if f.record("products", "10")["price"] != "12.500000" {
		t.Errorf("the product's own price changed")
	}
	// Again: unchanged.
	res, _ = upd(packet.PriceChange{SKU: "MUG-1", Price: "9.5", Was: "9"}, packet.PriceChange{SKU: "NB-A5", Price: "24", Was: ""})
	if res.Unchanged != 2 || len(f.sent()) != 2 {
		t.Errorf("again: %+v %v", res, f.sent())
	}
}

func TestGroupPricesInOneShop(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	writable(f, "specific_prices")
	c := client(t, f, connect.Account{StoreCode: "2"})
	// Shop 2 has its own Wholesale price for MUG-1, which wins over the
	// every-shop one; it is the one changed.
	items, _, err := c.Prices(ctx, "4", []string{"MUG-1", "NB-A5"})
	if err != nil || items[0].Price != "8.5" {
		t.Fatalf("%+v %v", items, err)
	}
	res, err := shopops.UpdatePrices(ctx, c, packet.PriceChangesApproved{PriceList: "4", Approval: ok, IdempotencyKey: "k",
		Changes: []packet.PriceChange{{SKU: "MUG-1", Price: "8.9", Was: "8.5"}}})
	if err != nil || res.Count != 1 || !reflect.DeepEqual(f.sent(), []string{"PATCH specific_prices/7"}) {
		t.Fatalf("%+v %v %v", res, err, f.sent())
	}
	if f.record("specific_prices", "2")["price"] != "9.000000" {
		t.Errorf("every-shop row changed")
	}
	// The dated Wholesale price is every shop's: shop 2 gets its own row,
	// and the other shops keep theirs.
	sp := items[0].Special[0]
	res, err = shopops.UpdatePrices(ctx, c, packet.PriceChangesApproved{PriceList: "4", Approval: ok, IdempotencyKey: "k2",
		Changes: []packet.PriceChange{{SKU: "MUG-1", Kind: packet.PriceSpecial, Price: "7.5", Was: "8", From: sp.From, To: sp.To}}})
	if err != nil || res.Count != 1 || f.sent()[1] != "POST specific_prices" || !strings.Contains(f.writes[1].body, "<id_shop>2</id_shop>") ||
		!strings.Contains(f.writes[1].body, "<from>2026-12-20 00:00:00</from>") {
		t.Fatalf("dated: %+v %v %v", res, err, f.writes)
	}
	if f.record("specific_prices", "6")["price"] != "8.000000" {
		t.Errorf("every-shop dated row changed")
	}
}
