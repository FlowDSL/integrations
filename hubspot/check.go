package hubspot

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// Scopes are the HubSpot scopes each node needs on the key, the smallest
// that let it work. The manifests' x-key-scopes repeat them (a test keeps
// them equal). HubSpot's scope list has no notes scope: a note attached to
// a contact is allowed by the contact write scope. A note on a deal may
// also need crm.objects.deals.write; that is unconfirmed until the live
// test, and the node names a missing scope when HubSpot reports one.
var Scopes = map[string][]string{
	"flowdsl/crm-contact-find": {"crm.objects.contacts.read"},
	"flowdsl/crm-company-find": {"crm.objects.companies.read"},
	"flowdsl/crm-open-deals":   {"crm.objects.contacts.read", "crm.objects.deals.read"},
	"flowdsl/crm-contact-save": {"crm.objects.contacts.read", "crm.objects.contacts.write"},
	"flowdsl/crm-note-add":     {"crm.objects.contacts.read", "crm.objects.contacts.write"},
}

// DealNoteScopes are added for notes on deals.
var DealNoteScopes = []string{"crm.objects.deals.read", "crm.objects.deals.write"}

// allowed is every scope a key may carry: what the nodes use. A key with
// any other scope is refused by Check.
func allowed() map[string]bool {
	m := map[string]bool{}
	for _, ss := range Scopes {
		for _, s := range ss {
			m[s] = true
		}
	}
	for _, s := range DealNoteScopes {
		m[s] = true
	}
	return m
}

// ScopesFor returns the scopes a set of nodes needs, sorted, without
// duplicates. Unknown nodes are ignored.
func ScopesFor(nodeIDs ...string) []string {
	set := map[string]bool{}
	for _, id := range nodeIDs {
		for _, s := range Scopes[id] {
			set[s] = true
		}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// Info is what Check learns about a key.
type Info struct {
	AccountID string // HubSpot's hub id (portal id)
	Region    string // where the account is hosted: na1, eu1, …; "" when HubSpot didn't say
	// Scopes the key carries, sorted. Nil when HubSpot didn't say (the
	// token-info endpoint is documented for private app tokens; whether it
	// answers for service keys is unconfirmed): then a missing scope shows
	// up at the first run that needs it.
	Scopes []string
	// Extra are scopes beyond what these nodes use (sensitive data, other
	// objects, settings). A key with any is refused.
	Extra []string
}

// ErrTooMuchAccess means the key carries scopes these nodes never use.
var ErrTooMuchAccess = errors.New("hubspot: the key may do more than the automations need; make one with only the listed scopes")

// Missing returns the scopes of need the key lacks (none when HubSpot
// didn't list the key's scopes).
func (i Info) Missing(need []string) []string {
	if i.Scopes == nil {
		return nil
	}
	have := map[string]bool{}
	for _, s := range i.Scopes {
		have[s] = true
	}
	var out []string
	for _, s := range need {
		if !have[s] {
			out = append(out, s)
		}
	}
	return out
}

// Check reads the account the key belongs to and the scopes it carries,
// before a host saves it. It refuses a rejected key (wraps
// connect.ErrNeedsReconnect) and a key with scopes these nodes never use
// (ErrTooMuchAccess, with Info.Extra filled in). It changes nothing.
func (c *Client) Check(ctx context.Context) (Info, error) {
	var info Info
	var details struct {
		PortalID            json64 `json:"portalId"`
		DataHostingLocation string `json:"dataHostingLocation"`
	}
	if err := c.do(ctx, "account details", http.MethodGet, "/account-info/v3/details", nil, nil, &details); err != nil {
		return info, err
	}
	info.AccountID, info.Region = string(details.PortalID), strings.ToLower(strings.TrimSpace(details.DataHostingLocation))
	if info.Region == "" {
		info.Region = RegionOf(c.token)
	}

	var tok struct {
		HubID  json64   `json:"hubId"`
		Scopes []string `json:"scopes"`
	}
	err := c.do(ctx, "key scopes", http.MethodPost, "/oauth/v2/private-apps/get/access-token-info", nil,
		map[string]string{"tokenKey": c.token}, &tok)
	var e *Error
	switch {
	case err == nil:
		if info.AccountID == "" {
			info.AccountID = string(tok.HubID)
		}
		info.Scopes = append([]string{}, tok.Scopes...)
		sort.Strings(info.Scopes)
	case errors.As(err, &e) && e.Status >= 400 && e.Status < 500 && e.Status != http.StatusUnauthorized && e.Status != http.StatusTooManyRequests:
		// Not a private app token (a service key, say): scopes unknown.
	default:
		return info, err
	}
	ok := allowed()
	for _, s := range info.Scopes {
		if !ok[s] && s != "oauth" {
			info.Extra = append(info.Extra, s)
		}
	}
	if len(info.Extra) > 0 {
		return info, ErrTooMuchAccess
	}
	return info, nil
}

// json64 reads an id HubSpot sends as a number or a string.
type json64 string

func (j *json64) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "null" {
		return nil
	}
	if _, err := strconv.ParseUint(s, 10, 64); err != nil {
		return errors.New("not an id")
	}
	*j = json64(s)
	return nil
}
