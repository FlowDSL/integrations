package magento

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shopops"
)

// Store writes after the owner's OK (wave 3), and the reads that feed them.
// The rules (buyer check, compare before saving, money never moves) are in
// shopops writes.go; this file is Magento's side, with the routes and ACL
// resources of magento/magento2 2.4-develop's webapi.xml (read 2026-12-12):
//
//   - Cancel: POST /V1/orders/:id/cancel (Magento_Sales::cancel). Magento
//     cancels only when Order::canCancel() allows it and answers false
//     otherwise.
//   - Hold: POST /V1/orders/:id/hold (Magento_Sales::hold).
//   - Product texts: PUT /V1/products/:sku (Magento_Catalog::products, the
//     resource that also reads products).
//   - Alt text: PUT /V1/products/:sku/media/:entryId, the image's label
//     (Magento_Catalog::catalog, not ::products).
//   - Prices: POST /V1/products/base-prices and /V1/products/special-price
//     (Magento_Catalog::catalog); read with the -information routes, POSTs
//     that change nothing.
//
// The store view decides where a text or label is saved: the store view's
// code, or "all" for the values every store view shares. Magento's REST
// path processor treats "all" as the admin store (store id 0), and a path
// without a code as the default store view, so a write never goes without
// a code.
var (
	_ shopops.OrderActions = (*Client)(nil)
	_ shopops.RiskReads    = (*Client)(nil)
	_ shopops.ProductEdits = (*Client)(nil)
	_ shopops.PriceEdits   = (*Client)(nil)
)

// Resources the writes need, beyond the reads'.
const (
	ResCancel  = "Magento_Sales::cancel"
	ResHold    = "Magento_Sales::hold"
	ResCatalog = "Magento_Catalog::catalog" // image labels and prices
)

// allViews is Magento's store code for the values every store view shares.
const allViews = "all"

func scope(storeView string) (string, error) {
	if storeView == "" {
		return allViews, nil
	}
	if !storeCodeRE.MatchString(storeView) || storeView == "admin" {
		return "", fmt.Errorf("%w: store code %q", ErrBadAddress, storeView)
	}
	return storeView, nil
}

// ---- Orders ----

type mActionOrder struct {
	EntityID      json.Number `json:"entity_id"`
	IncrementID   string      `json:"increment_id"`
	State         string      `json:"state"`
	Status        string      `json:"status"`
	CustomerEmail string      `json:"customer_email"`
	Items         []struct {
		QtyInvoiced  json.Number `json:"qty_invoiced"`
		QtyShipped   json.Number `json:"qty_shipped"`
		ParentItemID json.Number `json:"parent_item_id"`
	} `json:"items"`
}

// OrdersNumbered (shopops.OrderActions): the orders whose increment_id is
// number, in any store view.
func (c *Client) OrdersNumbered(ctx context.Context, number string) ([]shopops.OrderState, error) {
	var list mList[mActionOrder]
	q := search{groups: [][]filter{{{"increment_id", number, "eq"}}}, pageSize: 10}.values()
	q.Set("fields", "items[entity_id,increment_id,state,status,customer_email,items[qty_invoiced,qty_shipped,parent_item_id]],total_count")
	if err := c.get(ctx, "/orders", q, &list); err != nil {
		return nil, err
	}
	out := make([]shopops.OrderState, 0, len(list.Items))
	for _, m := range list.Items {
		o := shopops.OrderState{ID: m.EntityID.String(), Number: m.IncrementID, Email: m.CustomerEmail,
			Status: status(m.State), ShopStatus: m.Status}
		switch m.State {
		case "canceled":
			o.Cancelled = true
		case "complete", "closed":
			o.Closed = true
		case "holded":
			o.OnHold = true
		case "payment_review":
			o.Review = true
		}
		for _, it := range m.Items {
			if num(it.QtyInvoiced) > 0 {
				o.Invoiced = true
			}
			if num(it.QtyShipped) > 0 {
				o.Shipped = true
			}
		}
		out = append(out, o)
	}
	return out, nil
}

func (c *Client) orderAction(ctx context.Context, id, action string) (bool, error) {
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		return false, fmt.Errorf("magento: order id %q", id)
	}
	var ok bool
	if err := c.send(ctx, http.MethodPost, c.acct.StoreCode, "/orders/"+id+"/"+action, struct{}{}, &ok); err != nil {
		return false, err
	}
	return ok, nil
}

// Cancel (shopops.OrderActions): Magento's own canCancel() decides; false
// when it declines.
func (c *Client) Cancel(ctx context.Context, id string) (bool, error) {
	return c.orderAction(ctx, id, "cancel")
}

// Hold (shopops.OrderActions).
func (c *Client) Hold(ctx context.Context, id string) (bool, error) {
	return c.orderAction(ctx, id, "hold")
}

// ---- Risky orders ----

type mRiskOrder struct {
	IncrementID       string      `json:"increment_id"`
	State             string      `json:"state"`
	Status            string      `json:"status"`
	CreatedAt         string      `json:"created_at"`
	GrandTotal        json.Number `json:"grand_total"`
	BaseGrandTotal    json.Number `json:"base_grand_total"`
	OrderCurrencyCode string      `json:"order_currency_code"`
	CustomerEmail     string      `json:"customer_email"`
	BillingAddress    *struct {
		CountryID string `json:"country_id"`
	} `json:"billing_address"`
	ExtensionAttributes struct {
		ShippingAssignments []struct {
			Shipping struct {
				Address *struct {
					CountryID string `json:"country_id"`
				} `json:"address"`
			} `json:"shipping"`
		} `json:"shipping_assignments"`
	} `json:"extension_attributes"`
}

// riskStates are the open states a risky order can be held from (or is
// held for review in).
const riskStates = "new,pending_payment,payment_review,processing"

// RiskOrders (shopops.RiskReads): open orders placed in [since, until),
// oldest first, with the billing and shipping countries only.
func (c *Client) RiskOrders(ctx context.Context, since, until time.Time, limit int) ([]shopops.RiskOrder, bool, error) {
	var list mList[mRiskOrder]
	q := search{groups: [][]filter{
		{{"created_at", magentoTime(since), "gteq"}},
		{{"created_at", magentoTime(until), "lt"}},
		{{"state", riskStates, "in"}},
	}, sort: "created_at", pageSize: pageSize(limit)}.values()
	q.Set("fields", "items[increment_id,state,status,created_at,grand_total,base_grand_total,order_currency_code,customer_email,"+
		"billing_address[country_id],extension_attributes[shipping_assignments[shipping[address[country_id]]]]],total_count")
	if err := c.get(ctx, "/orders", q, &list); err != nil {
		return nil, false, err
	}
	out := make([]shopops.RiskOrder, 0, len(list.Items))
	for _, m := range list.Items {
		o := shopops.RiskOrder{Review: m.State == "payment_review", Fraud: m.Status == "fraud",
			Value: m.BaseGrandTotal.String(), Buyer: strings.ToLower(strings.TrimSpace(m.CustomerEmail))}
		o.Number, o.Status, o.ShopStatus, o.PlacedAt = m.IncrementID, status(m.State), m.Status, parseTime(m.CreatedAt)
		if t := m.GrandTotal.String(); t != "" {
			o.Total = &packet.Money{Amount: t, Currency: strings.ToUpper(m.OrderCurrencyCode)}
		}
		if m.BillingAddress != nil {
			o.BillingCountry = country(m.BillingAddress.CountryID)
		}
		for _, a := range m.ExtensionAttributes.ShippingAssignments {
			if a.Shipping.Address != nil && o.ShippingCountry == "" {
				o.ShippingCountry = country(a.Shipping.Address.CountryID)
			}
		}
		out = append(out, o)
	}
	return out, list.TotalCount > len(list.Items), nil
}

func country(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if len(s) != 2 || s[0] < 'A' || s[0] > 'Z' || s[1] < 'A' || s[1] > 'Z' {
		return ""
	}
	return s
}

// EarlierOrder (shopops.RiskReads): whether an order with the buyer's email
// was placed before at (in any store view, any state).
func (c *Client) EarlierOrder(ctx context.Context, buyer string, at time.Time) (bool, error) {
	var list mList[json.RawMessage]
	q := search{groups: [][]filter{
		{{"customer_email", buyer, "eq"}},
		{{"created_at", magentoTime(at), "lt"}},
	}, pageSize: 1}.values()
	q.Set("fields", "items[entity_id],total_count")
	if err := c.get(ctx, "/orders", q, &list); err != nil {
		return false, err
	}
	return list.TotalCount > 0, nil
}

// ---- Products: texts and images ----

// textAttrs maps the packet's text fields to Magento's attribute codes
// (name is a top-level field).
var textAttrs = map[string]string{
	packet.FieldDescription:      "description",
	packet.FieldShortDescription: "short_description",
	packet.FieldMetaTitle:        "meta_title",
	packet.FieldMetaKeywords:     "meta_keyword",
	packet.FieldMetaDescription:  "meta_description",
}

// notFacts are attribute codes that are not facts about the product
// (layout, URLs, flags, images, ids).
var notFacts = map[string]bool{
	"url_key": true, "url_path": true, "options_container": true, "msrp_display_actual_price_type": true,
	"gift_message_available": true, "required_options": true, "has_options": true, "tax_class_id": true,
	"category_ids": true, "image": true, "small_image": true, "thumbnail": true, "swatch_image": true,
	"page_layout": true, "custom_design": true, "custom_layout": true, "custom_layout_update": true,
	"custom_layout_update_file": true, "special_from_date": true, "special_to_date": true, "news_from_date": true,
	"news_to_date": true, "custom_design_from": true, "custom_design_to": true, "cost": true, "special_price": true,
}

const (
	maxFacts   = 30
	maxFactLen = 200
)

type mEditProduct struct {
	ID         json.Number      `json:"id"`
	SKU        string           `json:"sku"`
	Name       string           `json:"name"`
	TypeID     string           `json:"type_id"`
	Media      []map[string]any `json:"media_gallery_entries"`
	Attributes []mAttribute     `json:"custom_attributes"`
}

// product reads one product by SKU in a scope (a search, so any SKU fits
// in the query); nil when there is none.
func (c *Client) product(ctx context.Context, code, sku string) (*mEditProduct, error) {
	var list mList[mEditProduct]
	q := search{groups: [][]filter{{{"sku", sku, "eq"}}}, pageSize: 2}.values()
	if err := c.getIn(ctx, code, "/products", q, &list); err != nil {
		return nil, err
	}
	for i := range list.Items {
		if list.Items[i].SKU == sku {
			return &list.Items[i], nil
		}
	}
	return nil, nil
}

func (c *Client) products(ctx context.Context, storeView string, skus []string) (string, []*mEditProduct, []string, error) {
	code, err := scope(storeView)
	if err != nil {
		return "", nil, nil, err
	}
	var found []*mEditProduct
	var unknown []string
	for _, sku := range skus {
		p, err := c.product(ctx, code, sku)
		if err != nil {
			return "", nil, nil, err
		}
		if p == nil {
			unknown = append(unknown, sku)
			continue
		}
		found = append(found, p)
	}
	return code, found, unknown, nil
}

// ProductTexts (shopops.ProductEdits): the texts as stored (HTML kept), and
// short text attributes as facts.
func (c *Client) ProductTexts(ctx context.Context, storeView string, skus []string) ([]packet.ProductText, []string, error) {
	_, found, unknown, err := c.products(ctx, storeView, skus)
	if err != nil {
		return nil, nil, err
	}
	out := make([]packet.ProductText, 0, len(found))
	for _, p := range found {
		t := packet.ProductText{SKU: p.SKU, Name: p.Name}
		byCode := map[string]string{}
		for _, a := range p.Attributes {
			s, ok := a.Value.(string)
			if !ok {
				continue
			}
			byCode[a.Code] = s
		}
		t.Description, t.ShortDescription = byCode["description"], byCode["short_description"]
		t.MetaTitle, t.MetaKeywords, t.MetaDescription = byCode["meta_title"], byCode["meta_keyword"], byCode["meta_description"]
		codes := make([]string, 0, len(byCode))
		for k := range byCode {
			codes = append(codes, k)
		}
		sort.Strings(codes)
		for _, k := range codes {
			v := strings.TrimSpace(byCode[k])
			if notFacts[k] || isText(k) || v == "" || len([]rune(v)) > maxFactLen || !hasLetter(v) || len(t.Facts) >= maxFacts {
				continue
			}
			t.Facts = append(t.Facts, packet.ProductFact{Code: k, Value: v})
		}
		out = append(out, t)
	}
	return out, unknown, nil
}

func isText(code string) bool {
	for _, c := range textAttrs {
		if c == code {
			return true
		}
	}
	return false
}

// hasLetter: values without a letter are ids, flags or numbers (a select
// attribute's option id), not facts to write from.
func hasLetter(s string) bool {
	for _, r := range s {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r > 127 {
			return true
		}
	}
	return false
}

// SaveProductTexts (shopops.ProductEdits): one PUT with the changed values
// only, in the store view's scope.
func (c *Client) SaveProductTexts(ctx context.Context, storeView, sku string, values map[string]string) error {
	code, err := scope(storeView)
	if err != nil {
		return err
	}
	prod := map[string]any{"sku": sku}
	var attrs []map[string]any
	fields := make([]string, 0, len(values))
	for f := range values {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	for _, f := range fields {
		if f == packet.FieldName {
			prod["name"] = values[f]
			continue
		}
		a, ok := textAttrs[f]
		if !ok {
			return fmt.Errorf("magento: field %q", f)
		}
		attrs = append(attrs, map[string]any{"attribute_code": a, "value": values[f]})
	}
	if len(attrs) > 0 {
		prod["custom_attributes"] = attrs
	}
	return c.send(ctx, http.MethodPut, code, "/products/"+url.PathEscape(sku), map[string]any{"product": prod}, nil)
}

// ProductImages (shopops.ProductEdits): images with their labels, and an
// address when the store's media address can be read (Magento_Backend::store).
func (c *Client) ProductImages(ctx context.Context, storeView string, skus []string) ([]packet.ProductImageSet, []string, error) {
	code, found, unknown, err := c.products(ctx, storeView, skus)
	if err != nil {
		return nil, nil, err
	}
	media := c.mediaBase(ctx, code)
	out := make([]packet.ProductImageSet, 0, len(found))
	for _, p := range found {
		set := packet.ProductImageSet{SKU: p.SKU, Name: p.Name, Images: []packet.ProductImage{}}
		for _, m := range p.Media {
			if mt, _ := m["media_type"].(string); mt != "" && mt != "image" {
				continue
			}
			im := packet.ProductImage{ID: fmt.Sprint(m["id"]), File: str(m["file"]), Label: str(m["label"])}
			if n, ok := m["position"].(float64); ok {
				im.Position = int(n)
			}
			im.Disabled = m["disabled"] == true
			if roles, ok := m["types"].([]any); ok {
				for _, r := range roles {
					if s, ok := r.(string); ok {
						im.Roles = append(im.Roles, s)
					}
				}
			}
			if media != "" && strings.HasPrefix(im.File, "/") {
				im.URL = media + "catalog/product" + im.File
			}
			set.Images = append(set.Images, im)
		}
		out = append(out, set)
	}
	return out, unknown, nil
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// SaveImageLabels (shopops.ProductEdits): each image's entry is read again
// and sent back whole with the new label (Magento replaces the entry).
func (c *Client) SaveImageLabels(ctx context.Context, storeView, sku string, labels map[string]string) error {
	code, err := scope(storeView)
	if err != nil {
		return err
	}
	p, err := c.product(ctx, code, sku)
	if err != nil {
		return err
	}
	if p == nil {
		return shopops.ErrProductNotFound
	}
	ids := make([]string, 0, len(labels))
	for id := range labels {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if _, err := strconv.ParseUint(id, 10, 64); err != nil {
			return fmt.Errorf("magento: image id %q", id)
		}
		var entry map[string]any
		for _, m := range p.Media {
			if fmt.Sprint(m["id"]) == id {
				entry = m
			}
		}
		if entry == nil {
			return shopops.ErrProductNotFound
		}
		entry["label"] = labels[id]
		if err := c.send(ctx, http.MethodPut, code, "/products/"+url.PathEscape(sku)+"/media/"+id, map[string]any{"entry": entry}, nil); err != nil {
			return err
		}
	}
	return nil
}

type mStoreConfig struct {
	Code               string `json:"code"`
	SecureBaseMediaURL string `json:"secure_base_media_url"`
	BaseCurrencyCode   string `json:"base_currency_code"`
}

// storeConfig reads one store view's configuration ("all": the default
// store view's); nil when it can't be read.
func (c *Client) storeConfig(ctx context.Context, code string) *mStoreConfig {
	var list []mStoreConfig
	if err := c.get(ctx, "/store/storeConfigs", nil, &list); err != nil {
		return nil
	}
	want := code
	if want == allViews || want == "" {
		want = first(c.acct.StoreCode, "default")
	}
	for i := range list {
		if list[i].Code == want {
			return &list[i]
		}
	}
	return nil
}

func (c *Client) mediaBase(ctx context.Context, code string) string {
	sc := c.storeConfig(ctx, code)
	if sc == nil || !strings.HasPrefix(sc.SecureBaseMediaURL, "https://") {
		return ""
	}
	return strings.TrimSuffix(sc.SecureBaseMediaURL, "/") + "/"
}

// ---- Prices ----

// priceTypes are the product types with a price of their own that
// Magento's price routes accept.
var priceTypes = map[string]bool{"simple": true, "virtual": true, "downloadable": true}

type mPrice struct {
	Price     json.Number `json:"price"`
	StoreID   json.Number `json:"store_id"`
	SKU       string      `json:"sku"`
	PriceFrom string      `json:"price_from"`
	PriceTo   string      `json:"price_to"`
}

// Prices (shopops.PriceEdits): the price every website shares (store id 0)
// and the special prices. A price list (B2B, customer groups) is not read
// here yet (wave 4).
func (c *Client) Prices(ctx context.Context, priceList string, skus []string) ([]packet.PriceItem, []string, error) {
	if priceList != "" {
		return nil, nil, shopops.ErrNotSupported
	}
	names := map[string]string{}
	var known, unknown []string
	for _, sku := range skus {
		p, err := c.product(ctx, allViews, sku)
		if err != nil {
			return nil, nil, err
		}
		if p == nil || !priceTypes[p.TypeID] {
			unknown = append(unknown, sku)
			continue
		}
		names[sku] = p.Name
		known = append(known, sku)
	}
	if len(known) == 0 {
		return []packet.PriceItem{}, unknown, nil
	}
	var base, special []mPrice
	if err := c.send(ctx, http.MethodPost, c.acct.StoreCode, "/products/base-prices-information", map[string]any{"skus": known}, &base); err != nil {
		return nil, nil, err
	}
	if err := c.send(ctx, http.MethodPost, c.acct.StoreCode, "/products/special-price-information", map[string]any{"skus": known}, &special); err != nil {
		return nil, nil, err
	}
	cur := ""
	if sc := c.storeConfig(ctx, allViews); sc != nil {
		cur = strings.ToUpper(sc.BaseCurrencyCode)
	}
	items := map[string]*packet.PriceItem{}
	for _, sku := range known {
		items[sku] = &packet.PriceItem{SKU: sku, Name: names[sku], Currency: cur}
	}
	for _, b := range base {
		it := items[b.SKU]
		if it == nil {
			continue
		}
		if zeroless(b.StoreID.String()) == "" {
			it.Price = b.Price.String()
		} else {
			it.PerWebsite = true
		}
	}
	for _, s := range special {
		it := items[s.SKU]
		if it == nil {
			continue
		}
		if zeroless(s.StoreID.String()) != "" {
			it.PerWebsite = true
			continue
		}
		it.Special = append(it.Special, packet.SpecialPrice{Price: s.Price.String(), From: parseTime(s.PriceFrom), To: parseTime(s.PriceTo)})
	}
	out := make([]packet.PriceItem, 0, len(known))
	for _, sku := range known {
		out = append(out, *items[sku])
	}
	return out, unknown, nil
}

type mPriceFailure struct {
	Message    string          `json:"message"`
	Parameters json.RawMessage `json:"parameters"`
}

// SavePrices (shopops.PriceEdits): base prices and special prices, each
// in one request, at store id 0. Magento answers with the prices it
// refused; a refusal names its SKU when one of its parameters is one.
func (c *Client) SavePrices(ctx context.Context, priceList string, changes []packet.PriceChange) ([]packet.PriceFailure, error) {
	if priceList != "" {
		return nil, shopops.ErrNotSupported
	}
	var base, special []map[string]any
	skus := map[string]bool{}
	for _, ch := range changes {
		skus[ch.SKU] = true
		p := map[string]any{"price": json.Number(ch.Price), "store_id": 0, "sku": ch.SKU}
		if ch.Kind == packet.PriceSpecial {
			p["price_from"], p["price_to"] = magentoTime(*ch.From), magentoTime(*ch.To)
			special = append(special, p)
			continue
		}
		base = append(base, p)
	}
	var failed []packet.PriceFailure
	for _, batch := range []struct {
		path   string
		prices []map[string]any
	}{{"/products/base-prices", base}, {"/products/special-price", special}} {
		if len(batch.prices) == 0 {
			continue
		}
		var res []mPriceFailure
		if err := c.send(ctx, http.MethodPost, c.acct.StoreCode, batch.path, map[string]any{"prices": batch.prices}, &res); err != nil {
			return failed, err
		}
		for _, r := range res {
			failed = append(failed, failure(r, skus))
		}
	}
	return failed, nil
}

func failure(r mPriceFailure, skus map[string]bool) packet.PriceFailure {
	f := packet.PriceFailure{Reason: cutText(r.Message, 500)}
	var named map[string]any
	var listed []any
	var params []any
	switch {
	case json.Unmarshal(r.Parameters, &named) == nil:
		for k, v := range named {
			f.Reason = strings.ReplaceAll(f.Reason, "%"+k, fmt.Sprint(v))
			params = append(params, v)
		}
	case json.Unmarshal(r.Parameters, &listed) == nil:
		for i, v := range listed {
			f.Reason = strings.ReplaceAll(f.Reason, "%"+strconv.Itoa(i+1), fmt.Sprint(v))
			params = append(params, v)
		}
	}
	for _, v := range params {
		if s, ok := v.(string); ok && skus[s] {
			f.SKU = s
		}
	}
	f.Reason = cutText(f.Reason, 500)
	return f
}

func cutText(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
