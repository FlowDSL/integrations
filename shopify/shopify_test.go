package shopify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/shop"
)

// fakeStore answers as a store's Admin API at https://<name>.myshopify.com.
type fakeStore struct {
	mu        sync.Mutex
	queries   []string
	vars      []map[string]any
	tokens    atomic.Int32 // client credentials grants made
	scope     string       // granted scope in the token answer
	scopes    string       // file for currentAppInstallation
	orders    string       // when set, every orders query answers this file
	revokeOne atomic.Bool  // the next GraphQL call answers 401
}

func (f *fakeStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	send := func(file string) {
		b, err := os.ReadFile("testdata/" + file)
		if err != nil {
			panic(err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	switch r.URL.Path {
	case "/admin/oauth/access_token":
		r.ParseForm()
		if r.PostForm.Get("grant_type") != "client_credentials" || r.PostForm.Get("client_id") != "app_id" || r.PostForm.Get("client_secret") != "app_secret" {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid_client"}`))
			return
		}
		f.tokens.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"access_token": "shpat_from_grant", "scope": f.scope, "expires_in": 86399})
	case "/admin/api/" + APIVersion + "/graphql.json":
		if tok := r.Header.Get("X-Shopify-Access-Token"); tok != "shpat_from_grant" && tok != "shpat_fixed" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.revokeOne.CompareAndSwap(true, false) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &body)
		f.mu.Lock()
		f.queries = append(f.queries, body.Query)
		f.vars = append(f.vars, body.Variables)
		f.mu.Unlock()
		if strings.Contains(body.Query, "currentAppInstallation") {
			send(f.scopes)
			return
		}
		if f.orders != "" {
			send(f.orders)
			return
		}
		q, _ := body.Variables["q"].(string)
		switch {
		case strings.Contains(q, `"#1001"`):
			send("orders-1001.json")
		case strings.Contains(q, `"#1002"`):
			send("orders-1002.json")
		case q == `email:"jonas.k@example.com"`:
			send("orders-jonas.json")
		default:
			send("empty.json")
		}
	default:
		http.NotFound(w, r)
	}
}

var storeN atomic.Int32

func newStore(t *testing.T, f *fakeStore, acct connect.Account) *Client {
	t.Helper()
	if f.scope == "" {
		f.scope = "read_orders"
	}
	if f.scopes == "" {
		f.scopes = "scopes-read.json"
	}
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	tr.TLSClientConfig.ServerName = "example.com"
	acct.Provider = connect.Shopify
	if acct.StoreURL == "" {
		// A store name per test, so the in-memory token cache is per test.
		acct.StoreURL = fmt.Sprintf("test-%d", storeN.Add(1))
	}
	c, err := New(acct, WithHTTPClient(&http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var app = connect.Account{APIKey: "app_id", APISecret: "app_secret"}

func lookup(t *testing.T, c *Client, req packet.OrderLookupRequested) packet.OrderLookup {
	t.Helper()
	got, err := shop.Lookup(context.Background(), c, req, 3)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestShippedWithTracking(t *testing.T) {
	f := &fakeStore{}
	c := newStore(t, f, app)
	got := lookup(t, c, packet.OrderLookupRequested{Email: "Jonas.K@example.com", OrderNumber: "1001"})
	if got.Match != packet.OrderMatch || len(got.Orders) != 1 {
		t.Fatalf("%+v", got)
	}
	o := got.Orders[0]
	if o.Number != "1001" || o.Status != packet.OrderShipped || o.ShopStatus != "FULFILLED" || o.ShippingMethod != "Standard" {
		t.Errorf("%+v", o)
	}
	s := o.Shipments
	if len(s) != 1 || s[0].Carrier != "DHL Express" || s[0].TrackingNumber != "JD014600006281" || s[0].EstimatedDelivery == nil || s[0].EstimatedDelivery.Day() != 6 {
		t.Errorf("%+v", s)
	}
	if q, _ := f.vars[0]["q"].(string); q != `name:"#1001" OR name:"1001"` {
		t.Errorf("search %q", q)
	}
	// A second lookup reuses the token.
	lookup(t, c, packet.OrderLookupRequested{Email: "jonas.k@example.com", OrderNumber: "#1001"})
	if n := f.tokens.Load(); n != 1 {
		t.Errorf("%d token grants, want 1", n)
	}
}

func TestNotYetShipped(t *testing.T) {
	got := lookup(t, newStore(t, &fakeStore{}, app), packet.OrderLookupRequested{Email: "mila@example.com", OrderNumber: "1002"})
	if got.Match != packet.OrderMatch || got.Orders[0].Status != packet.OrderProcessing || len(got.Orders[0].Shipments) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestOtherCustomersOrderLeaksNothing(t *testing.T) {
	got := lookup(t, newStore(t, &fakeStore{}, app), packet.OrderLookupRequested{Email: "jonas.k@example.com", OrderNumber: "1002"})
	raw, _ := json.Marshal(got)
	if got.Match != packet.OrderEmailMismatch || len(got.Orders) != 0 || strings.Contains(string(raw), "apron") || strings.Contains(string(raw), "mila") {
		t.Fatalf("%s", raw)
	}
}

func TestNotFound(t *testing.T) {
	got := lookup(t, newStore(t, &fakeStore{}, app), packet.OrderLookupRequested{Email: "jonas.k@example.com", OrderNumber: "7777"})
	if got.Match != packet.OrderNotFound {
		t.Fatalf("%+v", got)
	}
}

func TestSeveralByEmail(t *testing.T) {
	got := lookup(t, newStore(t, &fakeStore{}, app), packet.OrderLookupRequested{Email: "jonas.k@example.com"})
	if got.Match != packet.OrderMatch || len(got.Orders) != 3 {
		t.Fatalf("%+v", got)
	}
	want := []string{packet.OrderPendingPayment, packet.OrderDelivered, packet.OrderCancelled}
	for i, o := range got.Orders {
		if o.Status != want[i] {
			t.Errorf("order %s: %s, want %s", o.Number, o.Status, want[i])
		}
	}
}

// Only queries are sent, never a mutation, and the token goes only in the
// header.
func TestOnlyQueries(t *testing.T) {
	f := &fakeStore{}
	c := newStore(t, f, app)
	lookup(t, c, packet.OrderLookupRequested{Email: "jonas.k@example.com"})
	lookup(t, c, packet.OrderLookupRequested{Email: "jonas.k@example.com", OrderNumber: "1001"})
	if err := c.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, q := range f.queries {
		if !strings.HasPrefix(strings.TrimSpace(q), "query") || strings.Contains(strings.ToLower(q), "mutation") {
			t.Errorf("not a plain query: %s", q)
		}
	}
}

func TestWriteScopesRefused(t *testing.T) {
	_, err := newStore(t, &fakeStore{scope: "read_orders,write_orders"}, app).OrdersByEmail(context.Background(), "a@b.co", 1)
	if !errors.Is(err, shop.ErrWriteAccess) {
		t.Errorf("grant with write_orders: %v", err)
	}
	err = newStore(t, &fakeStore{scopes: "scopes-write.json"}, connect.Account{AccessToken: "shpat_fixed"}).Check(context.Background())
	if !errors.Is(err, shop.ErrWriteAccess) {
		t.Errorf("fixed token with write_orders: %v", err)
	}
	_, err = newStore(t, &fakeStore{scope: "read_products"}, app).OrdersByEmail(context.Background(), "a@b.co", 1)
	if !errors.Is(err, ErrNoReadOrders) {
		t.Errorf("no read_orders: %v", err)
	}
	if err := newStore(t, &fakeStore{}, connect.Account{AccessToken: "shpat_fixed"}).Check(context.Background()); err != nil {
		t.Errorf("fixed read-only token: %v", err)
	}
}

func TestErrors(t *testing.T) {
	ctx := context.Background()
	_, err := newStore(t, &fakeStore{}, connect.Account{APIKey: "app_id", APISecret: "wrong"}).OrdersByEmail(ctx, "a@b.co", 1)
	if !errors.Is(err, connect.ErrNeedsReconnect) || strings.Contains(err.Error(), "wrong") {
		t.Errorf("bad secret: %v", err)
	}
	_, err = newStore(t, &fakeStore{orders: "access-denied.json"}, app).OrdersByEmail(ctx, "a@b.co", 1)
	if !errors.Is(err, ErrCustomerData) || !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("access denied: %v", err)
	}
	_, err = newStore(t, &fakeStore{orders: "throttled.json"}, app).OrdersByEmail(ctx, "a@b.co", 1)
	var rl interface{ RateLimited() bool }
	if !errors.As(err, &rl) || !rl.RateLimited() {
		t.Errorf("throttled: %v", err)
	}
	_, err = newStore(t, &fakeStore{}, connect.Account{AccessToken: "shpat_revoked"}).OrdersByEmail(ctx, "a@b.co", 1)
	if !errors.Is(err, connect.ErrNeedsReconnect) || strings.Contains(err.Error(), "shpat") {
		t.Errorf("revoked fixed token: %v", err)
	}
}

// A grant's token revoked before it expires: one new grant, then it works.
func TestRevokedGrantTokenRenewedOnce(t *testing.T) {
	f := &fakeStore{}
	c := newStore(t, f, app)
	lookup(t, c, packet.OrderLookupRequested{Email: "jonas.k@example.com"})
	f.revokeOne.Store(true)
	lookup(t, c, packet.OrderLookupRequested{Email: "jonas.k@example.com"})
	if n := f.tokens.Load(); n != 2 {
		t.Errorf("%d grants, want 2", n)
	}
}

func TestStoreURL(t *testing.T) {
	for in, want := range map[string]string{
		"my-shop": "https://my-shop.myshopify.com", "My-Shop.myshopify.com": "https://my-shop.myshopify.com",
		"https://my-shop.myshopify.com/admin/orders?x=1": "https://my-shop.myshopify.com",
	} {
		if got, err := StoreURL(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, in := range []string{"shop.example.com", "https://evil.com/.myshopify.com", "my_shop", "", "-x", "a.myshopify.com.evil.com"} {
		if got, err := StoreURL(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
	if _, err := New(connect.Account{Provider: connect.Shopify, StoreURL: "my-shop"}); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("no credentials: %v", err)
	}
}
