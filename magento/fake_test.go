package magento

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
)

// fakeStore is a Magento 2.4 REST API built from Adobe's documented field
// names (Sales, Catalog, CatalogInventory, Customer, Store and
// InventoryApi service contracts). It verifies every request's OAuth 1.0a
// signature with its own encoder, answers like Magento (searchCriteria
// filters, {items, total_count}, the "isn't authorized" 401), and records
// what it was asked.
type fakeStore struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	methods  []string
	paths    []string
	denied   map[string]bool // ACL resource -> not allowed
	noMSI    bool
	throttle int // answer this many requests with 429 first
	redirect bool
	badKeys  bool
	guests   int

	orders    []map[string]any
	shipments []map[string]any
	sources   []map[string]any
	stock     []map[string]any
	products  []map[string]any
	customers []map[string]any
	returns   []map[string]any // nil: no RMA module (Magento Open Source)
	companies []map[string]any // nil: no B2B
	credits   []map[string]any
	memos     []map[string]any
	invoices  []map[string]any
	carts     []map[string]any
	coupons   []map[string]any
	rules     []map[string]any
	views     []string   // store codes in the paths asked, "" for none
	edits     *fakeEdits // nil: no write routes (enableEdits)
}

const (
	ckey, csecret = "ck-test-0001", "cs-test-0001"
	atoken, tsec  = "at-test-0001", "ts-test-0001"
)

func newFakeStore(t *testing.T) *fakeStore {
	f := &fakeStore{t: t, denied: map[string]bool{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	f.orders = []map[string]any{
		order(11, "000000145", "complete", "complete", "jonas.k@example.com", "Jonas", "EUR", "89.9", 1, "Main Website\nMain Website Store\nDefault Store View",
			item("MUG-01", "Enamel mug", 2, 2, 0, "19.95", nil), item("BEAN-1K", "Coffee beans 1 kg", 1, 1, 0, "49.99", nil)),
		order(12, "000000146", "processing", "processing", "other.person@example.com", "Mara", "EUR", "12", 1, "Default Store View",
			item("FILTER-2", "Paper filters", 1, 0, 0, "12.00", nil)),
		order(13, "000000150", "processing", "processing", "anna@example.com", "Anna", "EUR", "30", 1, "Default Store View",
			item("CFG-TEE", "T-shirt", 1, 0, 0, "30", nil), item("CFG-TEE-M", "T-shirt M", 1, 0, 0, "0", 99)),
		order(14, "000000150", "complete", "complete", "bernd@example.ch", "Bernd", "CHF", "54.5", 2, "Main Website\nSwiss Store\nDeutsch (Schweiz)",
			item("BEAN-1K", "Kaffeebohnen 1 kg", 1, 1, 0, "54.50", nil)),
		order(15, "000000151", "processing", "processing", "jonas.k@example.com", "Jonas", "EUR", "19.95", 1, "Default Store View",
			item("MUG-01", "Enamel mug", 1, 0, 0, "19.95", nil)),
	}
	f.shipments = []map[string]any{
		{"entity_id": 1, "order_id": 11, "increment_id": "000000077", "created_at": "2026-12-03 09:12:00",
			"tracks": []any{map[string]any{"track_number": "1Z999AA10123456784", "carrier_code": "ups", "title": "United Parcel Service", "created_at": "2026-12-03 09:12:00"}}},
		{"entity_id": 2, "order_id": 14, "increment_id": "200000011", "created_at": "2026-12-04 15:00:00",
			"tracks": []any{map[string]any{"track_number": "99.00.123456.78901234", "carrier_code": "custom", "title": "Swiss Post", "created_at": "2026-12-04 15:00:00"}}},
	}
	f.sources = []map[string]any{
		{"sku": "BEAN-1K", "source_code": "default", "quantity": 3, "status": 1},
		{"sku": "MUG-01", "source_code": "default", "quantity": 0, "status": 0},
		{"sku": "MUG-01", "source_code": "zurich", "quantity": 12, "status": 1},
		{"sku": "FILTER-2", "source_code": "default", "quantity": 40, "status": 1},
	}
	f.stock = []map[string]any{
		{"item_id": 1, "product_id": 101, "stock_id": 1, "qty": 3, "is_in_stock": true, "notify_stock_qty": 2, "use_config_notify_stock_qty": false},
		{"item_id": 2, "product_id": 102, "stock_id": 1, "qty": 0, "is_in_stock": false, "notify_stock_qty": 1, "use_config_notify_stock_qty": true},
		{"item_id": 3, "product_id": 103, "stock_id": 1, "qty": 40, "is_in_stock": true},
	}
	f.products = []map[string]any{
		{"id": 101, "sku": "BEAN-1K", "name": "Coffee beans 1 kg", "custom_attributes": []any{map[string]any{"attribute_code": "supplier", "value": "Roastery Nord"}, map[string]any{"attribute_code": "cost", "value": "11.20"}}},
		{"id": 102, "sku": "MUG-01", "name": "Enamel mug", "custom_attributes": []any{map[string]any{"attribute_code": "supplier", "value": "Enamelworks"}}},
		{"id": 103, "sku": "FILTER-2", "name": "Paper filters", "custom_attributes": []any{}},
	}
	f.customers = []map[string]any{
		{"id": 7, "email": "jonas.k@example.com", "firstname": "Jonas", "lastname": "K", "group_id": 1, "store_id": 1, "website_id": 1, "created_at": "2025-03-01 10:00:00",
			"addresses": []any{map[string]any{"street": []any{"Secret street 1"}, "telephone": "+000"}}, "dob": "1990-01-01"},
		{"id": 8, "email": "buyer@acme.example", "firstname": "Ada", "lastname": "Buyer", "group_id": 2, "store_id": 1, "website_id": 1, "created_at": "2025-05-01 10:00:00",
			"extension_attributes": map[string]any{"company_attributes": map[string]any{"company_id": 31, "status": 1}}},
	}
	return f
}

func order(id int, num, state, status, email, first, cur, total string, storeID int, storeName string, items ...map[string]any) map[string]any {
	is := make([]any, len(items))
	for i := range items {
		is[i] = items[i]
	}
	return map[string]any{
		"entity_id": id, "increment_id": num, "state": state, "status": status, "customer_email": email, "customer_firstname": first,
		"order_currency_code": cur, "base_currency_code": "EUR", "grand_total": json.Number(total), "total_refunded": 0, "store_id": storeID, "store_name": storeName,
		"created_at": fmt.Sprintf("2026-12-0%d 10:15:00", id-10), "updated_at": "2026-12-03 09:12:00", "items": is, "shipping_description": "Flat Rate - Fixed",
		// Present in Magento's answer; must never reach a packet.
		"billing_address":   map[string]any{"street": []any{"Secret street 1"}, "telephone": "+000"},
		"payment":           map[string]any{"cc_last4": "4242", "method": "checkmo"},
		"customer_lastname": "Private",
	}
}

func item(sku, name string, ordered, shipped, refunded float64, price string, parent any) map[string]any {
	m := map[string]any{"sku": sku, "name": name, "qty_ordered": ordered, "qty_shipped": shipped, "qty_refunded": refunded, "price": json.Number(price), "product_type": "simple"}
	if parent != nil {
		m["parent_item_id"] = parent
	}
	return m
}

// client returns a Client for https://example.com (the httptest
// certificate's name) whose connections go to the fake.
func (f *fakeStore) client(t *testing.T, mut ...func(*connect.Account)) *Client {
	t.Helper()
	acct := connect.Account{Provider: connect.Magento, StoreURL: "https://example.com", APIKey: ckey, APISecret: csecret, AccessToken: atoken, TokenSecret: tsec}
	for _, m := range mut {
		m(&acct)
	}
	hc := f.srv.Client()
	tr := hc.Transport.(*http.Transport).Clone()
	addr := f.srv.Listener.Addr().String()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	hc = &http.Client{Transport: tr, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	c, err := New(acct, WithHTTPClient(hc), WithRetry(2, time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// enc is the fake's own RFC 3986 encoder (QueryEscape, fixed up), so the
// signature check doesn't reuse the client's code.
func enc(s string) string {
	return strings.NewReplacer("+", "%20", "%7E", "~", "*", "%2A").Replace(url.QueryEscape(s))
}

func (f *fakeStore) verify(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "OAuth ") {
		return false
	}
	params := map[string]string{}
	for _, part := range strings.Split(strings.TrimPrefix(h, "OAuth "), ",") {
		k, v, _ := strings.Cut(part, "=")
		v, _ = url.QueryUnescape(strings.Trim(v, `"`))
		params[k] = v
	}
	if params["oauth_signature_method"] != "HMAC-SHA256" || params["oauth_consumer_key"] != ckey || params["oauth_token"] != atoken || params["oauth_version"] != "1.0" || params["oauth_nonce"] == "" {
		return false
	}
	var pairs []string
	for k, vs := range r.URL.Query() {
		for _, v := range vs {
			pairs = append(pairs, enc(k)+"="+enc(v))
		}
	}
	for k, v := range params {
		if k != "oauth_signature" {
			pairs = append(pairs, enc(k)+"="+enc(v))
		}
	}
	sort.Strings(pairs)
	base := r.Method + "&" + enc("https://example.com"+r.URL.EscapedPath()) + "&" + enc(strings.Join(pairs, "&"))
	mac := hmac.New(sha256.New, []byte(enc(csecret)+"&"+enc(tsec)))
	mac.Write([]byte(base))
	return hmac.Equal([]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil))), []byte(params["oauth_signature"]))
}

func (f *fakeStore) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.methods = append(f.methods, r.Method)
	f.paths = append(f.paths, r.URL.Path)
	throttle := f.throttle > 0
	if throttle {
		f.throttle--
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if f.redirect {
		http.Redirect(w, r, "https://www.example.com/rest/V1/orders?secret=1", http.StatusMovedPermanently)
		return
	}
	// Magento treats a request whose token or signature doesn't check out
	// as a guest's, so it fails the route's ACL check like a missing
	// permission does.
	guest := f.badKeys || !f.verify(r)
	if guest {
		f.mu.Lock()
		f.guests++
		f.mu.Unlock()
	}
	if throttle {
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"message":"Too many requests"}`)
		return
	}
	path, view := r.URL.Path, ""
	if m := restPrefix.FindStringSubmatch(path); m != nil {
		path, view = strings.TrimPrefix(path, m[0]), m[1]
	}
	f.mu.Lock()
	f.views = append(f.views, view)
	f.mu.Unlock()
	if f.serveEdits(w, r, path, view, guest) {
		return
	}
	if strings.HasPrefix(path, "/customers/") && path != "/customers/search" && !guest && !f.denied[ResCustomers] {
		for _, cu := range f.customers {
			if "/customers/"+fmt.Sprint(cu["id"]) == path {
				json.NewEncoder(w).Encode(cu)
				return
			}
		}
	}
	routes := []struct {
		path, res string
		list      func() []map[string]any
	}{
		{"/store/storeViews", ResStores, nil},
		{"/orders", ResOrders, func() []map[string]any { return f.orders }},
		{"/shipments", ResShipments, func() []map[string]any { return f.shipments }},
		{"/products", ResProducts, func() []map[string]any { return f.products }},
		{"/inventory/source-items", ResSources, func() []map[string]any { return f.sources }},
		{"/stockItems/lowStock/", ResStock, nil},
		{"/customers/search", ResCustomers, func() []map[string]any { return f.customers }},
		{"/returns", "Magento_Rma::rma", func() []map[string]any { return f.returns }},
		{"/company/", "Magento_Company::index", func() []map[string]any { return f.companies }},
		{"/companyCredits/", "Magento_CompanyCredit::credit", func() []map[string]any { return f.credits }},
		{"/creditmemos", ResCreditMemos, func() []map[string]any { return f.memos }},
		{"/invoices", ResInvoices, func() []map[string]any { return f.invoices }},
		{"/carts/search", ResCarts, func() []map[string]any { return f.carts }},
		{"/coupons/search", ResSalesRules, func() []map[string]any { return f.coupons }},
		{"/salesRules/search", ResSalesRules, func() []map[string]any { return f.rules }},
	}
	for _, rt := range routes {
		if path != rt.path {
			continue
		}
		if rt.path == "/inventory/source-items" && f.noMSI || rt.list != nil && rt.list() == nil && strings.HasPrefix(rt.path, "/") && (rt.path == "/returns" || rt.path == "/company/" || rt.path == "/companyCredits/") {
			break
		}
		if guest || f.denied[rt.res] {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintf(w, `{"message":"The consumer isn't authorized to access %%resources.","parameters":{"resources":%q}}`, rt.res)
			return
		}
		switch rt.path {
		case "/store/storeViews":
			fmt.Fprint(w, `[{"id":0,"code":"admin","name":"Admin","website_id":0},{"id":1,"code":"default","name":"Default Store View","website_id":1},{"id":2,"code":"ch_de","name":"Deutsch (Schweiz)","website_id":1}]`)
		case "/stockItems/lowStock/":
			var items []map[string]any
			for _, s := range f.stock {
				if num(json.Number(fmt.Sprint(s["qty"]))) <= num(json.Number(r.URL.Query().Get("qty"))) {
					items = append(items, s)
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"items": items, "total_count": len(items)})
		default:
			items, total := searchList(r.URL.Query(), rt.list())
			json.NewEncoder(w).Encode(map[string]any{"items": items, "total_count": total})
		}
		return
	}
	w.WriteHeader(http.StatusNotFound)
	fmt.Fprint(w, `{"message":"Request does not match any route."}`)
}

var restPrefix = regexp.MustCompile(`^/rest(?:/([a-z][a-z0-9_]*))?/V1`)

// searchList applies searchCriteria: groups ANDed, filters in a group
// ORed; eq, in, lteq; sortOrders[0]; pageSize.
func searchList(q url.Values, all []map[string]any) ([]map[string]any, int) {
	type flt struct{ field, value, cond string }
	groups := map[string][]flt{}
	for k := range q {
		if !strings.HasPrefix(k, "searchCriteria[filter_groups]") || !strings.HasSuffix(k, "[field]") {
			continue
		}
		p := strings.TrimSuffix(k, "[field]")
		g := strings.SplitN(strings.TrimPrefix(p, "searchCriteria[filter_groups]["), "]", 2)[0]
		groups[g] = append(groups[g], flt{q.Get(k), q.Get(p + "[value]"), q.Get(p + "[condition_type]")})
	}
	match := func(m map[string]any, f flt) bool {
		v := fmt.Sprint(m[f.field])
		if _, ok := m[f.field]; !ok && f.field == "entity_id" {
			v = fmt.Sprint(m["id"]) // products answer with "id" and filter on entity_id
		}
		switch f.cond {
		case "eq":
			return strings.EqualFold(v, f.value) // MySQL's default collation ignores case
		case "in":
			for _, x := range strings.Split(f.value, ",") {
				if x == v {
					return true
				}
			}
		case "lteq":
			return num(json.Number(v)) <= num(json.Number(f.value))
		case "gteq": // numbers as numbers; dates ("2026-12-01 10:15:00") as text
			if a, err1 := strconv.ParseFloat(v, 64); err1 == nil {
				if b, err2 := strconv.ParseFloat(f.value, 64); err2 == nil {
					return a >= b
				}
			}
			return v >= f.value
		case "lt":
			return v < f.value
		case "gt":
			return num(json.Number(v)) > num(json.Number(f.value))
		}
		return false
	}
	var out []map[string]any
	for _, m := range all {
		ok := true
		for _, fs := range groups {
			any := false
			for _, f := range fs {
				any = any || match(m, f)
			}
			ok = ok && any
		}
		if ok {
			out = append(out, m)
		}
	}
	if field := q.Get("searchCriteria[sortOrders][0][field]"); field != "" {
		desc := q.Get("searchCriteria[sortOrders][0][direction]") == "DESC"
		sort.SliceStable(out, func(i, j int) bool {
			a, b := fmt.Sprint(out[i][field]), fmt.Sprint(out[j][field])
			if desc {
				return a > b
			}
			return a < b
		})
	}
	total := len(out)
	var size, page int
	fmt.Sscan(q.Get("searchCriteria[pageSize]"), &size)
	fmt.Sscan(q.Get("searchCriteria[currentPage]"), &page)
	if size > 0 && page > 1 {
		out = out[min((page-1)*size, len(out)):]
	}
	if size > 0 && len(out) > size {
		out = out[:size]
	}
	return out, total
}
