package stripe

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/flowdsl/integrations/connect"
)

// testKey is made up. It only ever reaches the fake.
const testKey = "rk_test_51FAKEfakeFAKEfakeKeyForTestsOnly"

// fakeStripe answers as api.stripe.com would for a restricted key, from
// made-up objects. Objects carry fields the client must never pass on
// (card details, addresses, metadata, descriptions) so tests can check
// they are dropped.
type fakeStripe struct {
	mu       sync.Mutex
	requests []fakeRequest

	key      string
	livemode bool
	// perms the key has, e.g. "customer_read", "charge_write". Write
	// implies read, as in Stripe.
	perms map[string]bool
	// lookupFirst answers 404 for an unknown object before checking
	// permission: the case the probes can't tell apart (fails closed).
	lookupFirst bool
	// status, when set, is every answer's status.
	status int
	// searchStatus, when set, is the customer search's status (400: search
	// not offered).
	searchStatus int

	objects map[string][]map[string]any // by list path, newest first
}

type fakeRequest struct {
	Method, Path string
	Query        url.Values
	Body         string
	Header       http.Header
}

func newFake() *fakeStripe {
	return &fakeStripe{
		key:     testKey,
		perms:   map[string]bool{"customer_read": true, "invoice_read": true, "charge_read": true, "dispute_read": true},
		objects: map[string][]map[string]any{},
	}
}

func (f *fakeStripe) add(path string, objs ...map[string]any) {
	for _, o := range objs {
		if _, ok := o["livemode"]; !ok {
			o["livemode"] = f.livemode
		}
		f.objects[path] = append(f.objects[path], o)
	}
	sort.SliceStable(f.objects[path], func(i, j int) bool {
		return num(f.objects[path][i]["created"]) > num(f.objects[path][j]["created"])
	})
}

func num(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

// permFor maps a path to the permission Stripe asks for.
func permFor(path string) string {
	parts := strings.Split(strings.TrimPrefix(path, "/v1/"), "/")
	switch parts[0] {
	case "customers":
		return "customer"
	case "invoices":
		return "invoice"
	case "charges", "refunds":
		return "charge"
	case "payment_intents":
		return "payment_intent"
	case "disputes":
		return "dispute"
	case "payouts":
		return "payout"
	case "transfers":
		return "transfer"
	case "subscriptions":
		return "subscription"
	case "credit_notes":
		return "credit_note"
	case "payment_links":
		return "payment_links"
	case "setup_intents":
		return "setup_intent"
	case "payment_methods":
		return "payment_method"
	}
	return parts[0]
}

func (f *fakeStripe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, fakeRequest{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Body: string(body), Header: r.Header.Clone()})
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	fail := func(status int, typ, code string) {
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
			"type": typ, "code": code,
			// Stripe's messages can quote part of the key; the client must not repeat them.
			"message": "Invalid API Key provided: " + f.key[:12] + "****",
		}})
	}
	if f.status != 0 {
		if f.status == http.StatusTooManyRequests {
			w.Header().Set("Stripe-Rate-Limited-Reason", "global-rate")
		}
		fail(f.status, "api_error", "")
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+f.key {
		fail(http.StatusUnauthorized, "invalid_request_error", "")
		return
	}
	res := permFor(r.URL.Path)
	if r.Method == http.MethodPost {
		if f.lookupFirst || f.perms[res+"_write"] {
			fail(http.StatusNotFound, "invalid_request_error", "resource_missing")
			return
		}
		fail(http.StatusForbidden, "invalid_request_error", "")
		return
	}
	if r.Method != http.MethodGet {
		fail(http.StatusMethodNotAllowed, "invalid_request_error", "")
		return
	}
	if !f.perms[res+"_read"] && !f.perms[res+"_write"] {
		fail(http.StatusForbidden, "invalid_request_error", "")
		return
	}
	q := r.URL.Query()
	if r.URL.Path == "/v1/customers/search" {
		if f.searchStatus != 0 {
			fail(f.searchStatus, "invalid_request_error", "")
			return
		}
		want := strings.TrimSuffix(strings.TrimPrefix(q.Get("query"), `email:"`), `"`)
		var data []map[string]any
		for _, o := range f.objects["/v1/customers"] {
			if strings.EqualFold(o["email"].(string), want) {
				data = append(data, o)
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"object": "search_result", "data": data, "has_more": false})
		return
	}
	// One object by id: GET /v1/<list>/<id>.
	if parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/"); len(parts) == 2 && parts[1] != "search" {
		for _, o := range f.objects["/v1/"+parts[0]] {
			if o["id"] == parts[1] {
				json.NewEncoder(w).Encode(o)
				return
			}
		}
		fail(http.StatusNotFound, "invalid_request_error", "resource_missing")
		return
	}
	all, ok := f.objects[r.URL.Path]
	if !ok && !strings.Contains("/v1/customers /v1/invoices /v1/charges /v1/refunds /v1/disputes", r.URL.Path) {
		fail(http.StatusNotFound, "invalid_request_error", "resource_missing")
		return
	}
	var data []map[string]any
	for _, o := range all {
		if !matches(o, q) {
			continue
		}
		data = append(data, o)
	}
	if after := q.Get("starting_after"); after != "" {
		for i, o := range data {
			if o["id"] == after {
				data = data[i+1:]
				break
			}
		}
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit < 1 || limit > 100 {
		limit = 10
	}
	more := len(data) > limit
	if more {
		data = data[:limit]
	}
	if data == nil {
		data = []map[string]any{}
	}
	json.NewEncoder(w).Encode(map[string]any{"object": "list", "url": r.URL.Path, "data": data, "has_more": more})
}

// matches applies the list filters the client uses.
func matches(o map[string]any, q url.Values) bool {
	for k, vs := range q {
		v := vs[0]
		switch k {
		case "limit", "starting_after":
		case "expand[]":
			if v != "data.payments" {
				return false
			}
		case "email", "customer", "status", "payment_intent":
			if o[k] != v {
				return false
			}
		case "created[gte]":
			n, _ := strconv.ParseInt(v, 10, 64)
			if num(o["created"]) < n {
				return false
			}
		case "created[lt]":
			n, _ := strconv.ParseInt(v, 10, 64)
			if num(o["created"]) >= n {
				return false
			}
		default:
			return false // a filter the fake doesn't know
		}
	}
	return true
}

func (f *fakeStripe) reqs() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRequest(nil), f.requests...)
}

func (f *fakeStripe) reset() {
	f.mu.Lock()
	f.requests = nil
	f.mu.Unlock()
}

// newClient serves f as https://api.stripe.com, TLS verification on.
func newClient(t *testing.T, f *fakeStripe) *Client {
	t.Helper()
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	tr.TLSClientConfig.ServerName = "example.com"
	hc := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	c, err := New(connect.Account{Provider: Provider, AccessToken: f.key}, WithHTTPClient(hc))
	if err != nil {
		t.Fatal(err)
	}
	return c
}
