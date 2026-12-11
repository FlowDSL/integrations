package connect

import "sort"

// Profile kinds a node's "account" setting asks for (x-profile-kind).
const (
	KindMail     = "mail-account"
	KindCalendar = "calendar-account"
	KindShop     = "shop-account"
)

// Capability words. A flow lists the ones it needs on each account
// (x-marketplace.connections.<name>.needs); a provider offers a set per
// profile kind. A host binds any of the owner's accounts whose kind matches
// and whose provider offers every word the flow needs, so one account serves
// every flow that asks for its kind.
const (
	CapRead     = "read"     // mail-new, mail-get-thread, mail-list-recent
	CapLabel    = "label"    // mail-label
	CapMove     = "move"     // mail-move
	CapDraft    = "draft"    // mail-draft
	CapSend     = "send"     // mail-send, mail-forward, calendar-respond: always with the owner's approval
	CapFreeBusy = "freebusy" // calendar-freebusy
	CapWrite    = "write"    // calendar-create-event

	// Shops: read-only today.
	CapOrders    = "orders"    // shop-order-lookup: an order, its status and tracking
	CapStock     = "stock"     // shop-low-stock: stock levels
	CapCustomers = "customers" // shop-customer: a customer record by email
)

// Need is the profile kind and capability a node needs on its account.
type Need struct {
	Kind       string
	Capability string
}

// NodeNeeds maps every node in this repository to what it needs.
var NodeNeeds = map[string]Need{
	"flowdsl/mail-new":              {KindMail, CapRead},
	"flowdsl/mail-get-thread":       {KindMail, CapRead},
	"flowdsl/mail-list-recent":      {KindMail, CapRead},
	"flowdsl/mail-label":            {KindMail, CapLabel},
	"flowdsl/mail-move":             {KindMail, CapMove},
	"flowdsl/mail-draft":            {KindMail, CapDraft},
	"flowdsl/mail-send":             {KindMail, CapSend},
	"flowdsl/mail-forward":          {KindMail, CapSend},
	"flowdsl/calendar-freebusy":     {KindCalendar, CapFreeBusy},
	"flowdsl/calendar-create-event": {KindCalendar, CapWrite},
	"flowdsl/calendar-respond":      {KindCalendar, CapSend},
	"flowdsl/shop-order-lookup":     {KindShop, CapOrders},
	"flowdsl/shop-low-stock":        {KindShop, CapStock},
	"flowdsl/shop-customer":         {KindShop, CapCustomers},
}

// ProviderInfo is what one provider offers. It is data, so a host can list
// providers, show what each can do and check a binding without importing
// the provider packages.
type ProviderInfo struct {
	Name  string // as in the profiles' "provider" enum
	Title string // for people: "Microsoft 365 / Outlook"
	// OAuth is true when the account is connected by signing in with the
	// provider; false when the owner types a host, user name and password.
	OAuth bool
	// Offers lists the capabilities per profile kind. A kind that is
	// missing is not offered (yet).
	Offers map[string][]string
	// Limits says, in plain sentences, what this provider does differently
	// or can't do, so a host can tell the owner before they connect.
	Limits []string
}

// Covers reports which of needs the provider does not offer for kind. An
// empty result means every need is covered.
func (p ProviderInfo) Covers(kind string, needs []string) (missing []string) {
	offered, ok := p.Offers[kind]
	if !ok {
		return append(missing, needs...)
	}
	have := make(map[string]bool, len(offered))
	for _, c := range offered {
		have[c] = true
	}
	for _, n := range needs {
		if !have[n] {
			missing = append(missing, n)
		}
	}
	return missing
}

// Kinds returns the profile kinds the provider offers, sorted.
func (p ProviderInfo) Kinds() []string {
	out := make([]string, 0, len(p.Offers))
	for k := range p.Offers {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Providers lists the providers this repository implements, by name. A
// provider appears here only once its package passes the conformance suite
// (mail/mailtest) for every mail capability it offers, and its own tests for
// every calendar capability it offers.
var Providers = map[string]ProviderInfo{
	Microsoft365: {
		Name:  Microsoft365,
		Title: "Microsoft 365 / Outlook",
		OAuth: true,
		Offers: map[string][]string{
			KindMail:     {CapRead, CapLabel, CapMove, CapDraft, CapSend},
			KindCalendar: {CapFreeBusy, CapWrite, CapSend},
		},
		Limits: []string{
			"Labels are Outlook categories; a new category is set on the message but not added to the mailbox's category list.",
			"Work and school accounts may need an administrator to approve the app first.",
		},
	},
	Google: {
		Name:  Google,
		Title: "Gmail",
		OAuth: true,
		Offers: map[string][]string{
			KindMail:     {CapRead, CapLabel, CapMove, CapDraft, CapSend},
			KindCalendar: {CapFreeBusy},
		},
		Limits: []string{
			"Google Calendar gives free/busy only: adding events and answering invitations are not built yet. Busy times come without tentative or out-of-office status.",
			"Gmail has labels, not folders: a move adds the label and takes the message out of the inbox; other labels stay. Archive only leaves the inbox.",
			"Reply drafts don't quote the original message (Gmail shows the thread above it).",
			"Forwards attach the original message whole (as a .eml attachment) rather than quoting it inline.",
			"Gmail's read, modify and compose scopes are restricted: until Google's verification and security assessment are done, only test users added to the Google Cloud project can connect.",
			"New mail is checked by polling the history API; push through Pub/Sub is not used yet.",
		},
	},
	IMAPSMTP: {
		Name:  IMAPSMTP,
		Title: "Other mailbox (IMAP / SMTP)",
		OAuth: false,
		Offers: map[string][]string{
			KindMail: {CapRead, CapLabel, CapMove, CapDraft, CapSend},
		},
		Limits: []string{
			"No calendar: CalDAV is not built yet.",
			"Sending needs an SMTP server; an account saved without one can read, label, move and draft only.",
			"Labels are IMAP keywords, shown as tags in Thunderbird, Apple Mail and most webmails. A server that doesn't allow keywords gets a copy of the message in a folder named after the label instead.",
			"Threads are rebuilt from the References and In-Reply-To headers, from the message's folder and Sent. Replies from mail apps that drop those headers are missed.",
			"Reply drafts don't quote the original message.",
			"Forwards attach the original message whole (as a .eml attachment) rather than quoting it inline.",
			"If the process stops after the SMTP server accepted a message and before its copy reached Sent, a retry can send it again. Graph and Gmail don't have this window.",
			"New mail is checked by polling; IMAP IDLE (push) is not used yet.",
			"TLS is required: ports 993 and 465 use TLS from the start, 143, 587 and 25 must offer STARTTLS. Servers on private or loopback addresses are refused unless the host allows them.",
		},
	},
	Magento: {
		Name:  Magento,
		Title: "Magento Open Source / Adobe Commerce",
		OAuth: false,
		Offers: map[string][]string{
			KindShop: {CapOrders, CapStock, CapCustomers},
		},
		Limits: []string{
			"Read-only: the connector sends only GET requests. It never changes an order, a refund, stock or a customer.",
			"The store owner creates an Integration in the Magento admin and ticks the resources it may use; the connector signs every request with that Integration's keys (OAuth 1.0a, HMAC-SHA256).",
			"Magento has no read-only permission for shipments: the resource that lets the connector read tracking also lets the key add shipments. Without it, orders are found but come without tracking.",
			"Orders are checked by polling; Adobe I/O Events and Commerce webhooks are Adobe Commerce only and are not used.",
			"Adobe Commerce as a Cloud Service (SaaS) signs in through Adobe IMS instead of an Integration and is not supported yet.",
			"The store must be on HTTPS at a public address. Stores on private or loopback addresses are refused unless the host allows them, and redirects are not followed.",
			"Magento does not record delivery: an order is shipped once the store has shipped it; the carrier's own page says whether it arrived.",
		},
	},
	WooCommerce: {
		Name:  WooCommerce,
		Title: "WooCommerce",
		OAuth: false,
		Offers: map[string][]string{
			KindShop: {CapOrders},
		},
		Limits: []string{
			"Read-only: needs a REST API key with Read permission (WooCommerce > Settings > Advanced > REST API), and sends only GET requests. WooCommerce can't tell us a key's permission, so a Read/Write key is not refused, but it is never used to change anything.",
			"Orders only: stock and customer look-ups are not built for WooCommerce.",
			"Tracking numbers come from the WooCommerce Shipment Tracking extension when it is installed; without it an order has a status but no tracking.",
			"WooCommerce does not record delivery: completed means the shop marked it done (shipped).",
			"The shop must be on HTTPS at a public address. Shops on private or loopback addresses are refused unless the host allows them, and redirects are not followed: give the address the shop answers on.",
		},
	},
	Shopify: {
		Name:  Shopify,
		Title: "Shopify",
		OAuth: false,
		Offers: map[string][]string{
			KindShop: {CapOrders},
		},
		Limits: []string{
			"Read-only: needs an app the store owner creates for their own store in Shopify's Dev Dashboard with only the read_orders scope and access to customer data, or an Admin API token from a custom app made in the store admin before 2026. Only queries are sent, and a token with any write scope is refused.",
			"Orders only: stock and customer look-ups are not built for Shopify.",
			"Without the read_all_orders scope, Shopify shows only orders from the last 60 days.",
			"Tracking comes from the order's fulfillments: carrier, number and link as the shop or its shipping app recorded them.",
			"A public Shopify app (one install link for every store) needs Shopify's app review and is not built.",
		},
	},
}

// NeedsFor returns the capabilities a set of nodes needs, per profile kind,
// sorted and without duplicates. Unknown node ids are returned in unknown.
func NeedsFor(nodeIDs ...string) (needs map[string][]string, unknown []string) {
	set := map[string]map[string]bool{}
	for _, id := range nodeIDs {
		n, ok := NodeNeeds[id]
		if !ok {
			unknown = append(unknown, id)
			continue
		}
		if set[n.Kind] == nil {
			set[n.Kind] = map[string]bool{}
		}
		set[n.Kind][n.Capability] = true
	}
	needs = make(map[string][]string, len(set))
	for k, caps := range set {
		for c := range caps {
			needs[k] = append(needs[k], c)
		}
		sort.Strings(needs[k])
	}
	return needs, unknown
}
