package magento

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// The fake's write routes (wave 3), as Sales and Catalog webapi.xml define
// them, with Magento's own rules where the writes depend on them:
// Order::canCancel() and canHold(), a media update replacing the entry,
// values saved per store view ("all" is store 0, what every view shares),
// and the price routes answering with the prices they refused.

type fakeEdits struct {
	values   map[string]map[string]map[string]string // view -> sku -> attribute code (or "name") -> value
	labels   map[string]map[string]map[string]string // view -> sku -> image id -> label
	media    map[string][]map[string]any             // sku -> entries (view "all")
	base     map[string][]map[string]any             // sku -> base-price entries
	special  map[string][]map[string]any             // sku -> special-price entries
	sent     []fakeSent
	refuse   string // a SKU the price routes refuse
	badEntry bool   // a media PUT whose entry lacks its file is answered 400
}

type fakeSent struct {
	method, path, view string
	body               map[string]any
}

// enableEdits turns on the write routes, with images and prices for
// MUG-01 and BEAN-1K, and orders with countries and base totals.
func (f *fakeStore) enableEdits() *fakeEdits {
	e := &fakeEdits{
		values: map[string]map[string]map[string]string{
			"all": {
				"MUG-01":  {"name": "Enamel mug", "description": "<p>A mug.</p>", "meta_title": "", "color": "Blue", "material": "Enamel"},
				"BEAN-1K": {"name": "Coffee beans 1 kg", "description": "", "short_description": "Beans."},
			},
			"ch_de": {"MUG-01": {"name": "Emaille-Becher"}},
		},
		labels: map[string]map[string]map[string]string{"all": {"MUG-01": {"21": "", "22": "Mug, side"}}},
		media: map[string][]map[string]any{
			"MUG-01": {
				{"id": 21, "media_type": "image", "label": nil, "position": 1, "disabled": false, "types": []any{"image", "small_image", "thumbnail"}, "file": "/m/u/mug-01.jpg"},
				{"id": 22, "media_type": "image", "label": "Mug, side", "position": 2, "disabled": false, "types": []any{}, "file": "/m/u/mug-01-side.jpg"},
				{"id": 23, "media_type": "external-video", "label": "Video", "position": 3, "disabled": false, "types": []any{}, "file": "/m/u/video.jpg"},
			},
		},
		base: map[string][]map[string]any{
			"MUG-01":   {{"price": 19.95, "store_id": 0, "sku": "MUG-01"}},
			"BEAN-1K":  {{"price": 49.99, "store_id": 0, "sku": "BEAN-1K"}},
			"FILTER-2": {{"price": 12, "store_id": 0, "sku": "FILTER-2"}, {"price": 13, "store_id": 2, "sku": "FILTER-2"}},
		},
		special: map[string][]map[string]any{
			"MUG-01": {{"price": 15, "store_id": 0, "sku": "MUG-01", "price_from": "2026-12-20 00:00:00", "price_to": "2026-12-27 00:00:00"}},
		},
	}
	f.edits = e
	for _, p := range f.products {
		p["type_id"] = "simple"
	}
	f.products = append(f.products, map[string]any{"id": 104, "sku": "MUG-SET", "name": "Mug set", "type_id": "configurable", "custom_attributes": []any{}})
	countries := map[int][2]string{11: {"DE", "DE"}, 12: {"DE", "NG"}, 13: {"AT", "AT"}, 14: {"CH", "CH"}, 15: {"DE", "DE"}}
	for _, o := range f.orders {
		id := o["entity_id"].(int)
		c := countries[id]
		o["billing_address"].(map[string]any)["country_id"] = c[0]
		o["extension_attributes"] = map[string]any{"shipping_assignments": []any{map[string]any{"shipping": map[string]any{"address": map[string]any{"country_id": c[1], "street": []any{"Secret"}}}}}}
		o["base_grand_total"] = o["grand_total"]
	}
	return e
}

// serveEdits answers the write routes and the reads that depend on them;
// false leaves the request to serve.
func (f *fakeStore) serveEdits(w http.ResponseWriter, r *http.Request, path, view string, guest bool) bool {
	e := f.edits
	if e == nil {
		return false
	}
	deny := func(res string) bool {
		if guest || f.denied[res] {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintf(w, `{"message":"The consumer isn't authorized to access %%resources.","parameters":{"resources":%q}}`, res)
			return true
		}
		return false
	}
	var body map[string]any
	if r.Method != http.MethodGet {
		raw, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Type") != "application/json" || json.Unmarshal(raw, &body) != nil {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"message":"Decoding error."}`)
			return true
		}
		f.mu.Lock()
		e.sent = append(e.sent, fakeSent{r.Method, path, view, body})
		f.mu.Unlock()
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	switch {
	case r.Method == http.MethodGet && path == "/store/storeConfigs":
		if deny(ResStores) {
			return true
		}
		fmt.Fprint(w, `[{"id":1,"code":"default","base_currency_code":"EUR","secure_base_media_url":"https://example.com/media/","base_media_url":"http://example.com/media/"},`+
			`{"id":2,"code":"ch_de","base_currency_code":"EUR","secure_base_media_url":"https://example.com/media/","base_media_url":"http://example.com/media/"}]`)
		return true
	case r.Method == http.MethodGet && path == "/products" && r.URL.Query().Get("searchCriteria[filter_groups][0][filters][0][condition_type]") == "eq":
		if deny(ResProducts) {
			return true
		}
		sku := r.URL.Query().Get("searchCriteria[filter_groups][0][filters][0][value]")
		var items []any
		for _, p := range f.products {
			if p["sku"] == sku {
				items = append(items, e.product(p, view))
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"items": items, "total_count": len(items)})
		return true
	case r.Method == http.MethodPost && len(parts) == 3 && parts[0] == "orders" && (parts[2] == "cancel" || parts[2] == "hold"):
		res := map[string]string{"cancel": ResCancel, "hold": ResHold}[parts[2]]
		if deny(res) {
			return true
		}
		for _, o := range f.orders {
			if fmt.Sprint(o["entity_id"]) != parts[1] {
				continue
			}
			state := o["state"].(string)
			if parts[2] == "hold" {
				if state == "canceled" || state == "complete" || state == "closed" || state == "holded" || state == "payment_review" {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"message":"A hold action is not available."}`)
					return true
				}
				o["state"], o["status"] = "holded", "holded"
				fmt.Fprint(w, "true")
				return true
			}
			allInvoiced := true
			for _, it := range o["items"].([]any) {
				m := it.(map[string]any)
				if num(json.Number(fmt.Sprint(m["qty_invoiced"]))) < num(json.Number(fmt.Sprint(m["qty_ordered"]))) {
					allInvoiced = false
				}
			}
			if allInvoiced || state == "canceled" || state == "complete" || state == "closed" || state == "holded" || state == "payment_review" {
				fmt.Fprint(w, "false")
				return true
			}
			o["state"], o["status"] = "canceled", "canceled"
			fmt.Fprint(w, "true")
			return true
		}
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"The entity that was requested doesn't exist. Verify the entity and try again."}`)
		return true
	case r.Method == http.MethodPut && len(parts) == 2 && parts[0] == "products":
		if deny(ResProducts) {
			return true
		}
		sku, _ := url.PathUnescape(parts[1])
		prod, _ := body["product"].(map[string]any)
		if prod == nil || prod["sku"] != sku {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"message":"The sku in the path and the body differ."}`)
			return true
		}
		vals := e.view(view, sku)
		if n, ok := prod["name"].(string); ok {
			vals["name"] = n
		}
		attrs, _ := prod["custom_attributes"].([]any)
		for _, a := range attrs {
			m := a.(map[string]any)
			vals[m["attribute_code"].(string)] = fmt.Sprint(m["value"])
		}
		fmt.Fprintf(w, `{"sku":%q}`, sku)
		return true
	case r.Method == http.MethodPut && len(parts) == 4 && parts[0] == "products" && parts[2] == "media":
		if deny(ResCatalog) {
			return true
		}
		sku, _ := url.PathUnescape(parts[1])
		entry, _ := body["entry"].(map[string]any)
		if entry == nil || fmt.Sprint(entry["id"]) != parts[3] || entry["file"] == nil {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"message":"No image with the provided ID was found. Verify the ID and try again."}`)
			return true
		}
		if e.labels[view] == nil {
			e.labels[view] = map[string]map[string]string{}
		}
		if e.labels[view][sku] == nil {
			e.labels[view][sku] = map[string]string{}
		}
		e.labels[view][sku][parts[3]] = fmt.Sprint(entry["label"])
		fmt.Fprint(w, "true")
		return true
	case r.Method == http.MethodPost && (path == "/products/base-prices-information" || path == "/products/special-price-information"):
		if deny(ResCatalog) {
			return true
		}
		list := e.base
		if strings.Contains(path, "special") {
			list = e.special
		}
		var out []any
		skus, _ := body["skus"].([]any)
		for _, s := range skus {
			if _, ok := e.base[s.(string)]; !ok {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprintf(w, `{"message":"Requested products don't exist: %%sku","parameters":{"sku":%q}}`, s)
				return true
			}
			for _, p := range list[s.(string)] {
				out = append(out, p)
			}
		}
		if out == nil {
			out = []any{}
		}
		json.NewEncoder(w).Encode(out)
		return true
	case r.Method == http.MethodPost && (path == "/products/base-prices" || path == "/products/special-price"):
		if deny(ResCatalog) {
			return true
		}
		prices, _ := body["prices"].([]any)
		failed := []any{}
		for _, p := range prices {
			m := p.(map[string]any)
			sku := m["sku"].(string)
			if sku == e.refuse {
				failed = append(failed, map[string]any{"message": "Invalid attribute %fieldName = %fieldValue.", "parameters": []any{"SKU", sku}})
				continue
			}
			if path == "/products/base-prices" {
				e.base[sku] = []map[string]any{{"price": m["price"], "store_id": 0, "sku": sku}}
				continue
			}
			replaced := false
			for _, sp := range e.special[sku] {
				if sp["price_from"] == m["price_from"] && sp["price_to"] == m["price_to"] {
					sp["price"], replaced = m["price"], true
				}
			}
			if !replaced {
				e.special[sku] = append(e.special[sku], m)
			}
		}
		json.NewEncoder(w).Encode(failed)
		return true
	}
	return false
}

func (e *fakeEdits) view(view, sku string) map[string]string {
	if e.values[view] == nil {
		e.values[view] = map[string]map[string]string{}
	}
	if e.values[view][sku] == nil {
		e.values[view][sku] = map[string]string{}
	}
	return e.values[view][sku]
}

// product is a product as a store view sees it: the view's own values over
// the shared ones ("all").
func (e *fakeEdits) product(p map[string]any, view string) map[string]any {
	sku := p["sku"].(string)
	vals := map[string]string{}
	for k, v := range e.values["all"][sku] {
		vals[k] = v
	}
	if view != "all" && view != "" {
		for k, v := range e.values[view][sku] {
			vals[k] = v
		}
	}
	out := map[string]any{"id": p["id"], "sku": sku, "name": p["name"], "type_id": p["type_id"]}
	if n, ok := vals["name"]; ok {
		out["name"] = n
	}
	var attrs []any
	for k, v := range vals {
		if k != "name" {
			attrs = append(attrs, map[string]any{"attribute_code": k, "value": v})
		}
	}
	attrs = append(attrs, map[string]any{"attribute_code": "category_ids", "value": []any{"3", "4"}}, map[string]any{"attribute_code": "tax_class_id", "value": "2"})
	out["custom_attributes"] = attrs
	var media []any
	for _, m := range e.media[sku] {
		c := map[string]any{}
		for k, v := range m {
			c[k] = v
		}
		id := fmt.Sprint(m["id"])
		if l, ok := e.labels["all"][sku][id]; ok {
			c["label"] = l
		}
		if view != "all" && view != "" {
			if l, ok := e.labels[view][sku][id]; ok {
				c["label"] = l
			}
		}
		media = append(media, c)
	}
	out["media_gallery_entries"] = media
	return out
}
