package oauth

import (
	"net/url"
	"strings"

	"github.com/flowdsl/integrations/connect"
)

// Microsoft is the Microsoft identity platform (v2.0) for a tenant: "common"
// for work and personal accounts, "organizations", "consumers", or a tenant
// id or domain.
func Microsoft(tenant string) Endpoint {
	if tenant == "" {
		tenant = "common"
	}
	base := "https://login.microsoftonline.com/" + url.PathEscape(tenant) + "/oauth2/v2.0"
	return Endpoint{AuthURL: base + "/authorize", TokenURL: base + "/token"}
}

// MicrosoftAdminConsentURL is the link an organisation's administrator opens
// to approve the app for everyone in their tenant: the admin path for people
// whose organisation blocks user consent (ErrConsentRequired).
func MicrosoftAdminConsentURL(tenant, clientID, redirectURL, state string, scopes []string) string {
	if tenant == "" {
		tenant = "organizations"
	}
	full := make([]string, 0, len(scopes))
	for _, s := range scopes {
		switch s {
		case "openid", "profile", "email", "offline_access":
			continue // not resource permissions
		}
		if !strings.Contains(s, "://") {
			s = "https://graph.microsoft.com/" + s
		}
		full = append(full, s)
	}
	v := url.Values{
		"client_id":    {clientID},
		"redirect_uri": {redirectURL},
		"state":        {state},
		"scope":        {strings.Join(full, " ")},
	}
	return "https://login.microsoftonline.com/" + url.PathEscape(tenant) + "/v2.0/adminconsent?" + strings.ReplaceAll(v.Encode(), "+", "%20")
}

// Google is Google's OAuth 2.0 endpoint. Ask with Param("access_type",
// "offline") to get a refresh token, and Param("prompt", "consent") when
// asking again for one.
func Google() Endpoint {
	return Endpoint{AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: "https://oauth2.googleapis.com/token"}
}

// ScopeTable says which scopes each node needs on one provider, so a host
// asks for the least access an installation's nodes require.
type ScopeTable struct {
	// Base is asked for on every connection (sign-in, refresh token).
	Base []string
	// Nodes maps a node manifest id to the scopes it needs.
	Nodes map[string][]string
	// Implies lists scopes covered by a broader one, e.g. Mail.ReadWrite
	// implies Mail.Read, so asking for both is pointless.
	Implies map[string][]string
	// NotOffered lists scopes a node needs that a host does not ask for
	// until it has turned the node's capability on (connect.ProviderInfo
	// Pending): scope → why. For hosts and tools that print a consent
	// screen or a verification list, so a scope that is built but held
	// back is never put there by accident.
	NotOffered map[string]string
}

// For returns the scopes for a set of node ids: Base plus each node's
// scopes, de-duplicated and without scopes a broader one already covers, in
// a stable order. Unknown node ids are ignored and returned in missing.
func (t ScopeTable) For(nodeIDs ...string) (scopes []string, missing []string) {
	seen := map[string]bool{}
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			scopes = append(scopes, s)
		}
	}
	for _, s := range t.Base {
		add(s)
	}
	for _, id := range nodeIDs {
		ss, ok := t.Nodes[id]
		if !ok {
			missing = append(missing, id)
			continue
		}
		for _, s := range ss {
			add(s)
		}
	}
	covered := map[string]bool{}
	for s := range seen {
		for _, c := range t.Implies[s] {
			covered[c] = true
		}
	}
	out := scopes[:0]
	for _, s := range scopes {
		if !covered[s] {
			out = append(out, s)
		}
	}
	return out, missing
}

// MicrosoftGraph is the least-privilege delegated scope table for the
// flowdsl/mail-* and flowdsl/calendar-* nodes on Microsoft Graph. Short
// scope names default to Graph on the v2.0 endpoint.
var MicrosoftGraph = ScopeTable{
	Base: []string{"openid", "profile", "email", "offline_access", "User.Read"},
	Nodes: map[string][]string{
		"flowdsl/mail-new":              {"Mail.Read"},
		"flowdsl/mail-get-thread":       {"Mail.Read"},
		"flowdsl/mail-list-recent":      {"Mail.Read"},
		"flowdsl/mail-list":             {"Mail.Read"},
		"flowdsl/mail-batch":            {"Mail.ReadWrite"},
		"flowdsl/mail-label":            {"Mail.ReadWrite"},
		"flowdsl/mail-move":             {"Mail.ReadWrite"},
		"flowdsl/mail-draft":            {"Mail.ReadWrite"},
		"flowdsl/mail-send":             {"Mail.Read", "Mail.Send"},      // reads the draft first: already sent? (retry safety)
		"flowdsl/mail-forward":          {"Mail.ReadWrite", "Mail.Send"}, // the forward is created as a draft, then sent
		"flowdsl/calendar-freebusy":     {"Calendars.ReadBasic"},
		"flowdsl/calendar-create-event": {"Calendars.ReadWrite"},
		"flowdsl/calendar-respond":      {"Calendars.ReadWrite"},
		// Read is the narrowest scope with titles, guests and bodies
		// (ReadBasic has none of them). Not Calendars.Read.Shared: only the
		// owner's own calendars are read.
		"flowdsl/calendar-list-events": {"Calendars.Read"},
		// Finding a flow's events serves a flow that changes them, which
		// holds Calendars.ReadWrite already: no second permission to grant.
		"flowdsl/calendar-find-events":  {"Calendars.ReadWrite"},
		"flowdsl/calendar-update-event": {"Calendars.ReadWrite"},
		// teams-send posts to a channel or to a chat, as the person. Graph has
		// one scope for each; a host that knows which can ask for that one
		// only (TeamsChannelScopes, TeamsChatScopes).
		"flowdsl/teams-send": {"ChannelMessage.Send", "ChatMessage.Send"},
	},
	Implies: map[string][]string{
		"Mail.ReadWrite":      {"Mail.Read"},
		"Calendars.ReadWrite": {"Calendars.Read", "Calendars.ReadBasic"},
		"Calendars.Read":      {"Calendars.ReadBasic"},
	},
}

// TeamsChannelScopes are what a host asks for, on top of a Microsoft 365
// connection's own, to let the person pick one of their teams' channels and
// post there (delegated; none needs an administrator's consent).
var TeamsChannelScopes = []string{"Team.ReadBasic.All", "Channel.ReadBasic.All", "ChannelMessage.Send"}

// TeamsChatScopes are what a host asks for to let the person pick one of
// their group chats and post there.
var TeamsChatScopes = []string{"Chat.ReadBasic", "ChatMessage.Send"}

// GoogleWorkspace is the scope table for the same nodes on Gmail and Google
// Calendar. The gmail package implements the mail nodes; the gcal package
// implements calendar-freebusy, calendar-list-events, calendar-create-event,
// calendar-find-events and calendar-update-event (calendar-respond is not
// built for Google yet). calendar.events.readonly is
// asked for only by an installation that lists events, and connect.Providers
// keeps Google's "events" Pending like "write". calendar.events is asked for only by an
// installation that uses calendar-create-event, calendar-find-events or
// calendar-update-event, and connect.Providers keeps
// Google's "write" Pending until Google has reviewed the scope. gmail.readonly, gmail.modify and
// gmail.compose are restricted scopes: public use needs Google's app
// verification and security assessment. calendar.freebusy and
// calendar.events are sensitive scopes: public use needs app verification.
var GoogleWorkspace = ScopeTable{
	Base: []string{"openid", "email"},
	Nodes: map[string][]string{
		"flowdsl/mail-new":         {"https://www.googleapis.com/auth/gmail.readonly"},
		"flowdsl/mail-get-thread":  {"https://www.googleapis.com/auth/gmail.readonly"},
		"flowdsl/mail-list-recent": {"https://www.googleapis.com/auth/gmail.readonly"},
		"flowdsl/mail-list":        {"https://www.googleapis.com/auth/gmail.readonly"},
		"flowdsl/mail-batch":       {"https://www.googleapis.com/auth/gmail.modify"},
		"flowdsl/mail-label":       {"https://www.googleapis.com/auth/gmail.modify"},
		"flowdsl/mail-move":        {"https://www.googleapis.com/auth/gmail.modify"},
		// compose manages drafts and sends; reading the original (a reply's
		// thread headers, a forward's message) and finding a sent message on
		// a retry need readonly too.
		"flowdsl/mail-draft":            {"https://www.googleapis.com/auth/gmail.compose", "https://www.googleapis.com/auth/gmail.readonly"},
		"flowdsl/mail-send":             {"https://www.googleapis.com/auth/gmail.compose", "https://www.googleapis.com/auth/gmail.readonly"},
		"flowdsl/mail-forward":          {"https://www.googleapis.com/auth/gmail.compose", "https://www.googleapis.com/auth/gmail.readonly"},
		"flowdsl/calendar-freebusy":     {"https://www.googleapis.com/auth/calendar.freebusy"},
		"flowdsl/calendar-create-event": {"https://www.googleapis.com/auth/calendar.events"},
		"flowdsl/calendar-respond":      {"https://www.googleapis.com/auth/calendar.events"},
		// events.readonly, not events.owned.readonly (narrower, accepted by
		// REST events.list): Google's Calendar MCP list_events accepts only
		// calendar, calendar.readonly, calendar.events and
		// calendar.events.readonly, and the provider moves to MCP (ADR-027
		// in UseCoded/coded). Own calendars only is enforced in gcal by the
		// accessRole events.list returns.
		"flowdsl/calendar-list-events": {"https://www.googleapis.com/auth/calendar.events.readonly"},
		// As on Microsoft: find serves update, which needs calendar.events.
		"flowdsl/calendar-find-events":  {"https://www.googleapis.com/auth/calendar.events"},
		"flowdsl/calendar-update-event": {"https://www.googleapis.com/auth/calendar.events"},
		// Google Sheets: drive.file only, never spreadsheets, drive or
		// drive.readonly. With drive.file Google lets the app open only the
		// files the person picked in the Google Picker (or the app made);
		// the sheets package also refuses any spreadsheet not on the
		// account's picked list. Asked for on a spreadsheet-account, a
		// connection of its own: its token carries no mail or calendar
		// scope, so it can be handed to the Picker in the browser.
		"flowdsl/sheets-read-rows":  {"https://www.googleapis.com/auth/drive.file"},
		"flowdsl/sheets-append-row": {"https://www.googleapis.com/auth/drive.file"},
	},
	NotOffered: map[string]string{
		"https://www.googleapis.com/auth/drive.file": "Google Sheets (spreadsheet-account) is pending: a host asks for drive.file only after adding it to its consent screen, setting up the Google Picker and turning the capability on.",
	},
	Implies: map[string][]string{
		// Google accepts gmail.modify on every method gmail.compose and
		// gmail.readonly allow (drafts.create/get/send, messages.get), so an
		// installation that labels or moves and also drafts asks for one Gmail
		// scope, not two.
		"https://www.googleapis.com/auth/gmail.modify":    {"https://www.googleapis.com/auth/gmail.readonly", "https://www.googleapis.com/auth/gmail.compose"},
		"https://www.googleapis.com/auth/calendar.events": {"https://www.googleapis.com/auth/calendar.freebusy", "https://www.googleapis.com/auth/calendar.events.readonly"},
	},
}

// Xero is Xero's OAuth 2.0 endpoint (Xero Identity). A web app keeps PKCE
// on and authenticates with its client secret; offline_access gets a
// refresh token, which rotates on every refresh.
func Xero() Endpoint {
	return Endpoint{AuthURL: "https://login.xero.com/identity/connect/authorize", TokenURL: "https://identity.xero.com/connect/token"}
}

// XeroRevokeURL revokes a refresh token (and that token set's organisations).
const XeroRevokeURL = "https://identity.xero.com/connect/revocation"

// xeroPending is why the Xero scopes are not offered yet.
const xeroPending = "Xero (accounting-account) is pending: a host asks for it only after registering a Xero app, running the live test and turning the capabilities on."

// XeroAccounting is Xero's table: granular read-only scopes only (Xero's
// apps made since 2 March 2026 take granular scopes only). No scope that
// can write is ever listed: no accounting step writes. No openid, profile
// or email: the host shows the organisation's name, not the person's.
var XeroAccounting = ScopeTable{
	Base: []string{"offline_access"},
	Nodes: map[string][]string{
		// Sales invoices, with the customer's email from the contact.
		"flowdsl/accounting-invoices":     {"accounting.invoices.read", "accounting.contacts.read"},
		"flowdsl/accounting-bills":        {"accounting.invoices.read"},
		"flowdsl/accounting-contact-find": {"accounting.contacts.read"},
		"flowdsl/accounting-payments":     {"accounting.payments.read"},
	},
	NotOffered: map[string]string{
		"accounting.invoices.read": xeroPending,
		"accounting.contacts.read": xeroPending,
		"accounting.payments.read": xeroPending,
	},
}

// Scopes returns the scope table for an account provider name
// (connect.Microsoft365, connect.Google, connect.Xero), or false for one
// without OAuth (imap-smtp).
func Scopes(provider string) (ScopeTable, bool) {
	switch provider {
	case connect.Microsoft365:
		return MicrosoftGraph, true
	case connect.Google:
		return GoogleWorkspace, true
	case connect.Xero:
		return XeroAccounting, true
	}
	return ScopeTable{}, false
}
