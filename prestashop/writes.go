package prestashop

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
	"github.com/flowdsl/integrations/shopops"
)

// Store writes after the owner's OK (wave 3), and the reads that feed them.
// The rules (buyer check, compare before saving, money never moves) are in
// shopops writes.go; this file is PrestaShop's side. Each Webservice
// behaviour it relies on was read in PrestaShop's source (develop and
// 8.2.x, 2026-12-13); none is confirmed on a live shop yet:
//
//   - Write bodies are XML only (webservice/dispatcher.php reads the body;
//     WebserviceRequest::saveEntityFromXml parses it with SimpleXMLElement).
//     output_format=JSON still picks the answer's format.
//   - PATCH (8.0.0 and later, PR #27952) changes only the fields sent, and
//     in a multilingual field only the languages sent. PUT would empty
//     every field left out, so products and specific prices are PATCHed.
//   - Cancel: POST order_histories (OrderHistory::addWs). It e-mails the
//     customer only with sendemail=1, which is never sent. It does not
//     check the move; the shopops rules do. PrestaShop puts stock back
//     on a move to the cancelled state.
//   - Hold: core PrestaShop has no on-hold state; not offered.
//   - Image legends (alt text): documented on the image routes only in a
//     docblock, not confirmed in code; not offered.
//   - Product price: before tax, in the default currency, per shop.
//   - specific_prices: every id field is required (0 is "all"); price -1
//     keeps the product's price; from/to "0000-00-00 00:00:00" is open.
//   - meta_keywords is a product field up to 8.x and gone in 9.0.

var (
	_ shopops.OrderActions = (*Client)(nil)
	_ shopops.RiskReads    = (*Client)(nil)
)

// ---- Orders ----

// actionFields is what a write reads of an order.
const actionFields = "[id,reference,id_customer,id_currency,current_state,date_add,total_paid_tax_incl,total_paid,conversion_rate,invoice_number,valid,id_address_delivery,id_address_invoice]"

type psActionOrder struct {
	psOrder
	ConversionRate    text `json:"conversion_rate"`
	InvoiceNumber     text `json:"invoice_number"`
	IDAddressDelivery text `json:"id_address_delivery"`
	IDAddressInvoice  text `json:"id_address_invoice"`
}

// OrdersNumbered (shopops.OrderActions): the orders whose reference is
// number, or whose id it is when it is all digits. One reference covers
// every order of a split cart; shopops then refuses it as ambiguous.
func (c *Client) OrdersNumbered(ctx context.Context, number string) ([]shopops.OrderState, error) {
	v, ok := filterValue(number)
	if !ok {
		return nil, nil
	}
	q := url.Values{"display": {actionFields}, "limit": {"10"}}
	byID := digitsRE.MatchString(v)
	if byID {
		q.Set("filter[id]", "["+v+"]")
	} else {
		q.Set("filter[reference]", "["+v+"]")
	}
	var got struct {
		Orders []psActionOrder `json:"orders"`
	}
	if err := c.list(ctx, "orders", q, &got); err != nil {
		return nil, err
	}
	var cids []string
	for _, o := range got.Orders {
		cids = append(cids, o.IDCustomer.String())
	}
	emails, err := c.customerEmails(ctx, uniq(cids))
	if err != nil {
		return nil, err
	}
	out := make([]shopops.OrderState, 0, len(got.Orders))
	for _, o := range got.Orders {
		// The filter is case-insensitive; the number must be the order's own.
		if byID && o.ID.String() != v || !byID && !strings.EqualFold(o.Reference.String(), v) {
			continue
		}
		st, err := c.state(ctx, o.CurrentState.String())
		if err != nil {
			return nil, err
		}
		s := shopops.OrderState{ID: o.ID.String(), Number: o.Reference.String(), Email: emails[o.IDCustomer.String()],
			Status: st.Status, ShopStatus: st.Name, OnHold: st.OnHold}
		if byID || s.Number == "" {
			s.Number = o.ID.String()
		}
		switch st.Status {
		case packet.OrderCancelled:
			s.Cancelled = true
		case packet.OrderDelivered, packet.OrderRefunded:
			s.Closed = true
		case packet.OrderShipped:
			s.Shipped = true
		}
		s.Invoiced = st.Paid || o.InvoiceNumber.Int() > 0
		out = append(out, s)
	}
	return out, nil
}

// ---- Risky orders ----

// RiskOrders (shopops.RiskReads): orders in an open state placed in [since,
// until), oldest first. PrestaShop core has no payment-review or fraud flag,
// so only the owner's rules list an order. The countries come from the
// order's two addresses (id_country only) when the key may read addresses
// and countries; otherwise they are left out.
func (c *Client) RiskOrders(ctx context.Context, since, until time.Time, limit int) ([]shopops.RiskOrder, bool, error) {
	states, err := c.openStates(ctx)
	if err != nil || len(states) == 0 {
		return nil, false, err
	}
	cur, err := c.currencyCodes(ctx)
	if err != nil {
		return nil, false, err
	}
	q := url.Values{"display": {actionFields}, "filter[current_state]": {anyOf(states)}, "filter[date_add]": {c.dateRange(since, until)},
		"date": {"1"}, "sort": {"[date_add_ASC]"}, "limit": {"0," + strconv.Itoa(limit+1)}}
	var got struct {
		Orders []psActionOrder `json:"orders"`
	}
	if err := c.list(ctx, "orders", q, &got); err != nil {
		return nil, false, err
	}
	more := len(got.Orders) > limit
	if more {
		got.Orders = got.Orders[:limit]
	}
	var cids, aids []string
	for _, o := range got.Orders {
		cids = append(cids, o.IDCustomer.String())
		aids = append(aids, o.IDAddressInvoice.String(), o.IDAddressDelivery.String())
	}
	emails, err := c.customerEmails(ctx, uniq(cids))
	if err != nil {
		return nil, false, err
	}
	countries, err := c.addressCountries(ctx, uniq(aids))
	if err != nil && !optional(err) {
		return nil, false, err
	}
	out := make([]shopops.RiskOrder, 0, len(got.Orders))
	for _, o := range got.Orders {
		st, err := c.state(ctx, o.CurrentState.String())
		if err != nil {
			return nil, false, err
		}
		r := shopops.RiskOrder{Buyer: shop.NormalizeEmail(emails[o.IDCustomer.String()]), Value: baseValue(o.total(), o.ConversionRate.String())}
		r.Number = o.Reference.String()
		if r.Number == "" {
			r.Number = o.ID.String()
		}
		r.Status, r.ShopStatus, r.PlacedAt = st.Status, st.Name, c.at(o.DateAdd.String())
		if t := o.total(); t != "" {
			r.Total = &packet.Money{Amount: t, Currency: cur[o.IDCurrency.String()]}
		}
		r.BillingCountry, r.ShippingCountry = countries[o.IDAddressInvoice.String()], countries[o.IDAddressDelivery.String()]
		out = append(out, r)
	}
	return out, more, nil
}

// baseValue is an order's total in the shop's default currency: PrestaShop
// keeps the order currency's rate to the default one on the order.
func baseValue(total, rate string) string {
	t, ok1 := new(big.Rat).SetString(strings.TrimSpace(total))
	r, ok2 := new(big.Rat).SetString(strings.TrimSpace(rate))
	if !ok1 {
		return ""
	}
	if !ok2 || r.Sign() <= 0 {
		return t.FloatString(6)
	}
	return new(big.Rat).Quo(t, r).FloatString(6)
}

// addressCountries maps address ids to their country's ISO code, reading
// only id_country from addresses.
func (c *Client) addressCountries(ctx context.Context, ids []string) (map[string]string, error) {
	byAddr := map[string]string{}
	var cids []string
	for _, part := range chunks(ids, 50) {
		var as struct {
			Addresses []struct {
				ID        text `json:"id"`
				IDCountry text `json:"id_country"`
			} `json:"addresses"`
		}
		if err := c.list(ctx, "addresses", url.Values{"filter[id]": {anyOf(part)}, "display": {"[id,id_country]"}}, &as); err != nil {
			return nil, err
		}
		for _, a := range as.Addresses {
			byAddr[a.ID.String()] = a.IDCountry.String()
			cids = append(cids, a.IDCountry.String())
		}
	}
	iso := map[string]string{}
	for _, part := range chunks(uniq(cids), 50) {
		var cs struct {
			Countries []struct {
				ID      text `json:"id"`
				ISOCode text `json:"iso_code"`
			} `json:"countries"`
		}
		if err := c.list(ctx, "countries", url.Values{"filter[id]": {anyOf(part)}, "display": {"[id,iso_code]"}}, &cs); err != nil {
			return nil, err
		}
		for _, co := range cs.Countries {
			iso[co.ID.String()] = country(co.ISOCode.String())
		}
	}
	out := map[string]string{}
	for a, co := range byAddr {
		if s := iso[co]; s != "" {
			out[a] = s
		}
	}
	return out, nil
}

func country(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if len(s) != 2 || s[0] < 'A' || s[0] > 'Z' || s[1] < 'A' || s[1] > 'Z' {
		return ""
	}
	return s
}

// EarlierOrder (shopops.RiskReads): whether a customer account with the
// buyer's email (guest checkouts make one too) placed an order before at.
func (c *Client) EarlierOrder(ctx context.Context, buyer string, at time.Time) (bool, error) {
	v, ok := filterValue(buyer)
	if !ok {
		return false, nil
	}
	var cs struct {
		Customers []struct {
			ID    text `json:"id"`
			Email text `json:"email"`
		} `json:"customers"`
	}
	if err := c.list(ctx, "customers", url.Values{"filter[email]": {"[" + v + "]"}, "display": {"[id,email]"}, "limit": {"50"}}, &cs); err != nil {
		return false, err
	}
	var ids []string
	for _, cu := range cs.Customers {
		if shop.NormalizeEmail(cu.Email.String()) == shop.NormalizeEmail(buyer) {
			ids = append(ids, cu.ID.String())
		}
	}
	if ids = uniq(ids); len(ids) == 0 {
		return false, nil
	}
	for _, part := range chunks(ids, 50) {
		var got struct {
			Orders []struct {
				ID text `json:"id"`
			} `json:"orders"`
		}
		q := url.Values{"display": {"[id]"}, "filter[id_customer]": {anyOf(part)}, "filter[date_add]": {c.dateRange(time.Unix(0, 0), at)},
			"date": {"1"}, "limit": {"1"}}
		if err := c.list(ctx, "orders", q, &got); err != nil {
			return false, err
		}
		if len(got.Orders) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// ErrNoCancelState: the shop has no single order state whose customer
// e-mail template is order_canceled, so the client can't tell which state
// cancels an order. Nothing was changed.
var ErrNoCancelState = errors.New("prestashop: the shop has no single cancelled order state (e-mail template order_canceled); nothing was changed")

// Cancel (shopops.OrderActions): one order history row moving the order to
// the cancelled state (POST order_histories), without sendemail, so the
// shop sends the customer nothing: the flow's own reply does. PrestaShop
// puts the stock back itself when an order is cancelled; nothing is
// refunded.
func (c *Client) Cancel(ctx context.Context, id string) (bool, error) {
	if !digitsRE.MatchString(id) {
		return false, fmt.Errorf("prestashop: order id %q", id)
	}
	if _, err := c.orderStates(ctx); err != nil {
		return false, err
	}
	c.mu.Lock()
	ids := c.cancelIDs
	c.mu.Unlock()
	if len(ids) != 1 {
		return false, ErrNoCancelState
	}
	body := xmlDoc("order_history", []xmlField{{name: "id_order", value: id}, {name: "id_order_state", value: ids[0]}})
	if _, _, err := c.call(ctx, request{method: http.MethodPost, path: "order_histories", body: body, asJSON: true}); err != nil {
		return false, err
	}
	return true, nil
}

// Hold (shopops.OrderActions): PrestaShop has no on-hold state of its own,
// so there is nothing to move the order to.
func (c *Client) Hold(context.Context, string) (bool, error) {
	return false, fmt.Errorf("%w: PrestaShop has no on-hold order state", shopops.ErrNotSupported)
}

// ---- Writing ----

// xmlField is one field of a write: a plain value, or the text of one
// language when lang is set.
type xmlField struct {
	name, value, lang string
}

// xmlDoc is a Webservice write body: the Webservice reads XML only.
func xmlDoc(kind string, fields []xmlField) []byte {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<prestashop xmlns:xlink="http://www.w3.org/1999/xlink"><` + kind + ">")
	for _, f := range fields {
		b.WriteString("<" + f.name + ">")
		if f.lang != "" {
			b.WriteString(`<language id="` + f.lang + `">`)
		}
		_ = xml.EscapeText(&b, []byte(f.value))
		if f.lang != "" {
			b.WriteString("</language>")
		}
		b.WriteString("</" + f.name + ">")
	}
	b.WriteString("</" + kind + "></prestashop>\n")
	return b.Bytes()
}

// patch changes only the fields given (PATCH, PrestaShop 8.0 and later;
// PUT would empty every field left out).
func (c *Client) patch(ctx context.Context, res, id string, fields []xmlField) error {
	if err := c.canPatch(); err != nil {
		return err
	}
	body := xmlDoc(singular[res], append([]xmlField{{name: "id", value: id}}, fields...))
	_, _, err := c.call(ctx, request{method: http.MethodPatch, path: res + "/" + id, body: body, asJSON: true})
	return err
}

// singular is the element a resource's records are written in.
var singular = map[string]string{"products": "product", "specific_prices": "specific_price", "order_histories": "order_history"}

// major is the shop's major version from its answers, 0 when unknown.
func (c *Client) major() int {
	c.mu.Lock()
	v := c.version
	c.mu.Unlock()
	n, _ := strconv.Atoi(strings.SplitN(v, ".", 2)[0])
	return n
}

func (c *Client) canPatch() error {
	if m := c.major(); m != 0 && m < 8 {
		return fmt.Errorf("%w: changing products needs PrestaShop 8 or later", shopops.ErrNotSupported)
	}
	return nil
}

// ---- Products: texts ----

var (
	_ shopops.ProductEdits = (*Client)(nil)
	_ shopops.PriceEdits   = (*Client)(nil)
)

// textFields maps the packet's text fields to PrestaShop's product fields.
var textFields = map[string]string{
	packet.FieldName:             "name",
	packet.FieldDescription:      "description",
	packet.FieldShortDescription: "description_short",
	packet.FieldMetaTitle:        "meta_title",
	packet.FieldMetaKeywords:     "meta_keywords",
	packet.FieldMetaDescription:  "meta_description",
}

// xLang is a multilingual field in XML, where every language has its id.
type xLang struct {
	Langs []struct {
		ID    string `xml:"id,attr"`
		Value string `xml:",chardata"`
	} `xml:"language"`
}

func (x xLang) get(id string) string {
	for _, l := range x.Langs {
		if l.ID == id {
			return l.Value
		}
	}
	return ""
}

func (x xLang) lowest() string {
	low := ""
	for _, l := range x.Langs {
		if digitsRE.MatchString(l.ID) && (low == "" || len(l.ID) < len(low) || len(l.ID) == len(low) && l.ID < low) {
			low = l.ID
		}
	}
	return low
}

type xProduct struct {
	ID               string `xml:"id"`
	Reference        string `xml:"reference"`
	Price            string `xml:"price"`
	ManufacturerName string `xml:"manufacturer_name"`
	Name             xLang  `xml:"name"`
	Description      xLang  `xml:"description"`
	DescriptionShort xLang  `xml:"description_short"`
	MetaTitle        xLang  `xml:"meta_title"`
	MetaDescription  xLang  `xml:"meta_description"`
	MetaKeywords     xLang  `xml:"meta_keywords"`
}

// product reads the one product whose reference is sku, as XML so every
// language comes with its id; nil when no product or several have it.
func (c *Client) product(ctx context.Context, sku string) (*xProduct, error) {
	v, ok := filterValue(sku)
	if !ok {
		return nil, nil
	}
	// display=full: naming a field the shop's version lacks (meta_keywords
	// on 9) would fail the read.
	body, _, err := c.do(ctx, "products", url.Values{"filter[reference]": {"[" + v + "]"}, "display": {"full"}, "limit": {"3"}}, false)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Products []xProduct `xml:"products>product"`
	}
	if err := xml.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("%w: the answer for products is not what PrestaShop sends", ErrNotPrestaShop)
	}
	var found []xProduct
	for _, p := range doc.Products {
		if p.Reference == sku && digitsRE.MatchString(p.ID) {
			found = append(found, p)
		}
	}
	if len(found) != 1 {
		return nil, nil
	}
	return &found[0], nil
}

var isoRE = regexp.MustCompile(`^[a-z]{2}$`)

// language picks the language id a store view means: storeView is a
// language's ISO code (en, fr), read from languages; "" is the client's
// language, else the product's lowest language id.
func (c *Client) language(ctx context.Context, storeView string, p *xProduct) (string, error) {
	if storeView == "" {
		if c.lang != "" {
			return c.lang, nil
		}
		return p.Name.lowest(), nil
	}
	if !isoRE.MatchString(storeView) {
		return "", &shopops.InvalidError{Reason: fmt.Sprintf("storeView %q is not a language code such as en or fr", storeView)}
	}
	var got struct {
		Languages []struct {
			ID      text `json:"id"`
			ISOCode text `json:"iso_code"`
		} `json:"languages"`
	}
	if err := c.list(ctx, "languages", url.Values{"display": {"[id,iso_code]"}, "filter[iso_code]": {"[" + storeView + "]"}}, &got); err != nil {
		return "", err
	}
	for _, l := range got.Languages {
		if strings.EqualFold(l.ISOCode.String(), storeView) {
			return l.ID.String(), nil
		}
	}
	return "", &shopops.InvalidError{Reason: fmt.Sprintf("the shop has no language %q", storeView)}
}

// ProductTexts (shopops.ProductEdits): the texts in one language as stored
// (HTML kept), and the brand as a fact. A SKU is a product's reference; a
// reference no product or several products have is unknown.
func (c *Client) ProductTexts(ctx context.Context, storeView string, skus []string) ([]packet.ProductText, []string, error) {
	var out []packet.ProductText
	var unknown []string
	for _, sku := range skus {
		p, err := c.product(ctx, sku)
		if err != nil {
			return nil, nil, err
		}
		if p == nil {
			unknown = append(unknown, sku)
			continue
		}
		lang, err := c.language(ctx, storeView, p)
		if err != nil {
			return nil, nil, err
		}
		t := packet.ProductText{SKU: p.Reference, Name: p.Name.get(lang), Description: p.Description.get(lang),
			ShortDescription: p.DescriptionShort.get(lang), MetaTitle: p.MetaTitle.get(lang),
			MetaKeywords: p.MetaKeywords.get(lang), MetaDescription: p.MetaDescription.get(lang)}
		if m := strings.TrimSpace(p.ManufacturerName); m != "" {
			t.Facts = append(t.Facts, packet.ProductFact{Code: "manufacturer_name", Value: m})
		}
		out = append(out, t)
	}
	if out == nil {
		out = []packet.ProductText{}
	}
	return out, unknown, nil
}

// SaveProductTexts (shopops.ProductEdits): one PATCH with the changed
// fields in that language only; other languages keep their text.
func (c *Client) SaveProductTexts(ctx context.Context, storeView, sku string, values map[string]string) error {
	p, err := c.product(ctx, sku)
	if err != nil {
		return err
	}
	if p == nil {
		return shopops.ErrProductNotFound
	}
	lang, err := c.language(ctx, storeView, p)
	if err != nil {
		return err
	}
	fields := make([]string, 0, len(values))
	for f := range values {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	var xf []xmlField
	for _, f := range fields {
		name, ok := textFields[f]
		if !ok {
			return fmt.Errorf("prestashop: field %q", f)
		}
		if f == packet.FieldMetaKeywords && c.major() >= 9 {
			return fmt.Errorf("%w: PrestaShop 9 has no meta keywords", shopops.ErrNotSupported)
		}
		xf = append(xf, xmlField{name: name, value: values[f], lang: lang})
	}
	return c.patch(ctx, "products", p.ID, xf)
}

// ProductImages (shopops.ProductEdits): not offered. The Webservice's image
// routes carry the picture; whether they read and save its legend (alt
// text) is not confirmed, so nothing is changed there.
func (c *Client) ProductImages(context.Context, string, []string) ([]packet.ProductImageSet, []string, error) {
	return nil, nil, fmt.Errorf("%w: image alt text on PrestaShop", shopops.ErrNotSupported)
}

// SaveImageLabels (shopops.ProductEdits): not offered (see ProductImages).
func (c *Client) SaveImageLabels(context.Context, string, string, map[string]string) error {
	return fmt.Errorf("%w: image alt text on PrestaShop", shopops.ErrNotSupported)
}

// ---- Prices ----

// psSpecific is one specific price.
type psSpecific struct {
	ID                 text `json:"id"`
	IDShop             text `json:"id_shop"`
	IDShopGroup        text `json:"id_shop_group"`
	IDCart             text `json:"id_cart"`
	IDProduct          text `json:"id_product"`
	IDProductAttribute text `json:"id_product_attribute"`
	IDCurrency         text `json:"id_currency"`
	IDCountry          text `json:"id_country"`
	IDGroup            text `json:"id_group"`
	IDCustomer         text `json:"id_customer"`
	IDRule             text `json:"id_specific_price_rule"`
	Price              text `json:"price"`
	FromQuantity       text `json:"from_quantity"`
	Reduction          text `json:"reduction"`
	From               text `json:"from"`
	To                 text `json:"to"`
}

func zero(t text) bool {
	r, ok := new(big.Rat).SetString(t.String())
	return t.String() == "" || ok && r.Sign() == 0
}

// group is the customer group a price list names ("0": everyone).
func group(priceList string) string {
	if priceList == "" {
		return "0"
	}
	return priceList
}

// forList reports whether a specific price applies to the whole price
// list: everyone (group 0) or one customer group, with no customer,
// country, currency, cart, combination or catalog rule, from one unit, in
// this shop or every shop.
func (c *Client) forList(s psSpecific, grp string) bool {
	shopOK := zero(s.IDShop) || c.shopID != "" && s.IDShop.String() == c.shopID
	return shopOK && s.IDGroup.String() == grp && zero(s.IDShopGroup) && zero(s.IDCart) && zero(s.IDProductAttribute) &&
		zero(s.IDCurrency) && zero(s.IDCountry) && zero(s.IDCustomer) && zero(s.IDRule) && s.FromQuantity.Int() <= 1
}

// fixed reports whether a specific price sets a price (rather than taking
// a discount off the product's own price).
func fixed(s psSpecific) bool {
	p, ok := new(big.Rat).SetString(s.Price.String())
	return ok && p.Sign() >= 0 && zero(s.Reduction)
}

// listPrices is one product's prices in a price list: the fixed price
// without dates (a group's price; for everyone it is the product's own),
// the dated fixed prices, and whether the list also takes a discount off.
type listPrices struct {
	undated  *psSpecific
	dated    []psSpecific
	discount bool
}

// prices reads a product's specific prices for the list. Where a shop's
// own row and an every-shop row have the same dates, the shop's own wins,
// as it does in PrestaShop.
func (c *Client) prices(ctx context.Context, productID, grp string) (listPrices, error) {
	var got struct {
		SpecificPrices []psSpecific `json:"specific_prices"`
	}
	if err := c.list(ctx, "specific_prices", url.Values{"display": {"full"}, "filter[id_product]": {"[" + productID + "]"}}, &got); err != nil {
		return listPrices{}, err
	}
	var out listPrices
	byDates := map[string]int{}
	for _, s := range got.SpecificPrices {
		if !c.forList(s, grp) {
			continue
		}
		if !fixed(s) {
			out.discount = true
			continue
		}
		from, to := c.endpoint(s.From), c.endpoint(s.To)
		switch {
		case from == nil && to == nil:
			if out.undated == nil || zero(out.undated.IDShop) {
				s := s
				out.undated = &s
			}
		case from != nil && to != nil:
			k := from.String() + to.String()
			if i, ok := byDates[k]; ok {
				if zero(out.dated[i].IDShop) {
					out.dated[i] = s
				}
				continue
			}
			byDates[k] = len(out.dated)
			out.dated = append(out.dated, s)
		}
		// One date only: not a price the list can show or change here.
	}
	return out, nil
}

// endpoint reads a specific price's from or to; "0000-00-00 00:00:00" is
// open (nil).
func (c *Client) endpoint(t text) *time.Time { return c.at(t.String()) }

func (c *Client) shopTime(t time.Time) string { return t.In(c.loc).Format("2006-01-02 15:04:05") }

// checkList: a price list is a customer group's id, and the group exists.
func (c *Client) checkList(ctx context.Context, priceList string) error {
	if priceList == "" {
		return nil
	}
	if !digitsRE.MatchString(priceList) || priceList == "0" {
		return &shopops.InvalidError{Reason: fmt.Sprintf("priceList %q is not a customer group's id", priceList)}
	}
	var got struct {
		Groups []struct {
			ID text `json:"id"`
		} `json:"groups"`
	}
	if err := c.list(ctx, "groups", url.Values{"display": {"[id]"}, "filter[id]": {"[" + priceList + "]"}}, &got); err != nil {
		return err
	}
	for _, g := range got.Groups {
		if g.ID.String() == priceList {
			return nil
		}
	}
	return &shopops.InvalidError{Reason: fmt.Sprintf("the shop has no customer group %s", priceList)}
}

// Prices (shopops.PriceEdits), all before tax in the shop's default
// currency (Currency is left empty: the default currency is only in the
// shop's configuration, which the key is not asked to read):
//   - priceList "": each product's own price, and its dated special prices
//     for everyone;
//   - priceList a customer group's id (B2B): the group's fixed price for
//     the product (empty when it has none, and the group's own reduction
//     or the product's price applies), and its dated fixed prices.
//
// Quantity tiers, discounts, and prices for one customer, country,
// currency or combination are left out and never changed.
func (c *Client) Prices(ctx context.Context, priceList string, skus []string) ([]packet.PriceItem, []string, error) {
	if err := c.checkList(ctx, priceList); err != nil {
		return nil, nil, err
	}
	out := []packet.PriceItem{}
	var unknown []string
	for _, sku := range skus {
		p, err := c.product(ctx, sku)
		if err != nil {
			return nil, nil, err
		}
		if p == nil {
			unknown = append(unknown, sku)
			continue
		}
		lang := c.lang
		if lang == "" {
			lang = p.Name.lowest()
		}
		lp, err := c.prices(ctx, p.ID, group(priceList))
		if err != nil {
			return nil, nil, err
		}
		it := packet.PriceItem{SKU: p.Reference, Name: p.Name.get(lang)}
		switch {
		case priceList == "":
			it.Price = decimal(p.Price)
		case lp.undated != nil:
			it.Price = decimal(lp.undated.Price.String())
		}
		for _, s := range lp.dated {
			it.Special = append(it.Special, packet.SpecialPrice{Price: decimal(s.Price.String()), From: c.endpoint(s.From), To: c.endpoint(s.To)})
		}
		out = append(out, it)
	}
	return out, unknown, nil
}

// decimal trims PrestaShop's six decimals ("19.900000" is "19.9").
func decimal(s string) string {
	s = strings.TrimSpace(s)
	if !strings.Contains(s, ".") {
		return s
	}
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}

// errListDiscount: the group also takes a discount off this product, so
// which price a buyer pays after a change is PrestaShop's choice between
// two rows; the change is not made.
var errListDiscount = errors.New("the group also has a discount on this product; change it in your back office")

// SavePrices (shopops.PriceEdits). For everyone, a base price is the
// product's own price (PATCH products). Otherwise a price is a specific
// price for the list: the row with the same dates (none for a group's
// base price) is PATCHed when it is this shop's (or every shop's, without
// a shop id), else one is added (POST specific_prices, from one unit, for
// the list's group, in this shop). One request per change: a refusal by
// the shop is listed with its SKU and the others go on.
func (c *Client) SavePrices(ctx context.Context, priceList string, changes []packet.PriceChange) ([]packet.PriceFailure, error) {
	if err := c.checkList(ctx, priceList); err != nil {
		return nil, err
	}
	if err := c.canPatch(); err != nil {
		return nil, err
	}
	var failed []packet.PriceFailure
	for _, ch := range changes {
		err := c.savePrice(ctx, priceList, ch)
		var e *Error
		switch {
		case err == nil:
		case errors.As(err, &e) && e.Status == http.StatusBadRequest:
			failed = append(failed, packet.PriceFailure{SKU: ch.SKU, Reason: fmt.Sprintf("the shop refused this price (HTTP 400, code %d)", e.Code)})
		case errors.Is(err, shopops.ErrProductNotFound):
			failed = append(failed, packet.PriceFailure{SKU: ch.SKU, Reason: "no single product has this reference any more"})
		case errors.Is(err, errListDiscount):
			failed = append(failed, packet.PriceFailure{SKU: ch.SKU, Reason: errListDiscount.Error()})
		default:
			return failed, err
		}
	}
	return failed, nil
}

func (c *Client) savePrice(ctx context.Context, priceList string, ch packet.PriceChange) error {
	p, err := c.product(ctx, ch.SKU)
	if err != nil {
		return err
	}
	if p == nil {
		return shopops.ErrProductNotFound
	}
	if priceList == "" && ch.Kind != packet.PriceSpecial {
		return c.patch(ctx, "products", p.ID, []xmlField{{name: "price", value: ch.Price}})
	}
	grp := group(priceList)
	lp, err := c.prices(ctx, p.ID, grp)
	if err != nil {
		return err
	}
	if priceList != "" && lp.discount {
		return errListDiscount
	}
	var row *psSpecific
	from, to := "0000-00-00 00:00:00", "0000-00-00 00:00:00"
	if ch.Kind == packet.PriceSpecial {
		from, to = c.shopTime(*ch.From), c.shopTime(*ch.To)
		for i, s := range lp.dated {
			if f, t := c.endpoint(s.From), c.endpoint(s.To); f.Equal(*ch.From) && t.Equal(*ch.To) {
				row = &lp.dated[i]
			}
		}
	} else {
		row = lp.undated
	}
	shopID := c.shopID
	if shopID == "" {
		shopID = "0"
	}
	// An every-shop row read for one shop is not changed: this shop gets its own.
	if row != nil && (row.IDShop.String() == shopID || zero(row.IDShop) && shopID == "0") {
		return c.patch(ctx, "specific_prices", row.ID.String(), []xmlField{{name: "price", value: ch.Price}})
	}
	body := xmlDoc("specific_price", []xmlField{
		{name: "id_shop", value: shopID}, {name: "id_shop_group", value: "0"}, {name: "id_cart", value: "0"},
		{name: "id_product", value: p.ID}, {name: "id_product_attribute", value: "0"}, {name: "id_currency", value: "0"},
		{name: "id_country", value: "0"}, {name: "id_group", value: grp}, {name: "id_customer", value: "0"},
		{name: "id_specific_price_rule", value: "0"}, {name: "price", value: ch.Price}, {name: "from_quantity", value: "1"},
		{name: "reduction", value: "0"}, {name: "reduction_tax", value: "1"}, {name: "reduction_type", value: "amount"},
		{name: "from", value: from}, {name: "to", value: to},
	})
	_, _, err = c.call(ctx, request{method: http.MethodPost, path: "specific_prices", body: body, asJSON: true})
	return err
}
