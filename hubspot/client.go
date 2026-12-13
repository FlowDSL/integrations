// Package hubspot is the HubSpot CRM connector: a small client for
// HubSpot's CRM API (v3 objects and search, v4 associations, the deal
// pipelines) that implements crm.CRM, and Check, which reads what a key
// may do before a host saves it.
//
// Access is a key the account owner makes in their own HubSpot account
// and pastes: a service key, or the access token of a private app made
// before HubSpot stopped new private apps in 2026. Both are sent as a
// Bearer token. The key is a secret: it is never logged, never part of an
// error and never in a packet. Errors name the operation and HubSpot's
// status and category, never HubSpot's message, which can quote record
// values (an email, a name).
//
// What it reads and writes is fixed here, not chosen by a flow:
//   - Contacts: email, firstname, lastname, company, jobtitle,
//     lifecyclestage, hs_lead_status and the record's dates. Found by exact
//     email (a direct read by the email property, not a search).
//   - Companies: name, domain, industry, lifecyclestage. Found by a search
//     on the domain property.
//   - Deals: dealname, dealstage, pipeline, amount, deal_currency_code,
//     closedate, hs_is_closed, through the contact's deal associations; the
//     pipelines give the stages' labels and which stages are closed.
//   - Notes: hs_note_body is read only inside FindNote, to find the
//     reference a write left; it never leaves this package.
//   - Writes: create a contact, set the writable contact fields on one
//     contact, create a note attached to a contact or a deal. Nothing else
//     is ever sent (no delete, merge, archive, owner or deal change).
//
// All requests go through egress.Client: HTTPS only, public addresses,
// no redirects. Sources (read 2026-12-13): developers.hubspot.com
// docs/api-reference crm-contacts-v3, crm-notes-v3, crm-associations-v4,
// crm-pipelines-v3, search, error-handling; docs/api/usage-details.
package hubspot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/crm"
	"github.com/flowdsl/integrations/egress"
)

// DefaultAPIURL is HubSpot's API. HubSpot's own examples use it for
// accounts in every region; APIURL in the account replaces it.
const DefaultAPIURL = "https://api.hubapi.com"

// maxBody caps one answer: a page of 100 records with the few properties
// asked for is far smaller.
const maxBody = 4 << 20

func init() {
	crm.Register(connect.HubSpot, func(_ context.Context, a connect.Account) (crm.CRM, error) { return New(a) })
}

// Client calls HubSpot as one account's key.
type Client struct {
	token     string
	base      string
	accountID string
	region    string
	http      *http.Client
	// MaxRetryWait: a 429 for the ten-second or per-second limit is waited
	// out once, this long at most; the daily limit never is.
	maxRetryWait time.Duration
	sleep        func(context.Context, time.Duration) error

	mu        sync.Mutex
	pipelines map[string]stageInfo // stage id → stage, from the deal pipelines
}

// Option configures New.
type Option func(*Client)

// WithHTTPClient replaces egress.Client (tests).
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithMaxRetryWait sets how long a 429 is waited out at most (default 2s;
// 0 never waits).
func WithMaxRetryWait(d time.Duration) Option { return func(c *Client) { c.maxRetryWait = d } }

// New returns a client for a crm-account whose provider is hubspot.
func New(a connect.Account, opts ...Option) (*Client, error) {
	if a.Provider != connect.HubSpot {
		return nil, fmt.Errorf("hubspot: account provider is %q", a.Provider)
	}
	token := strings.TrimSpace(a.AccessToken)
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, fmt.Errorf("hubspot: no key in the account: %w", connect.ErrNeedsReconnect)
	}
	base := DefaultAPIURL
	if a.APIURL != "" {
		u, err := url.Parse(a.APIURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" {
			return nil, errors.New("hubspot: the API address must be an https:// address")
		}
		base = strings.TrimRight(u.String(), "/")
	}
	region := a.Region
	if region == "" {
		region = RegionOf(token)
	}
	c := &Client{token: token, base: base, accountID: a.AccountID, region: region, maxRetryWait: 2 * time.Second, sleep: sleepCtx}
	for _, o := range opts {
		o(c)
	}
	if c.http == nil {
		c.http = egress.Client(egress.Options{Timeout: 20 * time.Second})
	}
	return c, nil
}

var regionRE = regexp.MustCompile(`^pat-([a-z]{2,3}[0-9])-`)

// RegionOf reads the hosting region from a key's prefix ("pat-eu1-…" →
// "eu1"), or "" when the key has none. HubSpot's samples show the prefix
// for private app tokens and service keys; a host keeps the region it
// learns from Check over this guess.
func RegionOf(token string) string {
	if m := regionRE.FindStringSubmatch(token); m != nil {
		return m[1]
	}
	return ""
}

// AppHost is the web address of HubSpot's app for a region, for links to
// records: app.hubspot.com for na1 (and unknown), app-<region>.hubspot.com
// otherwise (app-eu1.hubspot.com).
func AppHost(region string) string {
	if region == "" || region == "na1" || !regexp.MustCompile(`^[a-z]{2,3}[0-9]$`).MatchString(region) {
		return "app.hubspot.com"
	}
	return "app-" + region + ".hubspot.com"
}

// recordURL links to a record in the owner's HubSpot, or "" without the
// account id. objectType is HubSpot's: 0-1 contact, 0-2 company, 0-3 deal.
func (c *Client) recordURL(objectType, id string) string {
	if c.accountID == "" || !crm.ValidID(c.accountID) || !crm.ValidID(id) {
		return ""
	}
	return "https://" + AppHost(c.region) + "/contacts/" + c.accountID + "/record/" + objectType + "/" + id
}

// Error is a failed HubSpot request. Its text holds the operation, the
// status and HubSpot's category, never the key or HubSpot's message.
type Error struct {
	Op       string // e.g. "contact read"
	Status   int    // 0: no answer (network, timeout, unreadable)
	Category string // HubSpot's category, e.g. RATE_LIMIT, MISSING_SCOPES, VALIDATION_ERROR
	Policy   string // a 429's policyName, e.g. TEN_SECONDLY_ROLLING, DAILY
	// MissingScopes are the scopes a 403 says the key lacks, when it says.
	MissingScopes []string
	// ExistingID is the contact a 409 on create names.
	ExistingID string
	cause      error
}

func (e *Error) Error() string {
	if e.Status == 0 {
		return "hubspot " + e.Op + ": no answer"
	}
	s := fmt.Sprintf("hubspot %s: %d", e.Op, e.Status)
	if e.Category != "" {
		s += " " + e.Category
	}
	if e.Policy != "" {
		s += " (" + e.Policy + ")"
	}
	if len(e.MissingScopes) > 0 {
		s += ": the key needs " + strings.Join(e.MissingScopes, ", ")
	}
	return s
}

// Unwrap gives the network error (for retries) and, for a rejected key or
// a missing scope, connect.ErrNeedsReconnect: the owner has to make or
// widen the key, and the host tells them.
func (e *Error) Unwrap() []error {
	var out []error
	if e.cause != nil {
		out = append(out, e.cause)
	}
	if e.Status == http.StatusUnauthorized || (e.Status == http.StatusForbidden && e.Category == "MISSING_SCOPES") {
		out = append(out, connect.ErrNeedsReconnect)
	}
	return out
}

// RateLimited reports a 429 (classified as RATE_LIMITED).
func (e *Error) RateLimited() bool { return e.Status == http.StatusTooManyRequests }

// Temporary reports a failure a retry may fix: no answer, or a 5xx.
func (e *Error) Temporary() bool { return e.Status == 0 || e.Status >= 500 }

type apiError struct {
	Status     string `json:"status"`
	Category   string `json:"category"`
	PolicyName string `json:"policyName"`
	Message    string `json:"message"`
	Errors     []struct {
		Code    string `json:"code"`
		Context struct {
			RequiredGranularScopes []string `json:"requiredGranularScopes"`
			RequiredScopes         []string `json:"requiredScopes"`
		} `json:"context"`
	} `json:"errors"`
}

var existingIDRE = regexp.MustCompile(`Existing ID: ?([0-9]+)`)

// do sends one request and decodes a 2xx answer into out (when not nil).
// A 429 for a short window is waited out once.
func (c *Client) do(ctx context.Context, op, method, path string, q url.Values, body, out any) error {
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return fmt.Errorf("hubspot %s: %w", op, err)
		}
	}
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(raw))
		if err != nil {
			return &Error{Op: op}
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &Error{Op: op, cause: redacted(err)}
		}
		if err := egress.CheckRedirect(resp); err != nil {
			resp.Body.Close()
			return &Error{Op: op, Status: resp.StatusCode, Category: "REDIRECT"}
		}
		b, err := egress.ReadBody(resp, maxBody)
		if err != nil {
			return &Error{Op: op, cause: redacted(err)}
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out == nil || len(b) == 0 {
				return nil
			}
			if err := json.Unmarshal(b, out); err != nil {
				return &Error{Op: op, Status: resp.StatusCode, Category: "UNREADABLE_ANSWER"}
			}
			return nil
		}
		e := &Error{Op: op, Status: resp.StatusCode}
		var ae apiError
		if json.Unmarshal(b, &ae) == nil {
			e.Category, e.Policy = ae.Category, ae.PolicyName
			for _, x := range ae.Errors {
				e.MissingScopes = append(e.MissingScopes, x.Context.RequiredGranularScopes...)
				if len(x.Context.RequiredGranularScopes) == 0 {
					e.MissingScopes = append(e.MissingScopes, x.Context.RequiredScopes...)
				}
			}
			if m := existingIDRE.FindStringSubmatch(ae.Message); m != nil && resp.StatusCode == http.StatusConflict {
				e.ExistingID = m[1]
			}
		}
		if resp.StatusCode == http.StatusTooManyRequests && attempt == 0 && e.Policy != "DAILY" {
			wait := time.Second
			if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s >= 0 {
				wait = time.Duration(s) * time.Second
			}
			if c.maxRetryWait > 0 && wait <= c.maxRetryWait {
				if err := c.sleep(ctx, wait); err != nil {
					return err
				}
				continue
			}
		}
		return e
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// redacted keeps a transport error's kind (so a network error is still
// retried) without its text, which holds the request URL.
func redacted(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return &url.Error{Op: ue.Op, URL: "(hubspot)", Err: ue.Err}
	}
	return err
}
