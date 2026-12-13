// Package prestashop reads a PrestaShop shop over its Webservice and
// registers as the "prestashop" shop provider: a customer's order lookup
// (shop.Shop), the owner's own reads (shopops.Reports), and the store
// changes the owner approves (shopops writes; writes.go).
//
// Access is a Webservice key the shop owner makes (Advanced Parameters >
// Webservice), with GET ticked on the resources the automations read, and
// POST or PATCH only on what a store change needs (Changes). Reads are GET;
// only the functions in writes.go send anything else, each called after
// the owner's OK. Requests go over HTTPS, with the key as the HTTP Basic
// user name and an empty password, as PrestaShop's docs recommend; never as
// ws_key in the query string, where it would reach server logs.
//
// Answers are asked for as JSON (output_format=JSON). The one exception is
// Check, which reads the key's resource list as XML: that list is where
// PrestaShop says what the key may do, and its JSON form is not reliable.
//
// The shop's address is one the owner typed, so requests go through
// egress.Client: public addresses only, checked after DNS, no redirects.
//
// Shops without friendly URLs have no /api/ route; the client then uses
// /webservice/dispatcher.php?url=..., which every PrestaShop has.
//
// Multistore: an account with StoreID reads that shop (id_shop=N), never
// id_shop=all. PrestaShop's dates carry no time zone; they are read in the
// account's TimeZone (the shop's), UTC when it is empty.
package prestashop

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/egress"
	"github.com/flowdsl/integrations/shop"
)

func init() {
	shop.Register(connect.PrestaShop, func(_ context.Context, a connect.Account) (shop.Shop, error) {
		return New(a)
	})
}

// maxBody caps one answer. A page of 250 orders with their lines is far
// smaller.
const maxBody = 8 << 20

// pageSize is the most rows one list request asks for.
const pageSize = 250

// Client is one PrestaShop shop.
type Client struct {
	base   string // https://example.com[/path]
	key    string
	shopID string
	lang   string
	loc    *time.Location
	http   *http.Client

	mu         sync.Mutex
	dispatcher bool   // no friendly URLs: use /webservice/dispatcher.php
	version    string // PSWS-Version of the last answer
	states     map[string]orderState
	cancelIDs  []string // states whose e-mail template is order_canceled
	currencies map[string]string
}

// Option changes a Client.
type Option func(*Client)

// WithHTTPClient replaces the egress client (tests).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithLanguage picks the language id whose text multilingual fields use
// (order state and product names). Default: the first the shop gives.
func WithLanguage(id string) Option { return func(c *Client) { c.lang = id } }

var keyRE = regexp.MustCompile(`^[A-Za-z0-9]{32}$`)

var digitsRE = regexp.MustCompile(`^[0-9]{1,10}$`)

// New returns a client for a resolved prestashop account: StoreURL, the
// Webservice key as APIKey, and optionally StoreID and TimeZone.
func New(a connect.Account, opts ...Option) (*Client, error) {
	if a.Provider != connect.PrestaShop {
		return nil, fmt.Errorf("prestashop: account provider is %q", a.Provider)
	}
	base, err := egress.StoreURL(a.StoreURL)
	if err != nil {
		return nil, fmt.Errorf("prestashop: shop address: %w", err)
	}
	if !keyRE.MatchString(a.APIKey) {
		return nil, fmt.Errorf("prestashop: %w: the Webservice key is missing or is not 32 letters and digits", connect.ErrNeedsReconnect)
	}
	if a.StoreCode != "" && !digitsRE.MatchString(a.StoreCode) {
		return nil, fmt.Errorf("prestashop: the shop id %q is not a number", a.StoreCode)
	}
	loc := time.UTC
	if a.TimeZone != "" {
		if loc, err = time.LoadLocation(a.TimeZone); err != nil {
			return nil, fmt.Errorf("prestashop: time zone %q: %w", a.TimeZone, err)
		}
	}
	c := &Client{base: base, key: a.APIKey, shopID: a.StoreCode, loc: loc, http: egress.Client(egress.Options{})}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// Methods is what a key may do with one resource.
type Methods struct {
	Get, Head, Post, Put, Patch, Delete bool
}

// Writes reports whether the key may change the resource.
func (m Methods) Writes() bool { return m.Post || m.Put || m.Patch || m.Delete }

// Access is what Check found: the shop's name, its version when it says, and
// each resource the key may use.
type Access struct {
	ShopName  string
	Version   string
	Resources map[string]Methods
}

// Missing returns the resources in need that the key may not read, sorted.
func (a Access) Missing(need []string) []string {
	var out []string
	for _, r := range need {
		if !a.Resources[r].Get {
			out = append(out, r)
		}
	}
	sort.Strings(out)
	return out
}

// Writable returns the resources the key may change, sorted. Nothing here
// changes them; the host can tell the owner the key gives more than needed.
func (a Access) Writable() []string {
	var out []string
	for r, m := range a.Resources {
		if m.Writes() {
			out = append(out, r)
		}
	}
	sort.Strings(out)
	return out
}

// Check makes one read with the key, for a host to call before it saves the
// account: the address answers as a PrestaShop Webservice, the key is
// accepted, and the answer lists what the key may do with each resource. It
// tries /api/ first and then the dispatcher, and remembers which answered.
func (c *Client) Check(ctx context.Context) (Access, error) {
	body, hdr, err := c.do(ctx, "", nil, false)
	if err != nil {
		return Access{}, err
	}
	var doc struct {
		XMLName xml.Name
		API     *struct {
			ShopName string     `xml:"shopName,attr"`
			Items    []resource `xml:",any"`
		} `xml:"api"`
	}
	// A key that may use nothing still gets <prestashop><api/>.
	if err := xml.Unmarshal(body, &doc); err != nil || doc.XMLName.Local != "prestashop" || doc.API == nil {
		return Access{}, fmt.Errorf("%w: the answer is not a PrestaShop Webservice resource list", ErrNotPrestaShop)
	}
	acc := Access{ShopName: strings.TrimSpace(doc.API.ShopName), Version: strings.TrimSpace(hdr.Get("Psws-Version")), Resources: map[string]Methods{}}
	for _, it := range doc.API.Items {
		acc.Resources[it.XMLName.Local] = Methods{
			Get: yes(it.Get), Head: yes(it.Head), Post: yes(it.Post), Put: yes(it.Put), Patch: yes(it.Patch), Delete: yes(it.Delete),
		}
	}
	return acc, nil
}

type resource struct {
	XMLName xml.Name
	Get     string `xml:"get,attr"`
	Head    string `xml:"head,attr"`
	Post    string `xml:"post,attr"`
	Put     string `xml:"put,attr"`
	Patch   string `xml:"patch,attr"`
	Delete  string `xml:"delete,attr"`
}

func yes(s string) bool { return strings.EqualFold(strings.TrimSpace(s), "true") }

// Needs are the resources each node reads with GET. Optional resources make
// an answer richer when the key allows them and are skipped when it doesn't.
var Needs = map[string]struct{ Required, Optional []string }{
	"flowdsl/shop-order-lookup":     {Required: []string{"orders", "customers", "order_states", "order_carriers", "carriers"}},
	"flowdsl/shop-orders-review":    {Required: []string{"orders", "order_states", "currencies"}, Optional: []string{"customers"}},
	"flowdsl/shop-stock-low":        {Required: []string{"stock_availables", "products"}, Optional: []string{"combinations", "suppliers"}},
	"flowdsl/shop-sales-summary":    {Required: []string{"orders", "order_states", "currencies"}},
	"flowdsl/shop-returns-list":     {Required: []string{"order_returns", "orders"}, Optional: []string{"customers"}},
	"flowdsl/shop-company-accounts": {Required: []string{"customers", "orders", "order_states", "currencies"}, Optional: []string{"groups"}},
	// Wave 3: the reads before a store change, and what the changes read.
	"flowdsl/shop-risky-orders":         {Required: []string{"orders", "order_states", "currencies", "customers"}, Optional: []string{"addresses", "countries"}},
	"flowdsl/shop-order-cancel":         {Required: []string{"orders", "order_states", "customers"}},
	"flowdsl/shop-product-texts":        {Required: []string{"products"}, Optional: []string{"languages"}},
	"flowdsl/shop-product-texts-update": {Required: []string{"products"}, Optional: []string{"languages"}},
	"flowdsl/shop-prices-read":          {Required: []string{"products", "specific_prices"}, Optional: []string{"groups"}},
	"flowdsl/shop-prices-update":        {Required: []string{"products", "specific_prices"}, Optional: []string{"groups"}},
}

// Changes are the methods each write node needs beyond GET, per resource.
// Each change waits for the owner's OK in the flow. languages is read only
// when a step names a language (storeView), groups only for a price list.
// A group's prices are specific_prices only: products is not changed.
var Changes = map[string]map[string][]string{
	"flowdsl/shop-order-cancel":         {"order_histories": {http.MethodPost}},
	"flowdsl/shop-product-texts-update": {"products": {http.MethodPatch}},
	"flowdsl/shop-prices-update":        {"products": {http.MethodPatch}, "specific_prices": {http.MethodPost, http.MethodPatch}},
}

// MissingChanges returns "resource METHOD" for each method in need the key
// may not use, sorted.
func (a Access) MissingChanges(need map[string][]string) []string {
	var out []string
	for res, methods := range need {
		m := a.Resources[res]
		for _, method := range methods {
			ok := false
			switch method {
			case http.MethodPost:
				ok = m.Post
			case http.MethodPut:
				ok = m.Put
			case http.MethodPatch:
				ok = m.Patch
			case http.MethodDelete:
				ok = m.Delete
			}
			if !ok {
				out = append(out, res+" "+method)
			}
		}
	}
	sort.Strings(out)
	return out
}

// ErrNotPrestaShop means the address did not answer as a PrestaShop
// Webservice.
var ErrNotPrestaShop = errors.New("prestashop: the address did not answer as a PrestaShop Webservice")

// ErrDisabled means the shop's Webservice is switched off.
var ErrDisabled = errors.New("prestashop: the shop's Webservice is switched off (Advanced Parameters > Webservice)")

// AccessError means the key may not read a resource, or may not read the
// shop it was asked about. It unwraps to connect.ErrNeedsReconnect: the
// owner ticks the box (or picks the shop) for the key and connects again.
type AccessError struct {
	Resource string // e.g. orders; empty when the shop is refused
	Shop     string
	Code     int
	Write    bool // the key may read the resource but not change it
}

func (e *AccessError) Error() string {
	switch {
	case e.Resource == "":
		return fmt.Sprintf("prestashop: the key may not read shop %s (code %d)", e.Shop, e.Code)
	case e.Write:
		return fmt.Sprintf("prestashop: the key may not change %s (code %d)", e.Resource, e.Code)
	}
	return fmt.Sprintf("prestashop: the key may not read %s (code %d)", e.Resource, e.Code)
}

// Unwrap: a key that may not read needs connecting again. A key that may
// read but not change is not: the owner's reads keep working, and the write
// says which box to tick.
func (e *AccessError) Unwrap() error {
	if e.Write {
		return nil
	}
	return connect.ErrNeedsReconnect
}

var errNotFound = errors.New("prestashop: not found")

// errUnknownResource: the shop has no such resource (code 27), e.g.
// order_returns on a version that does not expose it.
var errUnknownResource = errors.New("prestashop: the shop has no such resource")

// Error is a failed request. It never holds the key or the query string.
type Error struct {
	Status int
	Code   int // PrestaShop's error code, when it sent one
	After  time.Duration
}

func (e *Error) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("prestashop: HTTP %d (code %d)", e.Status, e.Code)
	}
	return fmt.Sprintf("prestashop: HTTP %d", e.Status)
}

// Temporary: the shop or its host failed; try later.
func (e *Error) Temporary() bool { return e.Status >= 500 || e.Status == http.StatusRequestTimeout }

// RateLimited: the shop's host is throttling (PrestaShop itself has no rate
// limit; a host or firewall in front of it may).
func (e *Error) RateLimited() bool { return e.Status == http.StatusTooManyRequests }

// list reads a resource list as JSON into into ({"orders":[...]}). q holds
// display, filter, sort and limit.
func (c *Client) list(ctx context.Context, res string, q url.Values, into any) error {
	body, _, err := c.do(ctx, res, q, true)
	if err != nil {
		return err
	}
	// An empty list is [] or, on some versions, an empty answer.
	if len(bytes.TrimSpace(body)) == 0 || bytes.Equal(bytes.TrimSpace(body), []byte("[]")) {
		return nil
	}
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("%w: the answer for %s is not what PrestaShop sends: %v", ErrNotPrestaShop, res, err)
	}
	return nil
}

// do sends one GET. path is the resource ("" for the resource list); json
// asks for JSON. With friendly URLs off it retries once on the dispatcher.
func (c *Client) do(ctx context.Context, path string, q url.Values, asJSON bool) ([]byte, http.Header, error) {
	return c.call(ctx, request{method: http.MethodGet, path: path, q: q, asJSON: asJSON})
}

// request is one call to the Webservice. Only the write functions in
// writes.go send a method other than GET, each after the owner's OK.
type request struct {
	method string
	path   string
	q      url.Values
	body   []byte // XML, for POST, PUT and PATCH
	asJSON bool
}

// call sends r. A plain 404 on /api/ means friendly URLs are off: it is
// sent once more to the dispatcher (a 404 page changed nothing).
func (c *Client) call(ctx context.Context, r request) ([]byte, http.Header, error) {
	c.mu.Lock()
	disp := c.dispatcher
	c.mu.Unlock()
	body, hdr, err := c.send(ctx, r, disp)
	defer func() {
		if hdr != nil && hdr.Get("Psws-Version") != "" {
			c.mu.Lock()
			c.version = strings.TrimSpace(hdr.Get("Psws-Version"))
			c.mu.Unlock()
		}
	}()
	var pe *plain404
	if !disp && errors.As(err, &pe) {
		body, hdr, err = c.send(ctx, r, true)
		if err == nil {
			c.mu.Lock()
			c.dispatcher = true
			c.mu.Unlock()
		}
	}
	if errors.As(err, &pe) {
		return nil, nil, fmt.Errorf("%w: %s and %s answered 404", ErrNotPrestaShop, "/api/", "/webservice/dispatcher.php")
	}
	return body, hdr, err
}

// plain404 is a 404 that is not PrestaShop's: no Webservice at that path.
type plain404 struct{}

func (*plain404) Error() string { return "prestashop: 404 without a Webservice answer" }

func (c *Client) send(ctx context.Context, r request, disp bool) ([]byte, http.Header, error) {
	path := r.path
	v := url.Values{}
	for k, vs := range r.q {
		v[k] = vs
	}
	if r.asJSON {
		v.Set("output_format", "JSON")
	}
	if c.shopID != "" {
		v.Set("id_shop", c.shopID)
	}
	var u string
	if disp {
		v.Set("url", path)
		u = c.base + "/webservice/dispatcher.php?" + v.Encode()
	} else {
		u = c.base + "/api/" + path
		if len(v) > 0 {
			u += "?" + v.Encode()
		}
	}
	var rd io.Reader
	if r.body != nil {
		rd = bytes.NewReader(r.body)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, u, rd)
	if err != nil {
		return nil, nil, fmt.Errorf("prestashop: %w", err)
	}
	req.SetBasicAuth(c.key, "")
	if r.asJSON {
		req.Header.Set("Accept", "application/json")
	}
	if r.body != nil {
		req.Header.Set("Content-Type", "text/xml; charset=utf-8")
	}
	req.Header.Set("User-Agent", "flowdsl-integrations (+https://flowdsl.com)")
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // drop the URL: it carries filters
		}
		if errors.Is(err, egress.ErrBlockedHost) {
			return nil, nil, egress.ErrBlockedHost
		}
		return nil, nil, fmt.Errorf("prestashop: %w", err)
	}
	if err := egress.CheckRedirect(resp); err != nil {
		resp.Body.Close()
		return nil, nil, err
	}
	body, err := egress.ReadBody(resp, maxBody)
	if err != nil {
		return nil, nil, fmt.Errorf("prestashop: %w", err)
	}
	if resp.StatusCode/100 == 2 {
		return body, resp.Header, nil
	}
	return nil, nil, c.failure(resp, body, path, r.method != http.MethodGet)
}

// failure turns an error answer into an error. PrestaShop's errors are
// {"errors":[{"code":N,"message":"..."}]} in JSON and <errors><error><code>
// in XML; the message is never kept (it may quote the request).
func (c *Client) failure(resp *http.Response, body []byte, path string, write bool) error {
	code, ps := errorCode(body)
	e := &Error{Status: resp.StatusCode, Code: code}
	res := path
	if i := strings.IndexByte(res, '/'); i >= 0 {
		res = res[:i]
	}
	switch {
	case resp.StatusCode == http.StatusNotFound && !ps:
		return &plain404{}
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%w: %v", errNotFound, e)
	case resp.StatusCode == http.StatusUnauthorized && code == 26,
		resp.StatusCode == http.StatusMethodNotAllowed && code == 25:
		return &AccessError{Resource: res, Code: code, Write: write}
	case resp.StatusCode == http.StatusForbidden && code == 132:
		return &AccessError{Shop: c.shopID, Code: code}
	case resp.StatusCode == http.StatusBadRequest && code == 27:
		return fmt.Errorf("%w: %s", errUnknownResource, res)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: %v", connect.ErrNeedsReconnect, e)
	case resp.StatusCode == http.StatusServiceUnavailable && ps && disabledMessage(body):
		return ErrDisabled
	case resp.StatusCode == http.StatusTooManyRequests:
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			e.After = time.Duration(s) * time.Second
		}
	}
	return e
}

// errorCode reads PrestaShop's first error code, and whether the answer was
// a PrestaShop error at all.
func errorCode(body []byte) (int, bool) {
	var j struct {
		Errors []struct {
			Code json.Number `json:"code"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &j) == nil && j.Errors != nil {
		if len(j.Errors) > 0 {
			n, _ := j.Errors[0].Code.Int64()
			return int(n), true
		}
		return 0, true
	}
	var x struct {
		XMLName xml.Name
		Errors  []struct {
			Code string `xml:"code"`
		} `xml:"errors>error"`
	}
	if xml.Unmarshal(body, &x) == nil && x.XMLName.Local == "prestashop" {
		if len(x.Errors) > 0 {
			n, _ := strconv.Atoi(strings.TrimSpace(x.Errors[0].Code))
			return n, true
		}
		return 0, true
	}
	return 0, false
}

func disabledMessage(body []byte) bool {
	return bytes.Contains(bytes.ToLower(body), []byte("disabled"))
}

// filterValue is a value for filter[...]=[v]. PrestaShop reads [ ] | , % !
// as filter syntax, so a value holding one is refused rather than sent: a
// customer's email or order number must not widen the search.
func filterValue(s string) (string, bool) {
	if s == "" || strings.ContainsAny(s, "[]|,%!<>\\\"'`\r\n\t ") {
		return "", false
	}
	return s, true
}

// anyOf is the filter for any of ids: [1|2|3]. ids must be digits.
func anyOf(ids []string) string { return "[" + strings.Join(ids, "|") + "]" }

// dateRange is the filter for [from, until) in the shop's time zone.
func (c *Client) dateRange(from, until time.Time) string {
	const layout = "2006-01-02 15:04:05"
	return "[" + from.In(c.loc).Format(layout) + "," + until.In(c.loc).Format(layout) + "]"
}

// at reads a PrestaShop date ("2026-12-01 10:22:31", shop time).
func (c *Client) at(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasPrefix(s, "0000-00-00") {
		return nil
	}
	t, err := time.ParseInLocation("2006-01-02 15:04:05", s, c.loc)
	if err != nil {
		return nil
	}
	t = t.UTC()
	return &t
}

// text is a JSON string, number, bool or null, as text. PrestaShop sends
// most values as strings, some as numbers, and may leave empty ones out.
type text string

func (t *text) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*t = text(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err == nil {
		*t = text(n.String())
		return nil
	}
	var v bool
	if err := json.Unmarshal(b, &v); err == nil {
		if v {
			*t = "1"
		} else {
			*t = "0"
		}
		return nil
	}
	*t = ""
	return nil
}

func (t text) String() string { return strings.TrimSpace(string(t)) }
func (t text) Int() int       { n, _ := strconv.Atoi(t.String()); return n }
func (t text) Bool() bool     { s := t.String(); return s == "1" || strings.EqualFold(s, "true") }

// ml is a multilingual field: a plain string on a one-language shop, else
// [{"id":"1","value":"..."}].
type ml struct {
	plain string
	langs []struct {
		ID    text `json:"id"`
		Value text `json:"value"`
	}
}

func (m *ml) UnmarshalJSON(b []byte) error {
	if err := json.Unmarshal(b, &m.langs); err == nil {
		return nil
	}
	var t text
	_ = t.UnmarshalJSON(b)
	m.plain = t.String()
	return nil
}

// in returns the text in language id, else the first non-empty one.
func (m ml) in(id string) string {
	if m.plain != "" {
		return m.plain
	}
	for _, l := range m.langs {
		if id != "" && l.ID.String() == id && l.Value.String() != "" {
			return l.Value.String()
		}
	}
	for _, l := range m.langs {
		if l.Value.String() != "" {
			return l.Value.String()
		}
	}
	return ""
}

// has reports whether any language's text is v.
func (m ml) has(v string) bool {
	if m.plain != "" {
		return m.plain == v
	}
	for _, l := range m.langs {
		if l.Value.String() == v {
			return true
		}
	}
	return false
}

func uniq(ids []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		if digitsRE.MatchString(id) && id != "0" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// chunks splits ids for filters, so a URL stays short.
func chunks(ids []string, n int) [][]string {
	var out [][]string
	for len(ids) > n {
		out = append(out, ids[:n])
		ids = ids[n:]
	}
	if len(ids) > 0 {
		out = append(out, ids)
	}
	return out
}
