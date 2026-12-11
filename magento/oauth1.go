package magento

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// authorization returns the Authorization header for a request: OAuth 1.0a
// (RFC 5849) signed with HMAC-SHA256 by the Integration's consumer secret
// and access token secret, which is what Adobe documents for Integration
// tokens (developer.adobe.com/commerce/webapi/get-started/authentication/
// gs-authentication-oauth, read 2026-12-11). An account with no consumer
// key is sent as a Bearer token: stores that switched on "Allow OAuth
// Access Tokens to be used as standalone Bearer tokens" accept that.
func (c *Client) authorization(method string, u *url.URL) string {
	if c.acct.ConsumerKey == "" {
		return "Bearer " + c.acct.AccessToken
	}
	oauth := map[string]string{
		"oauth_consumer_key":     c.acct.ConsumerKey,
		"oauth_token":            c.acct.AccessToken,
		"oauth_signature_method": "HMAC-SHA256",
		"oauth_timestamp":        strconv.FormatInt(c.now().Unix(), 10),
		"oauth_nonce":            c.nonce(),
		"oauth_version":          "1.0",
	}
	oauth["oauth_signature"] = Sign(method, u, oauth, c.acct.ConsumerSecret, c.acct.TokenSecret)
	keys := make([]string, 0, len(oauth))
	for k := range oauth {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + `="` + percent(oauth[k]) + `"`
	}
	return "OAuth " + strings.Join(parts, ",")
}

// Sign returns the HMAC-SHA256 signature of a request (RFC 5849 §3.4):
// the signature base string of the method, the base URI and every query
// and oauth_* parameter, keyed by consumerSecret&tokenSecret.
func Sign(method string, u *url.URL, oauth map[string]string, consumerSecret, tokenSecret string) string {
	mac := hmac.New(sha256.New, []byte(percent(consumerSecret)+"&"+percent(tokenSecret)))
	mac.Write([]byte(BaseString(method, u, oauth)))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// BaseString is the RFC 5849 §3.4.1 signature base string. oauth must not
// hold oauth_signature.
func BaseString(method string, u *url.URL, oauth map[string]string) string {
	type pair struct{ k, v string }
	var ps []pair
	for k, vs := range u.Query() {
		for _, v := range vs {
			ps = append(ps, pair{percent(k), percent(v)})
		}
	}
	for k, v := range oauth {
		if k != "oauth_signature" {
			ps = append(ps, pair{percent(k), percent(v)})
		}
	}
	sort.Slice(ps, func(i, j int) bool {
		if ps[i].k != ps[j].k {
			return ps[i].k < ps[j].k
		}
		return ps[i].v < ps[j].v
	})
	norm := make([]string, len(ps))
	for i, p := range ps {
		norm[i] = p.k + "=" + p.v
	}
	return strings.ToUpper(method) + "&" + percent(baseURI(u)) + "&" + percent(strings.Join(norm, "&"))
}

// baseURI is scheme://host[:port]/path, lower-case scheme and host, the
// default port left out (RFC 5849 §3.4.1.2).
func baseURI(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if p := u.Port(); p != "" && !(scheme == "https" && p == "443") && !(scheme == "http" && p == "80") {
		host += ":" + p
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	return scheme + "://" + host + path
}

// percent is RFC 3986 percent-encoding as RFC 5849 §3.6 requires: every
// byte except ALPHA, DIGIT, "-", ".", "_" and "~", upper-case hex.
func percent(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if 'A' <= ch && ch <= 'Z' || 'a' <= ch && ch <= 'z' || '0' <= ch && ch <= '9' || ch == '-' || ch == '.' || ch == '_' || ch == '~' {
			b.WriteByte(ch)
			continue
		}
		b.WriteByte('%')
		b.WriteByte("0123456789ABCDEF"[ch>>4])
		b.WriteByte("0123456789ABCDEF"[ch&15])
	}
	return b.String()
}

func randomNonce() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
