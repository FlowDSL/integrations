// Package xerotest is a fake Xero for tests and local development: Xero
// Identity (authorize, token with PKCE and rotating refresh tokens,
// revocation), the connections endpoint, and the three Accounting API lists
// the connector reads (Invoices, Contacts, Payments) with the subset of
// Xero's where expressions the connector writes.
//
// It is not Xero. It keeps what the connector relies on, from Xero's pages
// and Xero's own examples (ADR-038 in UseCoded/coded): access tokens of 30
// minutes, a refresh token replaced on every refresh with a 30-minute grace
// for the old one, one consent granting one or more organisations that share
// a token set, xero-tenant-id on every Accounting call, 401 with
// WWW-Authenticate insufficent_scope for a missing scope, 429 with
// Retry-After, pages of 100.
//
// Answers carry fields the connector must never read (line items,
// addresses, phone numbers, bank details, tax numbers, URLs), so tests can
// check they are dropped.
package xerotest

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Paths, as Xero serves them (the fake serves them all on one host).
const (
	AuthorizePath   = "/identity/connect/authorize"
	TokenPath       = "/connect/token"
	RevokePath      = "/connect/revocation"
	ConnectionsPath = "/connections"
	APIPath         = "/api.xro/2.0"
)

// Org is one organisation in the fake.
type Org struct {
	TenantID string
	Name     string
	// Type is ORGANISATION (default) or PRACTICEMANAGER.
	Type     string
	Invoices []Invoice
	Contacts []Contact
	Payments []Payment
}

// Invoice is a sales invoice (Type ACCREC) or a bill (ACCPAY). Dates are
// YYYY-MM-DD; amounts are decimal text.
type Invoice struct {
	ID, Number, Reference string
	Type, Status          string
	ContactID             string
	Date, DueOn           string
	Currency              string
	Total, AmountDue      string
	AmountPaid            string
	AmountCredited        string
}

// Contact is a contact.
type Contact struct {
	ID, Name, Email    string
	Status             string // ACTIVE (default) or ARCHIVED
	Customer, Supplier bool
}

// Payment is a payment on an invoice.
type Payment struct {
	ID         string
	Date       string
	Amount     string
	Type       string // ACCRECPAYMENT or ACCPAYPAYMENT
	Status     string // AUTHORISED (default) or DELETED
	InvoiceID  string
	Reconciled bool
}

// Fake is a running fake Xero.
type Fake struct {
	// URL is the fake's base URL; Client trusts it (TLS fakes).
	URL    string
	Client *http.Client

	ClientID, ClientSecret, RedirectURI string

	mu sync.Mutex
	// Now is the fake's clock.
	Now func() time.Time
	// Orgs are the organisations the person can pick, by tenant id.
	Orgs map[string]*Org
	// Grant lists the tenant ids the next consent connects. Empty: the
	// first organisation added.
	Grant []string
	// GrantScopes, when set, replaces the scopes the next consent grants
	// (fewer than asked, to test a missing scope).
	GrantScopes []string
	// Deny makes the next authorize answer access_denied.
	Deny bool
	// RateLimit makes the next n Accounting calls answer 429.
	RateLimit int
	// Requests records every Accounting API request (method and path?query).
	Requests []string
	// RefreshCount counts refresh grants served.
	RefreshCount int

	order    []string // tenant ids in the order added
	codes    map[string]*grant
	sets     map[string]*tokenSet // by refresh token (current and in grace)
	access   map[string]*tokenSet // by access token
	conns    []*conn
	revoked  int
	server   *httptest.Server
	cleanups []func()
}

type grant struct {
	challenge, redirect, clientID string
	scopes, tenants               []string
	authEvent                     string
	expires                       time.Time
}

type tokenSet struct {
	authEvent     string
	scopes        []string
	access        string
	accessExpires time.Time
	refresh       string
	// previous is the refresh token this one replaced, valid until graceEnds.
	previous  string
	graceEnds time.Time
	revoked   bool
}

type conn struct {
	id, tenant, authEvent string
	created, updated      time.Time
}

// AccessTTL and Grace are Xero's: 30 minutes each.
const (
	AccessTTL = 30 * time.Minute
	Grace     = 30 * time.Minute
)

// New starts a fake over TLS. Close it with Close.
func New(clientID, clientSecret, redirectURI string) *Fake {
	f := newFake(clientID, clientSecret, redirectURI)
	f.server = httptest.NewTLSServer(f.Handler())
	f.URL, f.Client = f.server.URL, f.server.Client()
	return f
}

// NewHandler returns a fake without a server, for a host that serves
// Handler itself (local development over plain HTTP); set URL.
func NewHandler(clientID, clientSecret, redirectURI string) *Fake {
	return newFake(clientID, clientSecret, redirectURI)
}

func newFake(clientID, clientSecret, redirectURI string) *Fake {
	return &Fake{
		ClientID: clientID, ClientSecret: clientSecret, RedirectURI: redirectURI,
		Now:   func() time.Time { return time.Now().UTC() },
		Orgs:  map[string]*Org{},
		codes: map[string]*grant{}, sets: map[string]*tokenSet{}, access: map[string]*tokenSet{},
	}
}

// Close stops the server.
func (f *Fake) Close() {
	if f.server != nil {
		f.server.Close()
	}
}

// AuthURL, TokenURL, RevokeURL, ConnectionsURL and APIURL are the fake's
// endpoints.
func (f *Fake) AuthURL() string        { return f.URL + AuthorizePath }
func (f *Fake) TokenURL() string       { return f.URL + TokenPath }
func (f *Fake) RevokeURL() string      { return f.URL + RevokePath }
func (f *Fake) ConnectionsURL() string { return f.URL + ConnectionsPath }
func (f *Fake) APIURL() string         { return f.URL + APIPath }

// AddOrg adds an organisation the person can pick.
func (f *Fake) AddOrg(o Org) *Org {
	f.mu.Lock()
	defer f.mu.Unlock()
	if o.Type == "" {
		o.Type = "ORGANISATION"
	}
	f.Orgs[o.TenantID] = &o
	f.order = append(f.order, o.TenantID)
	return f.Orgs[o.TenantID]
}

// Connected returns the tenant ids the app is connected to now.
func (f *Fake) Connected() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.conns {
		out = append(out, c.tenant)
	}
	sort.Strings(out)
	return out
}

// Revoked counts refresh tokens revoked.
func (f *Fake) Revoked() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.revoked
}

// Authorize plays the person consenting on Xero's page: it checks the
// authorize URL and returns the code and state Xero would redirect with.
func (f *Fake) Authorize(authorizeURL string) (code, state string, err error) {
	u, err := url.Parse(authorizeURL)
	if err != nil {
		return "", "", err
	}
	q := u.Query()
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case q.Get("response_type") != "code":
		return "", "", fmt.Errorf("response_type %q", q.Get("response_type"))
	case q.Get("client_id") != f.ClientID:
		return "", "", fmt.Errorf("unknown client_id")
	case f.RedirectURI != "" && q.Get("redirect_uri") != f.RedirectURI:
		return "", "", fmt.Errorf("redirect_uri %q is not registered", q.Get("redirect_uri"))
	case q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "":
		return "", "", fmt.Errorf("no S256 code challenge")
	case q.Get("state") == "":
		return "", "", fmt.Errorf("no state")
	}
	scopes := strings.Fields(q.Get("scope"))
	for _, s := range scopes {
		if s == "accounting.transactions" || s == "accounting.transactions.read" {
			return "", "", fmt.Errorf("invalid scope %s: this app takes granular scopes only", s)
		}
	}
	if f.GrantScopes != nil {
		scopes, f.GrantScopes = f.GrantScopes, nil
	}
	tenants := f.Grant
	if len(tenants) == 0 && len(f.order) > 0 {
		tenants = f.order[:1]
	}
	code = token(16)
	f.codes[code] = &grant{challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri"), clientID: q.Get("client_id"),
		scopes: scopes, tenants: append([]string(nil), tenants...), authEvent: uuid(), expires: f.Now().Add(5 * time.Minute)}
	return code, q.Get("state"), nil
}

// Handler serves the fake.
func (f *Fake) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+AuthorizePath, f.authorizePage)
	mux.HandleFunc("POST "+TokenPath, f.token)
	mux.HandleFunc("POST "+RevokePath, f.revoke)
	mux.HandleFunc("GET "+ConnectionsPath, f.listConnections)
	mux.HandleFunc("DELETE "+ConnectionsPath+"/{id}", f.deleteConnection)
	mux.HandleFunc(APIPath+"/", f.api)
	return mux
}

// authorizePage redirects back as if the person had consented (or denied).
func (f *Fake) authorizePage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f.mu.Lock()
	deny := f.Deny
	f.Deny = false
	f.mu.Unlock()
	back, err := url.Parse(q.Get("redirect_uri"))
	if err != nil || back.Scheme == "" {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	v := url.Values{"state": {q.Get("state")}}
	if deny {
		v.Set("error", "access_denied")
	} else {
		code, _, err := f.Authorize("http://fake" + r.URL.RequestURI())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		v.Set("code", code)
	}
	back.RawQuery = v.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

func (f *Fake) clientOK(r *http.Request) bool {
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	return id == f.ClientID && subtle.ConstantTimeCompare([]byte(secret), []byte(f.ClientSecret)) == 1
}

func oauthError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": code})
}

func (f *Fake) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.clientOK(r) {
		oauthError(w, http.StatusBadRequest, "invalid_client")
		return
	}
	now := f.Now()
	var set *tokenSet
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		g, ok := f.codes[r.PostForm.Get("code")]
		delete(f.codes, r.PostForm.Get("code"))
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !ok || now.After(g.expires) || g.redirect != r.PostForm.Get("redirect_uri") ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			oauthError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		set = &tokenSet{authEvent: g.authEvent, scopes: g.scopes}
		for _, t := range g.tenants {
			if _, ok := f.Orgs[t]; !ok {
				continue
			}
			// Consenting again to an organisation already connected moves its
			// connection to this consent.
			if c := f.conn(t); c != nil {
				c.authEvent, c.updated = g.authEvent, now
				continue
			}
			f.conns = append(f.conns, &conn{id: uuid(), tenant: t, authEvent: g.authEvent, created: now, updated: now})
		}
	case "refresh_token":
		rt := r.PostForm.Get("refresh_token")
		s, ok := f.sets[rt]
		if !ok || s.revoked || (rt == s.previous && now.After(s.graceEnds)) {
			oauthError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		f.RefreshCount++
		if rt == s.refresh { // rotate; the old one stays usable for the grace
			if s.previous != "" {
				delete(f.sets, s.previous)
			}
			s.previous, s.graceEnds = s.refresh, now.Add(Grace)
			s.refresh = ""
		}
		set = s
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type")
		return
	}
	if set.refresh == "" {
		set.refresh = token(24)
		f.sets[set.refresh] = set
		if set.previous != "" {
			f.sets[set.previous] = set
		}
	}
	if set.access != "" {
		delete(f.access, set.access)
	}
	set.access = accessToken(set.authEvent, now.Add(AccessTTL))
	set.accessExpires = now.Add(AccessTTL)
	f.access[set.access] = set
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"access_token": set.access, "refresh_token": set.refresh, "token_type": "Bearer",
		"expires_in": int(AccessTTL / time.Second), "scope": strings.Join(set.scopes, " "),
	})
}

func (f *Fake) connected(tenant string) bool { return f.conn(tenant) != nil }

func (f *Fake) conn(tenant string) *conn {
	for _, c := range f.conns {
		if c.tenant == tenant {
			return c
		}
	}
	return nil
}

func (f *Fake) revoke(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, _, basic := r.BasicAuth(); !basic || !f.clientOK(r) {
		oauthError(w, http.StatusBadRequest, "invalid_client")
		return
	}
	s, ok := f.sets[r.PostForm.Get("token")]
	if !ok || s.revoked {
		oauthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	s.revoked = true
	f.revoked++
	delete(f.access, s.access)
	keep := f.conns[:0]
	for _, c := range f.conns {
		if c.authEvent != s.authEvent {
			keep = append(keep, c)
		}
	}
	f.conns = keep
	w.WriteHeader(http.StatusOK)
}

// bearer returns the token set of a live access token.
func (f *Fake) bearer(r *http.Request) *tokenSet {
	t, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil
	}
	s := f.access[t]
	if s == nil || s.revoked || f.Now().After(s.accessExpires) {
		return nil
	}
	return s
}

func (f *Fake) listConnections(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.bearer(r) == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	out := []map[string]any{}
	for _, c := range f.conns {
		o := f.Orgs[c.tenant]
		out = append(out, map[string]any{"id": c.id, "authEventId": c.authEvent, "tenantId": c.tenant, "tenantType": o.Type,
			"tenantName": o.Name, "createdDateUtc": c.created.Format("2006-01-02T15:04:05.0000000"), "updatedDateUtc": c.updated.Format("2006-01-02T15:04:05.0000000")})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

func (f *Fake) deleteConnection(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.bearer(r) == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	id := r.PathValue("id")
	for i, c := range f.conns {
		if c.id == id {
			f.conns = append(f.conns[:i], f.conns[i+1:]...)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
}

// ---- Accounting API ----

var scopeFor = map[string]string{"Invoices": "accounting.invoices", "Contacts": "accounting.contacts", "Payments": "accounting.payments"}

func (f *Fake) api(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Requests = append(f.Requests, r.Method+" "+r.URL.RequestURI())
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s := f.bearer(r)
	if s == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	res := strings.TrimPrefix(r.URL.Path, APIPath+"/")
	scope, ok := scopeFor[res]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if !has(s.scopes, scope) && !has(s.scopes, scope+".read") {
		w.Header().Set("WWW-Authenticate", "insufficent_scope")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	tenant := r.Header.Get("xero-tenant-id")
	if !f.connected(tenant) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if f.RateLimit > 0 {
		f.RateLimit--
		w.Header().Set("Retry-After", "7")
		w.Header().Set("X-Rate-Limit-Problem", "minute")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	w.Header().Set("X-MinLimit-Remaining", "59")
	w.Header().Set("X-DayLimit-Remaining", "4999")
	org := f.Orgs[tenant]
	q := r.URL.Query()
	conds, err := parseWhere(q.Get("where"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var items []map[string]any
	switch res {
	case "Invoices":
		items = f.invoices(org, q, conds)
	case "Contacts":
		items = contacts(org, q)
	case "Payments":
		items = payments(org, conds)
	}
	if o := q.Get("order"); o != "" {
		orderBy(items, o)
	}
	page, _ := strconv.Atoi(q.Get("page"))
	if page > 0 {
		lo, hi := (page-1)*100, page*100
		items = items[min(lo, len(items)):min(hi, len(items))]
	}
	if items == nil {
		items = []map[string]any{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"Id": uuid(), "Status": "OK", "ProviderName": "fake", res: items})
}

func has(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// cond is one clause of a where expression.
type cond struct {
	field, op, value string // value: a string, a number, or a date YYYY-MM-DD
}

var (
	reString = regexp.MustCompile(`^([A-Za-z.]+)==("([A-Z]+)"|guid\("([0-9a-f-]{36})"\))$`)
	reNum    = regexp.MustCompile(`^(AmountDue)>(0)$`)
	reDate   = regexp.MustCompile(`^(DueDate|Date)(<|>=)DateTime\((\d{4}),(\d{2}),(\d{2})\)$`)
)

// parseWhere reads the clauses the connector writes, and refuses any other.
func parseWhere(w string) ([]cond, error) {
	if w == "" {
		return nil, nil
	}
	var out []cond
	for _, c := range strings.Split(w, " AND ") {
		switch m := []string(nil); {
		case reString.MatchString(c):
			m = reString.FindStringSubmatch(c)
			out = append(out, cond{m[1], "==", m[3] + m[4]})
		case reNum.MatchString(c):
			m = reNum.FindStringSubmatch(c)
			out = append(out, cond{m[1], ">", m[2]})
		case reDate.MatchString(c):
			m = reDate.FindStringSubmatch(c)
			out = append(out, cond{m[1], m[2], m[3] + "-" + m[4] + "-" + m[5]})
		default:
			return nil, fmt.Errorf("the fake does not know the where clause %q", c)
		}
	}
	return out, nil
}

func match(conds []cond, get func(field string) string) bool {
	for _, c := range conds {
		v := get(c.field)
		switch c.op {
		case "==":
			if !strings.EqualFold(v, c.value) {
				return false
			}
		case ">":
			r, ok := new(big.Rat).SetString(v)
			if !ok || r.Sign() <= 0 {
				return false
			}
		case "<":
			if !(v != "" && v < c.value) {
				return false
			}
		case ">=":
			if !(v != "" && v >= c.value) {
				return false
			}
		}
	}
	return true
}

func msDate(d string) string {
	t, err := time.Parse(time.DateOnly, d)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("/Date(%d+0000)/", t.UnixMilli())
}

func num(s string) json.Number {
	if s == "" {
		return "0.00"
	}
	return json.Number(s)
}

func (f *Fake) contact(org *Org, id string) Contact {
	for _, c := range org.Contacts {
		if c.ID == id {
			return c
		}
	}
	return Contact{ID: id}
}

func (f *Fake) invoices(org *Org, q url.Values, conds []cond) []map[string]any {
	statuses := strings.Split(q.Get("Statuses"), ",")
	contactIDs := strings.Split(q.Get("ContactIDs"), ",")
	var out []map[string]any
	for _, in := range org.Invoices {
		if q.Get("Statuses") != "" && !has(statuses, in.Status) {
			continue
		}
		if q.Get("ContactIDs") != "" && !has(contactIDs, in.ContactID) {
			continue
		}
		ok := match(conds, func(field string) string {
			switch field {
			case "Type":
				return in.Type
			case "AmountDue":
				return in.AmountDue
			case "DueDate":
				return in.DueOn
			case "Date":
				return in.Date
			}
			return ""
		})
		if !ok {
			continue
		}
		ct := f.contact(org, in.ContactID)
		m := map[string]any{
			"Type": in.Type, "InvoiceID": in.ID, "InvoiceNumber": in.Number, "Reference": in.Reference, "Status": in.Status,
			"Contact": map[string]any{"ContactID": in.ContactID, "Name": ct.Name, "Addresses": []any{map[string]any{"AddressLine1": "1 Secret Street"}}},
			"Date":    msDate(in.Date), "DateString": in.Date + "T00:00:00", "DueDate": msDate(in.DueOn), "DueDateString": in.DueOn + "T00:00:00",
			"CurrencyCode": in.Currency, "Total": num(in.Total), "AmountDue": num(in.AmountDue), "AmountPaid": num(in.AmountPaid), "AmountCredited": num(in.AmountCredited),
			"SubTotal": num(in.Total), "TotalTax": "0.00", "Url": "https://fake.example/secret-invoice-link", "HasAttachments": true,
		}
		if q.Get("summaryOnly") != "true" {
			m["LineItems"] = []any{map[string]any{"Description": "SECRET LINE", "AccountCode": "200"}}
		}
		out = append(out, m)
	}
	return out
}

func contacts(org *Org, q url.Values) []map[string]any {
	ids := strings.Split(q.Get("IDs"), ",")
	term := strings.ToLower(q.Get("searchTerm"))
	var out []map[string]any
	for _, c := range org.Contacts {
		status := c.Status
		if status == "" {
			status = "ACTIVE"
		}
		if q.Get("IDs") != "" && !has(ids, c.ID) {
			continue
		}
		if q.Get("IDs") == "" && q.Get("includeArchived") != "true" && status != "ACTIVE" {
			continue
		}
		if term != "" && !strings.Contains(strings.ToLower(c.Name), term) && !strings.Contains(strings.ToLower(c.Email), term) {
			continue
		}
		out = append(out, map[string]any{
			"ContactID": c.ID, "Name": c.Name, "EmailAddress": c.Email, "ContactStatus": status, "IsCustomer": c.Customer, "IsSupplier": c.Supplier,
			"Phones": []any{map[string]any{"PhoneNumber": "555-SECRET"}}, "Addresses": []any{map[string]any{"AddressLine1": "1 Secret Street"}},
			"BankAccountDetails": "SECRET-IBAN", "TaxNumber": "SECRET-TAX",
		})
	}
	return out
}

func payments(org *Org, conds []cond) []map[string]any {
	var out []map[string]any
	for _, p := range org.Payments {
		var in Invoice
		for _, x := range org.Invoices {
			if x.ID == p.InvoiceID {
				in = x
			}
		}
		status := p.Status
		if status == "" {
			status = "AUTHORISED"
		}
		ok := match(conds, func(field string) string {
			switch field {
			case "PaymentType":
				return p.Type
			case "Status":
				return status
			case "Date":
				return p.Date
			case "Invoice.Contact.ContactID":
				return in.ContactID
			}
			return ""
		})
		if !ok {
			continue
		}
		name := ""
		for _, c := range org.Contacts {
			if c.ID == in.ContactID {
				name = c.Name
			}
		}
		out = append(out, map[string]any{
			"PaymentID": p.ID, "Date": msDate(p.Date), "Amount": num(p.Amount), "Status": status, "PaymentType": p.Type, "IsReconciled": p.Reconciled,
			"Account": map[string]any{"AccountID": uuid(), "Code": "090", "BankAccountNumber": "SECRET-ACCOUNT"},
			"Invoice": map[string]any{"InvoiceID": in.ID, "InvoiceNumber": in.Number, "CurrencyCode": in.Currency, "Type": in.Type,
				"Contact": map[string]any{"ContactID": in.ContactID, "Name": name}},
		})
	}
	return out
}

func orderBy(items []map[string]any, order string) {
	field, dir, _ := strings.Cut(order, " ")
	key := map[string]string{"DueDate": "DueDateString", "Date": "Date"}[field]
	if key == "" {
		return
	}
	get := func(m map[string]any) string {
		s, _ := m[key].(string)
		if strings.HasPrefix(s, "/Date(") {
			n, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(s, "/Date("), "+0000)/"), 10, 64)
			return fmt.Sprintf("%020d", n)
		}
		return s
	}
	sort.SliceStable(items, func(i, j int) bool {
		if dir == "DESC" {
			return get(items[i]) > get(items[j])
		}
		return get(items[i]) < get(items[j])
	})
}

// ---- tokens ----

func token(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func uuid() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// accessToken is shaped like Xero's: a JWT whose payload names the consent
// (authentication_event_id). Its signature is not a real one.
func accessToken(authEvent string, exp time.Time) string {
	enc := base64.RawURLEncoding
	h := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	p, _ := json.Marshal(map[string]any{"authentication_event_id": authEvent, "exp": exp.Unix(), "xero_userid": "00000000-0000-4000-8000-000000000001", "jti": token(8)})
	return h + "." + enc.EncodeToString(p) + "." + enc.EncodeToString([]byte(token(16)))
}

// Issue connects the tenants with one consent and returns its tokens, as if
// the person had signed in and the host had exchanged the code: for tests
// of the reads, which don't need the sign-in.
func (f *Fake) Issue(tenants, scopes []string) (access, refresh string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.Now()
	s := &tokenSet{authEvent: uuid(), scopes: scopes, refresh: token(24)}
	for _, t := range tenants {
		if _, ok := f.Orgs[t]; ok && !f.connected(t) {
			f.conns = append(f.conns, &conn{id: uuid(), tenant: t, authEvent: s.authEvent, created: now, updated: now})
		}
	}
	s.access, s.accessExpires = accessToken(s.authEvent, now.Add(AccessTTL)), now.Add(AccessTTL)
	f.sets[s.refresh], f.access[s.access] = s, s
	return s.access, s.refresh
}

// Remove disconnects a tenant, as the person removing the app in Xero.
func (f *Fake) Remove(tenant string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	keep := f.conns[:0]
	for _, c := range f.conns {
		if c.tenant != tenant {
			keep = append(keep, c)
		}
	}
	f.conns = keep
}
