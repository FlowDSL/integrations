package egress

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDNS answers lookups from a table; answer, when set, decides instead
// (rebinding tests). It counts lookups per host.
type fakeDNS struct {
	mu      sync.Mutex
	table   map[string][]string
	answer  func(host string, n int) []string
	lookups map[string]int
}

func (f *fakeDNS) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lookups == nil {
		f.lookups = map[string]int{}
	}
	f.lookups[host]++
	var ss []string
	if f.answer != nil {
		ss = f.answer(host, f.lookups[host])
	} else {
		ss = f.table[host]
	}
	if len(ss) == 0 {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	var out []netip.Addr
	for _, s := range ss {
		out = append(out, netip.MustParseAddr(s))
	}
	return out, nil
}

func (f *fakeDNS) count(host string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lookups[host]
}

// fakeNet sends a dial for a public test address to a local server and
// records every address the guard asked to dial.
type fakeNet struct {
	mu     sync.Mutex
	routes map[string]string // checked "ip:port" or "ip" → local server addr
	dialed []string
}

func (f *fakeNet) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	f.mu.Lock()
	f.dialed = append(f.dialed, addr)
	host, _, _ := net.SplitHostPort(addr)
	to, ok := f.routes[addr]
	if !ok {
		to, ok = f.routes[host]
	}
	f.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("test network: nothing at %s", addr)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, to)
}

func (f *fakeNet) Dialed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.dialed...)
}

// setup serves h on a local server reachable as the public test address
// 93.184.216.34 under the names api.example.com and other.example.org
// (other public addresses), and returns a guard wired to it.
func setup(t *testing.T, h http.Handler) (*Guard, *fakeDNS, *fakeNet) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	local := strings.TrimPrefix(srv.URL, "http://")
	dns := &fakeDNS{table: map[string][]string{
		"api.example.com":   {"93.184.216.34"},
		"other.example.org": {"93.184.216.35"},
		"v6.example.com":    {"2606:4700:4700::1111"},
	}}
	nw := &fakeNet{routes: map[string]string{"93.184.216.34": local, "93.184.216.35": local, "2606:4700:4700::1111": local}}
	return &Guard{Resolver: dns, Dial: nw.Dial}, dns, nw
}

func get(t *testing.T, g *Guard, url string, p Policy) (Response, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return g.Do(context.Background(), req, p)
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if CodeOf(err) != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

var okHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true,"id":9007199254740993}`))
})

func TestBlocked(t *testing.T) {
	blockedAddrs := []string{
		// IPv4 private, loopback, link-local, metadata, carrier NAT, test nets, multicast
		"10.1.2.3", "172.16.0.1", "172.31.255.255", "192.168.1.1", "127.0.0.1", "127.255.0.1", "0.0.0.0",
		"169.254.169.254", "169.254.0.1", "100.100.100.200", "100.64.0.1", "192.0.2.1", "198.51.100.7",
		"203.0.113.9", "198.18.0.1", "224.0.0.1", "255.255.255.255", "240.0.0.1",
		// IPv6 loopback, unspecified, unique local (AWS metadata), link-local, site-local, multicast
		"::1", "::", "fd00:ec2::254", "fc00::1", "fe80::1", "fec0::1", "ff02::1",
		// IPv4 in IPv6: mapped, NAT64, 6to4, Teredo, documentation
		"::ffff:127.0.0.1", "::ffff:169.254.169.254", "::ffff:10.0.0.1", "64:ff9b::7f00:1",
		"64:ff9b::a9fe:a9fe", "2002:7f00:1::1", "2001:0:4136:e378::1", "2001:db8::1",
	}
	for _, s := range blockedAddrs {
		if !Blocked(netip.MustParseAddr(s)) {
			t.Errorf("%s is not blocked", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "93.184.216.34", "1.1.1.1", "2606:4700:4700::1111", "2a00:1450:4001:80b::200e", "::ffff:8.8.8.8"} {
		if Blocked(netip.MustParseAddr(s)) {
			t.Errorf("%s is blocked", s)
		}
	}
	if !Blocked(netip.MustParseAddr("fe80::1%eth0")) {
		t.Error("a zoned address is not blocked")
	}
}

func TestPrivateLiteralsNeverDialled(t *testing.T) {
	g, _, nw := setup(t, okHandler)
	for _, u := range []string{
		"https://127.0.0.1/x", "https://10.0.0.1/", "https://169.254.169.254/latest/meta-data/",
		"https://[::1]/", "https://[fd00:ec2::254]/latest/meta-data/", "https://[::ffff:127.0.0.1]/",
		"https://[fe80::1]/", "https://100.100.100.200/latest/meta-data/",
	} {
		_, err := get(t, g, u, Policy{})
		wantCode(t, err, CodeBlockedAddress)
	}
	if d := nw.Dialed(); len(d) != 0 {
		t.Fatalf("dialled %v", d)
	}
}

func TestBlockedNames(t *testing.T) {
	g, dns, _ := setup(t, okHandler)
	for _, u := range []string{"https://localhost/", "https://api.localhost/", "https://metadata.google.internal/computeMetadata/v1/", "https://printer.local/", "https://intranet/"} {
		_, err := get(t, g, u, Policy{})
		wantCode(t, err, CodeBlockedAddress)
	}
	if n := dns.count("metadata.google.internal"); n != 0 {
		t.Fatalf("looked up a blocked name %d times", n)
	}
}

func TestResolvesToPrivate(t *testing.T) {
	g, dns, nw := setup(t, okHandler)
	dns.table["internal.example.com"] = []string{"10.0.0.5"}
	dns.table["mixed.example.com"] = []string{"93.184.216.34", "127.0.0.1"}
	dns.table["meta.example.com"] = []string{"169.254.169.254"}
	dns.table["v6meta.example.com"] = []string{"fd00:ec2::254"}
	dns.table["mapped.example.com"] = []string{"::ffff:192.168.0.10"}
	for _, h := range []string{"internal", "mixed", "meta", "v6meta", "mapped"} {
		_, err := get(t, g, "http://"+h+".example.com/", Policy{AllowHTTP: true})
		wantCode(t, err, CodeBlockedAddress)
	}
	if d := nw.Dialed(); len(d) != 0 {
		t.Fatalf("dialled %v", d)
	}
}

func TestPublicIPv6(t *testing.T) {
	g, _, nw := setup(t, okHandler)
	r, err := get(t, g, "http://v6.example.com/", Policy{AllowHTTP: true})
	if err != nil || r.Status != 200 {
		t.Fatalf("status %d, err %v", r.Status, err)
	}
	if d := nw.Dialed(); len(d) != 1 || d[0] != "[2606:4700:4700::1111]:80" {
		t.Fatalf("dialled %v", d)
	}
}

// DNS rebinding: the name answers with a public address once, then with
// 127.0.0.1. The guard dials the address it checked, never a second lookup's.
func TestDNSRebinding(t *testing.T) {
	g, dns, nw := setup(t, okHandler)
	dns.answer = func(host string, n int) []string {
		if host != "rebind.example.com" {
			return dns.table[host]
		}
		if n == 1 {
			return []string{"93.184.216.34"}
		}
		return []string{"127.0.0.1"}
	}
	r, err := get(t, g, "http://rebind.example.com/", Policy{AllowHTTP: true})
	if err != nil || r.Status != 200 {
		t.Fatalf("first call: status %d, err %v", r.Status, err)
	}
	if n := dns.count("rebind.example.com"); n != 1 {
		t.Fatalf("lookups = %d, want 1 (the dial must use the checked address)", n)
	}
	if d := nw.Dialed(); len(d) != 1 || d[0] != "93.184.216.34:80" {
		t.Fatalf("dialled %v, want only the checked public address", d)
	}
	// The next lookup answers 127.0.0.1: refused, nothing dialled.
	_, err = get(t, g, "http://rebind.example.com/", Policy{AllowHTTP: true})
	wantCode(t, err, CodeBlockedAddress)
	if d := nw.Dialed(); len(d) != 1 {
		t.Fatalf("dialled %v after the rebind", d)
	}
}

func TestRedirectToMetadata(t *testing.T) {
	for _, target := range []string{
		"http://169.254.169.254/latest/meta-data/iam/security-credentials/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"http://evil.example.org/", // resolves to 10.0.0.1
	} {
		t.Run(target, func(t *testing.T) {
			g, dns, nw := setup(t, http.RedirectHandler(target, http.StatusFound))
			dns.table["evil.example.org"] = []string{"10.0.0.1"}
			_, err := get(t, g, "http://api.example.com/start", Policy{AllowHTTP: true})
			wantCode(t, err, CodeBlockedAddress)
			if d := nw.Dialed(); len(d) != 1 {
				t.Fatalf("dialled %v, want only the first host", d)
			}
		})
	}
}

func TestRedirectToHTTPRefused(t *testing.T) {
	// An https call redirected to http: refused by the scheme rule on the
	// redirect (checked through CheckURL, as the redirect hook does).
	u := mustURL("http://api.example.com/")
	wantCode(t, CheckURL(u, Policy{}), CodeInsecureScheme)
}

func TestRedirectDropsCredentials(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]string{}
	g, _, _ := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Host] = r.Header.Get("X-Api-Key")
		mu.Unlock()
		if r.Host == "api.example.com" {
			http.Redirect(w, r, "http://other.example.org/landing", http.StatusFound)
			return
		}
		okHandler(w, r)
	}))
	req, _ := http.NewRequest(http.MethodGet, "http://api.example.com/start", nil)
	req.Header.Set("X-Api-Key", "secret-value")
	p := Policy{AllowHTTP: true, CredentialOrigin: Origin(req.URL), CredentialHeaders: []string{"X-Api-Key"}}
	r, err := g.Do(context.Background(), req, p)
	if err != nil || r.Status != 200 {
		t.Fatalf("status %d, err %v", r.Status, err)
	}
	if seen["api.example.com"] != "secret-value" {
		t.Fatalf("the connection's own host did not get the credential")
	}
	if v, ok := seen["other.example.org"]; !ok || v != "" {
		t.Fatalf("redirect target got credential %q (reached %v)", v, ok)
	}
}

func TestTooManyRedirects(t *testing.T) {
	g, _, _ := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/again", http.StatusFound)
	}))
	_, err := get(t, g, "http://api.example.com/", Policy{AllowHTTP: true})
	wantCode(t, err, CodeTooManyRedirects)
}

func TestAllowlist(t *testing.T) {
	g, _, nw := setup(t, okHandler)
	p := Policy{AllowHTTP: true, AllowHosts: []string{"*.example.org"}}
	_, err := get(t, g, "http://api.example.com/", p)
	wantCode(t, err, CodeHostNotAllowed)
	if len(nw.Dialed()) != 0 {
		t.Fatal("dialled a host not on the list")
	}
	if _, err := get(t, g, "http://other.example.org/", p); err != nil {
		t.Fatalf("wildcard entry: %v", err)
	}
	p.AlsoAllow = []string{"api.example.com"}
	if _, err := get(t, g, "http://api.example.com/", p); err != nil {
		t.Fatalf("the connection's own host: %v", err)
	}

	// A redirect off the list is refused.
	g2, _, _ := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "api.example.com" {
			http.Redirect(w, r, "http://other.example.org/", http.StatusFound)
			return
		}
		okHandler(w, r)
	}))
	_, err = get(t, g2, "http://api.example.com/", Policy{AllowHTTP: true, AllowHosts: []string{"api.example.com"}})
	wantCode(t, err, CodeHostNotAllowed)
}

func TestHostAllowedAndValid(t *testing.T) {
	list := []string{"api.example.com", "*.shop.example"}
	cases := map[string]bool{"api.example.com": true, "API.example.com.": true, "x.api.example.com": false,
		"eu.shop.example": true, "a.b.shop.example": true, "shop.example": false, "evilshop.example": false}
	for h, want := range cases {
		if HostAllowed(h, list) != want {
			t.Errorf("HostAllowed(%s) = %v", h, !want)
		}
	}
	for _, e := range []string{"api.example.com", "*.example.com", "xn--bcher-kva.example"} {
		if !ValidAllowHost(e) {
			t.Errorf("%s refused", e)
		}
	}
	for _, e := range []string{"", "localhost", "*", "a..b", "-a.com", "a_b.com", "https://a.com", "a.com/x"} {
		if ValidAllowHost(e) {
			t.Errorf("%s accepted", e)
		}
	}
}

func TestHTTPSOnly(t *testing.T) {
	g, _, nw := setup(t, okHandler)
	for _, u := range []string{"http://api.example.com/", "ftp://api.example.com/", "file:///etc/passwd", "gopher://api.example.com/"} {
		_, err := get(t, g, u, Policy{})
		wantCode(t, err, CodeInsecureScheme)
	}
	if len(nw.Dialed()) != 0 {
		t.Fatal("dialled an insecure URL")
	}
	_, err := get(t, g, "https://user:pw@api.example.com/", Policy{})
	wantCode(t, err, CodeInvalidURL)
}

func TestHTTPSWithHostName(t *testing.T) {
	srv := httptest.NewTLSServer(okHandler)
	defer srv.Close()
	local := strings.TrimPrefix(srv.URL, "https://")
	nw := &fakeNet{routes: map[string]string{"93.184.216.34": local}}
	// httptest's certificate is for example.com: the TLS check uses the URL's
	// name, not the dialled address.
	tlsCfg := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	g := &Guard{Resolver: &fakeDNS{table: map[string][]string{"example.com": {"93.184.216.34"}, "wrong.example.net": {"93.184.216.34"}}}, Dial: nw.Dial, TLS: tlsCfg}
	r, err := get(t, g, "https://example.com/", Policy{})
	if err != nil || r.Status != 200 {
		t.Fatalf("status %d, err %v", r.Status, err)
	}
	if m, _ := r.Body.(map[string]any); m["ok"] != true {
		t.Fatalf("body %v", r.Body)
	}
	// A name the certificate doesn't cover fails TLS.
	g.TLS = &tls.Config{RootCAs: tlsCfg.RootCAs}
	if _, err := get(t, g, "https://wrong.example.net/", Policy{}); err == nil {
		t.Fatal("certificate for another name accepted")
	}
}

func TestOversizeResponse(t *testing.T) {
	const max = 1024
	g, _, _ := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := max
		if r.URL.Path == "/big" {
			n = max + 1
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(strings.Repeat("a", n)))
	}))
	p := Policy{AllowHTTP: true, MaxBytes: max}
	if r, err := get(t, g, "http://api.example.com/exact", p); err != nil || len(r.Body.(string)) != max {
		t.Fatalf("exactly the cap: %v", err)
	}
	_, err := get(t, g, "http://api.example.com/big", p)
	wantCode(t, err, CodeResponseTooLarge)
	if Retriable(err) {
		t.Fatal("an oversize answer is retriable")
	}
	if (Policy{MaxBytes: 50 << 20}).maxBytes() != MaxBytes {
		t.Fatal("the cap is not bounded by MaxBytes")
	}
}

func TestTimeouts(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	g, _, _ := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow-body" {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("start"))
			w.(http.Flusher).Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	for _, path := range []string{"/slow-headers", "/slow-body"} {
		start := time.Now()
		_, err := get(t, g, "http://api.example.com"+path, Policy{AllowHTTP: true, Timeout: 150 * time.Millisecond})
		wantCode(t, err, CodeTimeout)
		if !Retriable(err) {
			t.Fatal("a timeout is not retriable")
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("%s took %s", path, d)
		}
	}
	if (Policy{Timeout: time.Hour}).timeout() != MaxTimeout {
		t.Fatal("the timeout is not bounded by MaxTimeout")
	}
}

func TestBodies(t *testing.T) {
	g, _, _ := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json":
			okHandler(w, r)
		case "/text":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("hello"))
		case "/badjson":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{nope"))
		case "/binary":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte{0xff, 0xfe, 0x00})
		case "/empty":
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	p := Policy{AllowHTTP: true}
	r, err := get(t, g, "http://api.example.com/json", p)
	if err != nil {
		t.Fatal(err)
	}
	if id := r.Body.(map[string]any)["id"]; fmt.Sprint(id) != "9007199254740993" {
		t.Fatalf("large number changed: %v", id)
	}
	if r, _ := get(t, g, "http://api.example.com/text", p); r.Body != "hello" {
		t.Fatalf("text body %v", r.Body)
	}
	if r, err := get(t, g, "http://api.example.com/empty", p); err != nil || r.Body != nil || r.Status != 204 {
		t.Fatalf("empty: %v %v", r, err)
	}
	for _, path := range []string{"/badjson", "/binary"} {
		_, err := get(t, g, "http://api.example.com"+path, p)
		wantCode(t, err, CodeResponseNotText)
	}
}

func TestCheck(t *testing.T) {
	dns := &fakeDNS{table: map[string][]string{"api.example.com": {"93.184.216.34"}, "lan.example.com": {"192.168.0.2"}}}
	g := &Guard{Resolver: dns}
	if err := g.Check(context.Background(), "https://api.example.com/v2", Policy{}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, g.Check(context.Background(), "https://lan.example.com/", Policy{}), CodeBlockedAddress)
	wantCode(t, g.Check(context.Background(), "https://nowhere.example.com/", Policy{}), CodeDNS)
	wantCode(t, g.Check(context.Background(), "http://api.example.com/", Policy{}), CodeInsecureScheme)
	wantCode(t, g.Check(context.Background(), "https://localhost:8443/", Policy{}), CodeBlockedAddress)
	if !Retriable(&Error{Code: CodeDNS}) || Retriable(errors.New("x")) {
		t.Fatal("Retriable")
	}
}

func mustURL(s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		panic(err)
	}
	return u
}
