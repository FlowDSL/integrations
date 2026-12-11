package egress

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStoreURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://Shop.Example.com/":     "https://shop.example.com",
		" https://example.com/store/ ":  "https://example.com/store",
		"https://example.com:443":       "https://example.com",
		"https://my-shop.myshopify.com": "https://my-shop.myshopify.com",
	} {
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

func TestRedirectsReportedNotFollowed(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data?token=x", http.StatusFound)
	}))
	defer srv.Close()
	c := HTTPClient(true, 0)
	c.Transport.(*http.Transport).TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	resp, err := c.Get(srv.URL)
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
	rec := httptest.NewRecorder()
	rec.WriteString(strings.Repeat("x", 11))
	if _, err := ReadBody(rec.Result(), 10); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
	rec = httptest.NewRecorder()
	rec.WriteString("ok")
	if b, err := ReadBody(rec.Result(), 10); err != nil || string(b) != "ok" {
		t.Errorf("got %q %v", b, err)
	}
}
