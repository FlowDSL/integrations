package egress

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

// ErrNotHTTPS means an address was not https.
var ErrNotHTTPS = errors.New("egress: only https:// addresses are allowed")

// ErrTooLarge means an answer was larger than the limit given to ReadBody.
var ErrTooLarge = errors.New("egress: the answer is too large")

// RedirectError means the server answered with a redirect, which HTTPClient
// does not follow. Location is where it pointed, without a query string or
// user, for telling the owner which address to use instead.
type RedirectError struct {
	Status   int
	Location string
}

func (e *RedirectError) Error() string {
	return fmt.Sprintf("egress: the server redirected (%d) to %s; redirects are not followed", e.Status, e.Location)
}

// CheckRedirect turns a 3xx answer into a *RedirectError. Call it on every
// response from HTTPClient before reading it.
func CheckRedirect(resp *http.Response) error {
	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return nil
	}
	loc := resp.Header.Get("Location")
	if u, err := url.Parse(loc); err == nil {
		u.RawQuery, u.Fragment, u.User = "", "", nil
		loc = u.String()
	}
	return &RedirectError{Status: resp.StatusCode, Location: loc}
}

// ReadBody reads at most max bytes of the answer and closes it. A longer
// answer is ErrTooLarge.
func ReadBody(resp *http.Response, max int64) ([]byte, error) {
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, ErrTooLarge
	}
	return b, nil
}

// StoreURL checks an address an owner typed for a service at their own
// domain: https only, a DNS name (no IP address, no localhost or .local),
// the standard port, no user name, query or fragment. It returns it without
// a trailing slash. It does not resolve the name: HTTPClient checks the
// address it actually connects to.
func StoreURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("egress: not a web address: %q", raw)
	}
	if u.Scheme != "https" {
		return "", ErrNotHTTPS
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("egress: the address must not have a user name, ? or #")
	}
	if p := u.Port(); p != "" && p != "443" {
		return "", errors.New("egress: the address must use the standard HTTPS port")
	}
	host := strings.ToLower(u.Hostname())
	if _, err := netip.ParseAddr(host); err == nil {
		return "", errors.New("egress: use the shop's name (example.com), not an IP address")
	}
	if !hostname(host) {
		return "", fmt.Errorf("egress: not a host name: %q", host)
	}
	for _, s := range []string{".localhost", ".local", ".internal", ".home.arpa"} {
		if host == strings.TrimPrefix(s, ".") || strings.HasSuffix(host, s) {
			return "", ErrBlockedHost
		}
	}
	return "https://" + host + strings.TrimRight(u.EscapedPath(), "/"), nil
}

func hostname(h string) bool {
	if len(h) > 253 || !strings.Contains(h, ".") {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}
