package prestashop

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// sentWrite is one write the fake received.
type sentWrite struct {
	method, path, query string
	body                string
}

// xmlList answers a list in XML, as PrestaShop does without output_format:
// <prestashop><products><product>…</product></products></prestashop>, a
// multilingual field as <language id="N">.
func (f *fakeWS) xmlList(w http.ResponseWriter, res string, rows []map[string]any) {
	one := strings.TrimSuffix(res, "s")
	w.Header().Set("Content-Type", "text/xml")
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<prestashop xmlns:xlink="http://www.w3.org/1999/xlink"><` + res + ">")
	for _, row := range rows {
		b.WriteString("<" + one + ">")
		keys := make([]string, 0, len(row))
		for k := range row {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString("<" + k + ">")
			switch v := row[k].(type) {
			case []any:
				for _, l := range v {
					m, _ := l.(map[string]any)
					b.WriteString(`<language id="` + fmt.Sprint(m["id"]) + `"><![CDATA[` + fmt.Sprint(m["value"]) + `]]></language>`)
				}
			case map[string]any:
			default:
				b.WriteString("<![CDATA[" + fmt.Sprint(v) + "]]>")
			}
			b.WriteString("</" + k + ">")
		}
		b.WriteString("</" + one + ">")
	}
	b.WriteString("</" + res + "></prestashop>\n")
	io.WriteString(w, b.String())
}

// xNode is any XML element of a write body.
type xNode struct {
	XMLName xml.Name
	Attrs   []xml.Attr `xml:",any,attr"`
	Text    string     `xml:",chardata"`
	Kids    []xNode    `xml:",any"`
}

var priceRE = regexp.MustCompile(`^[0-9]{1,10}(\.[0-9]{1,9})?$`)

// notWritable are product fields PrestaShop refuses in a write (code 93).
var notWritable = map[string]bool{"quantity": true, "manufacturer_name": true, "new": true}

// required are the fields a POST of each resource must carry (code 41).
var required = map[string][]string{
	"order_histories": {"id_order", "id_order_state"},
	"specific_prices": {"id_shop", "id_cart", "id_product", "id_currency", "id_country", "id_group", "id_customer", "price", "from_quantity", "reduction", "reduction_tax", "reduction_type", "from", "to"},
}

func (f *fakeWS) mayWrite(res, method string) bool {
	if f.methods != nil {
		return f.methods[res][method]
	}
	return f.writable[res]
}

// write takes a POST or PATCH as PrestaShop does: XML only, PATCH needs the
// id and changes only the fields and languages sent.
func (f *fakeWS) write(w http.ResponseWriter, r *http.Request, path, shopID string) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.writes = append(f.writes, sentWrite{method: r.Method, path: path, query: r.URL.RawQuery, body: string(body)})
	f.mu.Unlock()
	res, id, _ := strings.Cut(path, "/")
	if _, ok := required[res]; !ok && res != "products" {
		wsError(w, 400, 27, "unknown resource")
		return
	}
	if !f.mayWrite(res, r.Method) {
		wsError(w, 405, 25, "Method not allowed")
		return
	}
	var doc xNode
	if err := xml.Unmarshal(body, &doc); err != nil || doc.XMLName.Local != "prestashop" || len(doc.Kids) != 1 {
		wsError(w, 500, 127, "XML error")
		return
	}
	fields := map[string]xNode{}
	for _, k := range doc.Kids[0].Kids {
		fields[k.XMLName.Local] = k
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodPost:
		if id != "" {
			wsError(w, 400, 30, "no id on POST")
			return
		}
		for _, name := range required[res] {
			if _, ok := fields[name]; !ok {
				wsError(w, 400, 41, "parameter "+name+" required")
				return
			}
		}
		rec := map[string]any{"id": strconv.Itoa(len(f.data[res]) + 100)}
		for k, n := range fields {
			rec[k] = strings.TrimSpace(n.Text)
		}
		if res == "specific_prices" && !priceRE.MatchString(rec["price"].(string)) {
			wsError(w, 400, 85, "price is invalid")
			return
		}
		if res == "order_histories" {
			o := f.record("orders", rec["id_order"].(string))
			if o == nil {
				wsError(w, 500, 0, "Invalid new order status")
				return
			}
			o["current_state"] = rec["id_order_state"]
		}
		f.data[res] = append(f.data[res], rec)
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{strings.TrimSuffix(res, "s"): rec})
	case http.MethodPatch:
		idNode, ok := fields["id"]
		if !ok || strings.TrimSpace(idNode.Text) != id {
			wsError(w, 400, 90, "id is required when modifying a resource")
			return
		}
		rec := f.record(res, id)
		if rec == nil {
			wsError(w, 404, 87, "no such record")
			return
		}
		for k, n := range fields {
			if k == "id" {
				continue
			}
			if res == "products" && notWritable[k] {
				wsError(w, 400, 93, `parameter "`+k+`" not writable. Please remove this attribute of this XML`)
				return
			}
			if k == "price" && (!priceRE.MatchString(strings.TrimSpace(n.Text)) || f.refuse[id]) {
				wsError(w, 400, 85, "price is invalid")
				return
			}
		}
		for k, n := range fields {
			if k == "id" {
				continue
			}
			if len(n.Kids) == 0 {
				rec[k] = strings.TrimSpace(n.Text)
				continue
			}
			langs, _ := rec[k].([]any)
			for _, l := range n.Kids {
				lid := ""
				for _, a := range l.Attrs {
					if a.Name.Local == "id" {
						lid = a.Value
					}
				}
				set := false
				for _, have := range langs {
					m := have.(map[string]any)
					if m["id"] == lid {
						m["value"], set = l.Text, true
					}
				}
				if !set {
					langs = append(langs, map[string]any{"id": lid, "value": l.Text})
				}
			}
			rec[k] = langs
		}
		w.WriteHeader(200)
		json.NewEncoder(w).Encode(map[string]any{strings.TrimSuffix(res, "s"): rec})
	default:
		wsError(w, 405, 25, "Method not allowed")
	}
}

func (f *fakeWS) record(res, id string) map[string]any {
	for _, rec := range f.data[res] {
		if rec["id"] == id {
			return rec
		}
	}
	return nil
}

// sent lists the writes as "METHOD path".
func (f *fakeWS) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range f.writes {
		out = append(out, s.method+" "+s.path)
	}
	return out
}
