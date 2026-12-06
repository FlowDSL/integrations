// Package oauth connects a person's account with the OAuth 2.0 authorization
// code flow and PKCE (RFC 6749, RFC 7636), then keeps the tokens fresh.
//
// It is provider-neutral and has no host assumptions: a Config holds the
// endpoint, the client id and how the client authenticates (ClientAuth), and
// presets (Microsoft, Google) only fill in endpoints and scope tables. Any
// component can use it: a web app's connect flow, a phone app's backend, a
// CLI, a test harness.
//
// The host owns storage and sessions. This package never stores a token, a
// verifier or a state; it hands them back to the caller.
//
// A connect flow:
//
//	verifier, _ := oauth.NewVerifier()
//	state, _ := oauth.NewState()
//	// keep verifier and state in the person's session, then redirect to:
//	url := cfg.AuthCodeURL(state, oauth.Challenge(verifier), scopes, oauth.Param("prompt", "select_account"))
//	// on the callback, check state, then:
//	tok, err := cfg.Exchange(ctx, code, verifier)
//	// later, before a run:
//	tok, err = cfg.Refresh(ctx, tok.RefreshToken, nil)
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/flowdsl/integrations/connect"
)

// Endpoint is a provider's authorization and token URLs.
type Endpoint struct {
	AuthURL  string
	TokenURL string
}

// Config is one registered OAuth client.
type Config struct {
	ClientID    string
	Endpoint    Endpoint
	RedirectURL string
	// Auth authenticates the client at the token endpoint: ClientSecret,
	// Certificate, or the caller's own ClientAuth. Nil means a public client
	// (PKCE only).
	Auth ClientAuth
	// HTTPClient defaults to a client with a 30 s timeout.
	HTTPClient *http.Client
	// Now defaults to time.Now.
	Now func() time.Time
}

// Token is what the token endpoint returned. RefreshToken and AccessToken
// are secrets: never log them or put them in a packet.
type Token struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	ExpiresAt    time.Time
	// Scopes the provider actually granted (may be fewer than asked for).
	Scopes []string
	// IDToken is returned as-is and not verified here. Use the provider's
	// user endpoint (e.g. Graph /me) for the account's address instead of
	// trusting unverified claims.
	IDToken string
}

// Expired reports whether the access token expires within skew of now.
func (t Token) Expired(now time.Time, skew time.Duration) bool {
	return t.AccessToken == "" || (!t.ExpiresAt.IsZero() && !now.Add(skew).Before(t.ExpiresAt))
}

// Has reports whether the token was granted scope (case-insensitive).
func (t Token) Has(scope string) bool {
	for _, s := range t.Scopes {
		if strings.EqualFold(s, scope) {
			return true
		}
	}
	return false
}

// AuthOption adds a parameter to the authorization URL.
type AuthOption func(url.Values)

// Param sets any authorization URL parameter, e.g. Param("prompt", "select_account"),
// Param("login_hint", addr), Param("access_type", "offline").
func Param(key, value string) AuthOption { return func(v url.Values) { v.Set(key, value) } }

// NewVerifier returns a PKCE code verifier: 43 characters of URL-safe
// randomness (32 bytes), as RFC 7636 recommends.
func NewVerifier() (string, error) { return random(32) }

// NewState returns an unguessable state value. The host binds it to the
// person's session and checks it on the callback (CSRF protection).
func NewState() (string, error) { return random(24) }

func random(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("oauth: random: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Challenge is the S256 PKCE challenge for a verifier.
func Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// AuthCodeURL is where to send the person to sign in and consent.
func (c *Config) AuthCodeURL(state, challenge string, scopes []string, opts ...AuthOption) string {
	v := url.Values{
		"client_id":             {c.ClientID},
		"response_type":         {"code"},
		"redirect_uri":          {c.RedirectURL},
		"scope":                 {strings.Join(scopes, " ")},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	for _, o := range opts {
		o(v)
	}
	sep := "?"
	if strings.Contains(c.Endpoint.AuthURL, "?") {
		sep = "&"
	}
	return c.Endpoint.AuthURL + sep + strings.ReplaceAll(v.Encode(), "+", "%20")
}

// Exchange trades the callback's code for tokens.
func (c *Config) Exchange(ctx context.Context, code, verifier string) (Token, error) {
	if code == "" || verifier == "" {
		return Token{}, errors.New("oauth: code and verifier are required")
	}
	return c.token(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {c.RedirectURL},
	}, "")
}

// Refresh gets a new access token. scopes may be nil to keep the granted
// ones. Providers that rotate refresh tokens (Microsoft) return a new one,
// which replaces the old in the result; if the response has none, the old
// refresh token is kept.
func (c *Config) Refresh(ctx context.Context, refreshToken string, scopes []string) (Token, error) {
	if refreshToken == "" {
		return Token{}, fmt.Errorf("oauth: %w: no refresh token", connect.ErrNeedsReconnect)
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}
	if len(scopes) > 0 {
		form.Set("scope", strings.Join(scopes, " "))
	}
	return c.token(ctx, form, refreshToken)
}

func (c *Config) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Config) token(ctx context.Context, form url.Values, oldRefresh string) (Token, error) {
	form.Set("client_id", c.ClientID)
	if c.Auth != nil {
		if err := c.Auth.Apply(form, c.Endpoint.TokenURL, c.now()); err != nil {
			return Token{}, fmt.Errorf("oauth: client authentication: %w", err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Token{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	hc := c.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return Token{}, fmt.Errorf("oauth: token request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Token{}, fmt.Errorf("oauth: read token response: %w", err)
	}
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt != "application/json" && resp.StatusCode < 400 {
		return Token{}, fmt.Errorf("oauth: token endpoint answered %q, not JSON", mt)
	}
	var body struct {
		AccessToken      string          `json:"access_token"`
		RefreshToken     string          `json:"refresh_token"`
		TokenType        string          `json:"token_type"`
		ExpiresIn        json.RawMessage `json:"expires_in"`
		Scope            string          `json:"scope"`
		IDToken          string          `json:"id_token"`
		Error            string          `json:"error"`
		ErrorDescription string          `json:"error_description"`
		ErrorCodes       []int           `json:"error_codes"`
		Suberror         string          `json:"suberror"`
	}
	_ = json.Unmarshal(raw, &body)
	if resp.StatusCode >= 400 || body.Error != "" {
		return Token{}, &Error{Status: resp.StatusCode, Code: body.Error, Description: body.ErrorDescription, ProviderCodes: body.ErrorCodes, Suberror: body.Suberror}
	}
	if body.AccessToken == "" {
		return Token{}, errors.New("oauth: token response has no access_token")
	}
	t := Token{
		AccessToken:  body.AccessToken,
		RefreshToken: body.RefreshToken,
		TokenType:    body.TokenType,
		IDToken:      body.IDToken,
		Scopes:       strings.Fields(body.Scope),
	}
	if t.RefreshToken == "" {
		t.RefreshToken = oldRefresh
	}
	// expires_in is a number, but some providers send it as a string.
	var secs json.Number
	if err := json.Unmarshal(body.ExpiresIn, &secs); err != nil {
		var s string
		if json.Unmarshal(body.ExpiresIn, &s) == nil {
			secs = json.Number(s)
		}
	}
	if n, err := secs.Int64(); err == nil && n > 0 {
		t.ExpiresAt = c.now().Add(time.Duration(n) * time.Second)
	}
	return t, nil
}

// ErrConsentRequired means the account can't consent by itself: the
// organisation requires an administrator's approval (Microsoft
// "admin_consent_required" / AADSTS65001 / 90094), or the person must sign
// in again interactively. Hosts show the admin-request path for it.
var ErrConsentRequired = errors.New("oauth: consent required")

// Error is an OAuth error response from the token endpoint.
type Error struct {
	Status        int
	Code          string // e.g. invalid_grant
	Description   string
	ProviderCodes []int // Microsoft error_codes (AADSTS numbers)
	Suberror      string
}

func (e *Error) Error() string {
	d := e.Description
	if i := strings.IndexAny(d, "\r\n"); i >= 0 {
		d = d[:i] // Microsoft appends trace and correlation ids on new lines
	}
	return fmt.Sprintf("oauth: %d %s: %s", e.Status, e.Code, d)
}

// Unwrap lets callers use errors.Is with connect.ErrNeedsReconnect (the
// refresh token is revoked, expired or for a changed password) and
// ErrConsentRequired (an admin or the person has to act).
func (e *Error) Unwrap() error {
	for _, c := range e.ProviderCodes {
		if c == 65001 || c == 90094 || c == 90095 {
			return ErrConsentRequired
		}
	}
	switch e.Code {
	case "consent_required", "interaction_required", "admin_consent_required":
		return ErrConsentRequired
	case "invalid_grant":
		return connect.ErrNeedsReconnect
	}
	return nil
}

// Temporary reports whether trying again later may succeed.
func (e *Error) Temporary() bool {
	return e.Code == "temporarily_unavailable" || e.Code == "server_error" || e.Status == http.StatusTooManyRequests || e.Status >= 500
}
