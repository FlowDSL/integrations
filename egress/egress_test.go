package egress

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false, "100.100.1.1": false, "0.0.0.0": false, "::1": false, "fe80::1": false, "fd00::1": false, "::ffff:10.0.0.1": false,
		"64:ff9b::a00:1": false, "203.0.113.9": false,
		"192.88.99.1": false, "64:ff9b:1::1": false, "100::1": false, "2001::1": false, "2002:a00:1::1": false,
		"fec0::1": false, "fe80::1%eth0": false, "224.0.0.1": false, "169.254.169.254": false,
	} {
		if got := Public(netip.MustParseAddr(addr)); got != want {
			t.Errorf("Public(%s) = %v", addr, got)
		}
	}
}

// The dial guard refuses a loopback server, even over HTTPS with a trusted
// certificate.
func TestClientRefusesPrivateAddresses(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	pool := srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	_, err := Client(Options{RootCAs: pool}).Do(req)
	if !errors.Is(err, ErrBlockedHost) {
		t.Fatalf("got %v, want ErrBlockedHost", err)
	}
	resp, err := Client(Options{RootCAs: pool, AllowPrivateHosts: true}).Do(req)
	if err != nil {
		t.Fatalf("with AllowPrivateHosts: %v", err)
	}
	resp.Body.Close()
}

func TestClientRefusesPlainHTTPAndRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	if _, err := Client(Options{AllowPrivateHosts: true}).Do(req); !errors.Is(err, ErrNotHTTPS) {
		t.Errorf("http: %v", err)
	}
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data?token=x", http.StatusFound)
	}))
	defer tls.Close()
	pool := tls.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	req, _ = http.NewRequest(http.MethodGet, tls.URL, nil)
	resp, err := Client(Options{RootCAs: pool, AllowPrivateHosts: true}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var re *RedirectError
	if err := CheckRedirect(resp); !errors.As(err, &re) || re.Location != "http://169.254.169.254/latest/meta-data" {
		t.Errorf("redirect: %v", err)
	}
}

func TestReadBodyCaps(t *testing.T) {
	resp := &http.Response{Body: http.NoBody}
	if b, err := ReadBody(resp, 10); err != nil || len(b) != 0 {
		t.Error(err)
	}
	rec := httptest.NewRecorder()
	rec.WriteString(strings.Repeat("x", 11))
	if _, err := ReadBody(rec.Result(), 10); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

func TestStoreURL(t *testing.T) {
	ok := map[string]string{
		"https://Shop.Example.com/":     "https://shop.example.com",
		" https://example.com/store/ ":  "https://example.com/store",
		"https://example.com:443":       "https://example.com",
		"https://my-shop.myshopify.com": "https://my-shop.myshopify.com",
	}
	for in, want := range ok {
		if got, err := StoreURL(in); err != nil || got != want {
			t.Errorf("StoreURL(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"http://example.com", "example.com", "https://1.2.3.4", "https://[::1]", "https://localhost",
		"https://shop.local", "https://user:pw@example.com", "https://example.com/?a=1", "https://example.com:8443", "https://exa_mple.com", "ftp://example.com"} {
		if got, err := StoreURL(in); err == nil {
			t.Errorf("StoreURL(%q) = %q, want an error", in, got)
		}
	}
}

func TestServerHost(t *testing.T) {
	for in, want := range map[string]string{"SFTP.Example.com": "sftp.example.com", "sftp.example.com.": "sftp.example.com", "93.184.216.34": "93.184.216.34", "[2606:4700::1111]": "2606:4700::1111"} {
		if got, err := ServerHost(in); err != nil || got != want {
			t.Errorf("ServerHost(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"localhost", "a.localhost", "nas.local", "metadata.google.internal", "127.0.0.1", "10.0.0.5", "169.254.169.254", "100.100.100.200", "::1", "[fd00:ec2::254]", "fe80::1%en0", "::ffff:127.0.0.1"} {
		if _, err := ServerHost(in); !errors.Is(err, ErrBlockedHost) {
			t.Errorf("ServerHost(%q) = %v, want ErrBlockedHost", in, err)
		}
	}
	for _, in := range []string{"", "no_underscores.example.com", "bad host", "single"} {
		if _, err := ServerHost(in); err == nil {
			t.Errorf("ServerHost(%q) accepted", in)
		}
	}
}

func TestDialerRefusesPrivateAddresses(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	defer ln.Close()
	if _, err := Dialer(time.Second, false).Dial("tcp", ln.Addr().String()); !errors.Is(err, ErrBlockedHost) {
		t.Fatalf("dial loopback = %v, want ErrBlockedHost", err)
	}
	// The rebinding case: a host name, not an address, that resolves to a
	// private one. The check runs on the address dialled after DNS, so the
	// name passing any earlier check doesn't help.
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	if _, err := Dialer(time.Second, false).Dial("tcp", net.JoinHostPort("localhost", port)); !errors.Is(err, ErrBlockedHost) {
		t.Fatalf("dial a name that resolves to loopback = %v, want ErrBlockedHost", err)
	}
	c, err := Dialer(time.Second, true).Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("allowPrivate: %v", err)
	}
	c.Close()
}
