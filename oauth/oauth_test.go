package oauth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
)

var (
	now = time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	ctx = context.Background()
)

// tokenServer answers like a token endpoint and hands each form to check.
func tokenServer(t *testing.T, check func(url.Values), status int, resp map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			t.Errorf("token request: %s %s", r.Method, r.Header.Get("Content-Type"))
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if check != nil {
			check(r.PostForm)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func cfg(srv *httptest.Server, auth ClientAuth) *Config {
	return &Config{
		ClientID:    "client-123",
		Endpoint:    Endpoint{AuthURL: "https://login.example/authorize", TokenURL: srv.URL + "/token"},
		RedirectURL: "https://coded.ai/api/connect/microsoft/callback",
		Auth:        auth,
		Now:         func() time.Time { return now },
	}
}

func TestChallengeMatchesRFC7636Example(t *testing.T) {
	// RFC 7636 Appendix B
	if got := Challenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"); got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Fatalf("Challenge = %s", got)
	}
}

func TestVerifierAndStateAreLongAndUnique(t *testing.T) {
	v1, _ := NewVerifier()
	v2, _ := NewVerifier()
	s, _ := NewState()
	if len(v1) < 43 || len(v1) > 128 || v1 == v2 || len(s) < 32 {
		t.Fatalf("verifier %q (%d) %q state %q", v1, len(v1), v2, s)
	}
}

func TestAuthCodeURL(t *testing.T) {
	c := &Config{ClientID: "client-123", Endpoint: Microsoft("common"), RedirectURL: "https://coded.ai/cb"}
	u, err := url.Parse(c.AuthCodeURL("st", "ch", []string{"openid", "Mail.Read"}, Param("prompt", "select_account")))
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "login.microsoftonline.com" || u.Path != "/common/oauth2/v2.0/authorize" {
		t.Errorf("url %s", u)
	}
	q := u.Query()
	for k, want := range map[string]string{"client_id": "client-123", "response_type": "code", "redirect_uri": "https://coded.ai/cb", "scope": "openid Mail.Read", "state": "st", "code_challenge": "ch", "code_challenge_method": "S256", "prompt": "select_account"} {
		if q.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, q.Get(k), want)
		}
	}
	if strings.Contains(u.RawQuery, "+") {
		t.Errorf("spaces must be %%20: %s", u.RawQuery)
	}
}

func TestExchangeWithSecret(t *testing.T) {
	srv := tokenServer(t, func(f url.Values) {
		for k, want := range map[string]string{"grant_type": "authorization_code", "code": "the-code", "code_verifier": "the-verifier", "redirect_uri": "https://coded.ai/api/connect/microsoft/callback", "client_id": "client-123", "client_secret": "s3cret"} {
			if f.Get(k) != want {
				t.Errorf("form %s = %q, want %q", k, f.Get(k), want)
			}
		}
	}, 200, map[string]any{"access_token": "at", "refresh_token": "rt", "token_type": "Bearer", "expires_in": 3600, "scope": "Mail.Read openid"})
	tok, err := cfg(srv, ClientSecret("s3cret")).Exchange(ctx, "the-code", "the-verifier")
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "at" || tok.RefreshToken != "rt" || !tok.ExpiresAt.Equal(now.Add(time.Hour)) || !tok.Has("mail.read") {
		t.Fatalf("token %+v", tok)
	}
	if tok.Expired(now, time.Minute) || !tok.Expired(now.Add(59*time.Minute+30*time.Second), time.Minute) {
		t.Error("Expired wrong around the skew")
	}
}

func TestRefreshRotatesOrKeepsTheRefreshToken(t *testing.T) {
	rotated := tokenServer(t, func(f url.Values) {
		if f.Get("grant_type") != "refresh_token" || f.Get("refresh_token") != "old" || f.Get("scope") != "" {
			t.Errorf("refresh form %v", f)
		}
	}, 200, map[string]any{"access_token": "at2", "refresh_token": "new", "expires_in": "3599"})
	tok, err := cfg(rotated, nil).Refresh(ctx, "old", nil)
	if err != nil || tok.RefreshToken != "new" || tok.ExpiresAt.IsZero() {
		t.Fatalf("rotated: %+v %v", tok, err)
	}
	kept := tokenServer(t, nil, 200, map[string]any{"access_token": "at3", "expires_in": 3600})
	if tok, err := cfg(kept, nil).Refresh(ctx, "old", nil); err != nil || tok.RefreshToken != "old" {
		t.Fatalf("kept: %+v %v", tok, err)
	}
	if _, err := cfg(kept, nil).Refresh(ctx, "", nil); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("empty refresh token: %v", err)
	}
}

func selfSigned(t *testing.T) (*rsa.PrivateKey, []byte, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "coded.ai"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	p8, _ := x509.MarshalPKCS8PrivateKey(key)
	return key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p8})
}

func TestCertificateAssertionIsSignedForTheTokenEndpoint(t *testing.T) {
	_, certPEM, keyPEM := selfSigned(t)
	cert, err := LoadCertificate(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	if len(cert.Thumbprint()) != 40 {
		t.Errorf("thumbprint %q", cert.Thumbprint())
	}
	var tokenURL string
	srv := tokenServer(t, func(f url.Values) {
		if f.Get("client_secret") != "" {
			t.Error("client_secret sent with a certificate")
		}
		if f.Get("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" {
			t.Errorf("assertion type %q", f.Get("client_assertion_type"))
		}
		parts := strings.Split(f.Get("client_assertion"), ".")
		if len(parts) != 3 {
			t.Fatalf("assertion is not a JWT")
		}
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(cert.Cert.PublicKey.(*rsa.PublicKey), crypto.SHA256, digest[:], sig); err != nil {
			t.Errorf("signature does not verify with the certificate: %v", err)
		}
		var h map[string]string
		var c map[string]any
		hb, _ := base64.RawURLEncoding.DecodeString(parts[0])
		cb, _ := base64.RawURLEncoding.DecodeString(parts[1])
		_ = json.Unmarshal(hb, &h)
		_ = json.Unmarshal(cb, &c)
		s256 := sha256.Sum256(cert.Cert.Raw)
		if h["alg"] != "RS256" || h["x5t#S256"] != base64.RawURLEncoding.EncodeToString(s256[:]) || h["x5t"] == "" {
			t.Errorf("header %v", h)
		}
		if c["aud"] != tokenURL || c["iss"] != "client-123" || c["sub"] != "client-123" || c["jti"] == "" {
			t.Errorf("claims %v", c)
		}
		if exp, nbf := c["exp"].(float64), c["nbf"].(float64); exp-nbf != 300 || nbf != float64(now.Unix()) {
			t.Errorf("lifetime nbf=%v exp=%v", nbf, exp)
		}
	}, 200, map[string]any{"access_token": "at", "refresh_token": "rt", "expires_in": 3600})
	c := cfg(srv, cert)
	tokenURL = c.Endpoint.TokenURL
	if _, err := c.Exchange(ctx, "code", "verifier"); err != nil {
		t.Fatal(err)
	}
}

func TestLoadCertificateRejectsAKeyThatDoesNotMatch(t *testing.T) {
	_, certPEM, _ := selfSigned(t)
	_, _, otherKey := selfSigned(t)
	if _, err := LoadCertificate(certPEM, otherKey); err == nil {
		t.Fatal("accepted a key that does not belong to the certificate")
	}
}

func TestTokenErrorsMapToHostOutcomes(t *testing.T) {
	cases := []struct {
		resp      map[string]any
		status    int
		reconnect bool
		consent   bool
		temporary bool
	}{
		{map[string]any{"error": "invalid_grant", "error_description": "AADSTS70008: The refresh token has expired.\r\nTrace ID: abc", "error_codes": []int{70008}}, 400, true, false, false},
		{map[string]any{"error": "invalid_grant", "error_description": "AADSTS65001: The user or administrator has not consented.", "error_codes": []int{65001}}, 400, false, true, false},
		{map[string]any{"error": "interaction_required", "suberror": "consent_required"}, 400, false, true, false},
		{map[string]any{"error": "temporarily_unavailable"}, 503, false, false, true},
	}
	for _, c := range cases {
		srv := tokenServer(t, nil, c.status, c.resp)
		_, err := cfg(srv, nil).Refresh(ctx, "rt-secret", nil)
		var oe *Error
		if !errors.As(err, &oe) {
			t.Fatalf("%v: not an *Error: %v", c.resp["error"], err)
		}
		if errors.Is(err, connect.ErrNeedsReconnect) != c.reconnect || errors.Is(err, ErrConsentRequired) != c.consent || oe.Temporary() != c.temporary {
			t.Errorf("%v: reconnect=%v consent=%v temporary=%v", c.resp, errors.Is(err, connect.ErrNeedsReconnect), errors.Is(err, ErrConsentRequired), oe.Temporary())
		}
		if strings.Contains(err.Error(), "Trace ID") || strings.Contains(err.Error(), "rt-secret") {
			t.Errorf("error text leaks: %v", err)
		}
	}
}

func TestNonJSONTokenResponseIsRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>sign in</html>"))
	}))
	defer srv.Close()
	if _, err := cfg(srv, nil).Exchange(ctx, "c", "v"); err == nil {
		t.Fatal("accepted an HTML response")
	}
}

// Every node manifest on an account connected by OAuth (mail-account,
// calendar-account) has scopes in every OAuth provider's table, so a new node
// can't ship without deciding what access it needs. Shop accounts are not
// OAuth: their access is a key or app the owner makes.
func TestScopeTablesCoverEveryManifest(t *testing.T) {
	files, _ := filepath.Glob("../nodes/*.flowdsl-node.json")
	if len(files) == 0 {
		t.Fatal("no manifests")
	}
	var ids []string // OAuth nodes; each provider covers the kinds it signs in for
	for _, f := range files {
		var m struct {
			ID             string `json:"id"`
			SettingsSchema struct {
				Properties struct {
					Account struct {
						Kind string `json:"x-profile-kind"`
					} `json:"account"`
				} `json:"properties"`
			} `json:"settingsSchema"`
		}
		raw, _ := os.ReadFile(f)
		_ = json.Unmarshal(raw, &m)
		// A chat-account node needs no OAuth scopes.
		if connect.OAuthKind(connect.NodeNeeds[m.ID].Kind) {
			ids = append(ids, m.ID)
		}
	}
	for _, p := range []string{connect.Microsoft365, connect.Google, connect.Xero} {
		tbl, ok := Scopes(p)
		if !ok {
			t.Fatalf("no table for %s", p)
		}
		var mine []string
		for _, id := range ids {
			if connect.Providers[p].SignsInFor(connect.NodeNeeds[id].Kind) {
				mine = append(mine, id)
			}
		}
		if _, missing := tbl.For(mine...); len(missing) > 0 {
			t.Errorf("%s: no scopes for %v", p, missing)
		}
		own := 0 // chat nodes that only this provider runs (teams-send)
		for id, ps := range connect.NodeProviders {
			if len(ps) == 1 && ps[0] == p && len(tbl.Nodes[id]) > 0 {
				own++
			}
		}
		if len(tbl.Nodes) != len(mine)+own {
			t.Errorf("%s: %d entries for %d manifests", p, len(tbl.Nodes), len(mine)+own)
		}
	}
	if _, ok := Scopes(connect.IMAPSMTP); ok {
		t.Error("imap-smtp has no OAuth scopes")
	}
}

func TestScopesAreTheLeastTheNodesNeed(t *testing.T) {
	alertOnly, _ := MicrosoftGraph.For("flowdsl/mail-new")
	if !slices.Contains(alertOnly, "Mail.Read") || slices.Contains(alertOnly, "Mail.ReadWrite") || slices.Contains(alertOnly, "Mail.Send") {
		t.Errorf("alert-only asks for %v", alertOnly)
	}
	sorter, _ := MicrosoftGraph.For("flowdsl/mail-new", "flowdsl/mail-label", "flowdsl/calendar-freebusy", "flowdsl/calendar-create-event")
	if slices.Contains(sorter, "Mail.Read") || !slices.Contains(sorter, "Mail.ReadWrite") || slices.Contains(sorter, "Calendars.ReadBasic") || slices.Contains(sorter, "Mail.Send") {
		t.Errorf("sorter asks for %v (implied scopes must be dropped, no send)", sorter)
	}
	if !slices.Contains(sorter, "offline_access") {
		t.Errorf("no refresh token scope: %v", sorter)
	}
}

func TestGmailModifyCoversDraftsAndReading(t *testing.T) {
	const modify = "https://www.googleapis.com/auth/gmail.modify"
	sortAndDraft, _ := GoogleWorkspace.For("flowdsl/mail-new", "flowdsl/mail-label", "flowdsl/mail-move", "flowdsl/mail-draft")
	var gmail []string
	for _, s := range sortAndDraft {
		if strings.Contains(s, "/auth/gmail.") {
			gmail = append(gmail, s)
		}
	}
	if len(gmail) != 1 || gmail[0] != modify {
		t.Errorf("label, move and draft ask for %v, want only gmail.modify", gmail)
	}
	draftOnly, _ := GoogleWorkspace.For("flowdsl/mail-new", "flowdsl/mail-draft")
	if slices.Contains(draftOnly, modify) {
		t.Errorf("a draft-only flow must not ask for gmail.modify: %v", draftOnly)
	}
}

// Reading events asks for its own read scope, never a write one, and the
// sorter's set (the four scopes under Google's review) does not change.
func TestReadingEventsAsksForReadScopesOnly(t *testing.T) {
	const events = "https://www.googleapis.com/auth/calendar.events"
	const eventsRead = "https://www.googleapis.com/auth/calendar.events.readonly"
	read, _ := GoogleWorkspace.For("flowdsl/calendar-list-events")
	if !slices.Contains(read, eventsRead) || slices.Contains(read, events) {
		t.Errorf("google list-events asks for %v", read)
	}
	sorter, _ := GoogleWorkspace.For("flowdsl/mail-new", "flowdsl/mail-label", "flowdsl/mail-move", "flowdsl/mail-draft", "flowdsl/calendar-freebusy")
	if strings.Join(sorter, " ") != "openid email https://www.googleapis.com/auth/gmail.modify https://www.googleapis.com/auth/calendar.freebusy" {
		t.Errorf("the sorter's Google scopes changed: %v", sorter)
	}
	readAndAdd, _ := GoogleWorkspace.For("flowdsl/calendar-list-events", "flowdsl/calendar-create-event")
	if slices.Contains(readAndAdd, eventsRead) || !slices.Contains(readAndAdd, events) {
		t.Errorf("calendar.events covers reading: %v", readAndAdd)
	}
	ms, _ := MicrosoftGraph.For("flowdsl/calendar-list-events")
	if !slices.Contains(ms, "Calendars.Read") || slices.Contains(ms, "Calendars.ReadWrite") || slices.Contains(ms, "Calendars.Read.Shared") {
		t.Errorf("microsoft list-events asks for %v", ms)
	}
}

func TestMicrosoftAdminConsentURL(t *testing.T) {
	u, _ := url.Parse(MicrosoftAdminConsentURL("contoso.com", "client-123", "https://coded.ai/cb", "st", []string{"openid", "offline_access", "Mail.ReadWrite"}))
	if u.Path != "/contoso.com/v2.0/adminconsent" {
		t.Errorf("path %s", u.Path)
	}
	if got := u.Query().Get("scope"); got != "https://graph.microsoft.com/Mail.ReadWrite" {
		t.Errorf("scope = %q", got)
	}
}

// Google Sheets asks for drive.file and nothing broader: never spreadsheets,
// drive or drive.readonly, which reach every file the person has.
func TestSheetsAskForDriveFileOnly(t *testing.T) {
	const driveFile = "https://www.googleapis.com/auth/drive.file"
	got, missing := GoogleWorkspace.For("flowdsl/sheets-read-rows", "flowdsl/sheets-append-row")
	if len(missing) != 0 || !slices.Equal(got, []string{"openid", "email", driveFile}) {
		t.Errorf("a Sheets connection asks for %v (missing %v)", got, missing)
	}
	for id, ss := range GoogleWorkspace.Nodes {
		for _, s := range ss {
			if strings.Contains(s, "/auth/spreadsheets") || strings.HasSuffix(s, "/auth/drive") || strings.HasSuffix(s, "/auth/drive.readonly") {
				t.Errorf("%s asks for %s", id, s)
			}
		}
	}
	if _, ok := MicrosoftGraph.Nodes["flowdsl/sheets-read-rows"]; ok {
		t.Error("Microsoft has no spreadsheet-account")
	}
}

// A scope marked NotOffered is only needed by capabilities the provider
// keeps pending, so a host that offers only what is not pending never asks
// for it.
func TestNotOfferedScopesBelongToPendingCapabilities(t *testing.T) {
	for _, p := range []string{connect.Microsoft365, connect.Google, connect.Xero} {
		tbl, _ := Scopes(p)
		info := connect.Providers[p]
		for scope, why := range tbl.NotOffered {
			if why == "" {
				t.Errorf("%s: %s has no reason", p, scope)
			}
			used := false
			for id, ss := range tbl.Nodes {
				if !slices.Contains(ss, scope) {
					continue
				}
				used = true
				n := connect.NodeNeeds[id]
				if !slices.Contains(info.Pending[n.Kind], n.Capability) {
					t.Errorf("%s: %s needs %s, marked not offered, but %s/%s is offered", p, id, scope, n.Kind, n.Capability)
				}
			}
			if !used {
				t.Errorf("%s: %s is marked not offered but no node needs it", p, scope)
			}
		}
	}
	if _, ok := GoogleWorkspace.NotOffered["https://www.googleapis.com/auth/drive.file"]; !ok {
		t.Error("drive.file must be marked not offered")
	}
}

// Xero asks for granular read-only scopes and offline_access, never a scope
// that can write, never the broad accounting.transactions, never a sign-in
// scope.
func TestXeroAsksForReadOnlyScopes(t *testing.T) {
	all, missing := XeroAccounting.For("flowdsl/accounting-invoices", "flowdsl/accounting-bills", "flowdsl/accounting-contact-find", "flowdsl/accounting-payments")
	if len(missing) != 0 || !slices.Equal(all, []string{"offline_access", "accounting.invoices.read", "accounting.contacts.read", "accounting.payments.read"}) {
		t.Errorf("all four steps ask for %v (missing %v)", all, missing)
	}
	bills, _ := XeroAccounting.For("flowdsl/accounting-bills")
	if !slices.Equal(bills, []string{"offline_access", "accounting.invoices.read"}) {
		t.Errorf("bills ask for %v", bills)
	}
	for id, ss := range XeroAccounting.Nodes {
		for _, s := range ss {
			if !strings.HasPrefix(s, "accounting.") || !strings.HasSuffix(s, ".read") || strings.HasPrefix(s, "accounting.transactions") {
				t.Errorf("%s asks for %s", id, s)
			}
		}
	}
	for _, s := range XeroAccounting.Base {
		if s != "offline_access" {
			t.Errorf("base scope %s", s)
		}
	}
	if len(XeroAccounting.Implies) != 0 {
		t.Error("no Xero scope implies another: there is no write scope")
	}
}
