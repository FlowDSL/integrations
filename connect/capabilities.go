package connect

import "sort"

// Profile kinds a node's "account" setting asks for (x-profile-kind).
const (
	KindMail     = "mail-account"
	KindCalendar = "calendar-account"
	KindShop     = "shop-account"
	KindChat     = "chat-account"
	// KindBilling is a billing account read with a key the owner makes:
	// invoices, customers, payments, refunds and disputes (Stripe).
	KindBilling = "billing-account"
	KindCRM     = "crm-account"
	// KindSpreadsheet is a spreadsheet account: a sign-in that reaches only
	// the spreadsheets the owner picked (Google: drive.file and the Google
	// Picker). A connection of its own, not a grant on the owner's mail or
	// calendar account, so its token never carries mail or calendar access.
	KindSpreadsheet = "spreadsheet-account"
	// KindAccounting is an accounting system's books for one organisation:
	// sales invoices, bills, contacts and payments (Xero). Connected by
	// signing in with the provider; one connection reads one organisation.
	KindAccounting = "accounting-account"
	// KindFileStore is a folder on a file server or in a bucket the owner
	// picked when connecting (SFTP, S3-compatible storage). Nodes reach only
	// files inside that folder (connect.Account.Root).
	KindFileStore = "file-store"
)

// Capability words. A flow lists the ones it needs on each account
// (x-marketplace.connections.<name>.needs); a provider offers a set per
// profile kind. A host binds any of the owner's accounts whose kind matches
// and whose provider offers every word the flow needs, so one account serves
// every flow that asks for its kind.
const (
	CapRead     = "read"     // mail-new, mail-get-thread, mail-list-recent, mail-list
	CapLabel    = "label"    // mail-label
	CapMove     = "move"     // mail-move, mail-batch (a flow whose batch labels or drafts declares label and draft too)
	CapDraft    = "draft"    // mail-draft
	CapSend     = "send"     // mail-send, mail-forward, calendar-respond: always with the owner's approval
	CapFreeBusy = "freebusy" // calendar-freebusy
	CapWrite    = "write"    // calendar-create-event, calendar-update-event: always with the owner's approval (create invites the attendees; update refuses events with guests); calendar-find-events: finds only events a flow made, for a flow that changes them
	CapEvents   = "events"   // calendar-list-events: the owner's own events with titles and guests, never changes them; private events as times only
	CapOrders   = "orders"   // shop-order-lookup, shop-invoice-lookup: a buyer's own orders, tracking and invoices, never change them
	CapReports  = "reports"  // shop-orders-review, shop-stock-low, shop-sales-summary, shop-returns-list, shop-company-accounts and the wave-2 reads (shop-shipping-digest, shop-refunds-list, shop-slow-movers, shop-catalog-gaps, shop-coupon-check, shop-carts-left, shop-order-pace) and the wave-3 reads (shop-risky-orders, shop-product-texts, shop-product-images): the owner's own reads, never change anything
	// Store writes and the price read (docs/15 §3 of UseCoded/coded). Each
	// write waits for the owner's OK; read and write access are separate
	// words, so an installation that only reads never holds write access.
	CapPrices        = "prices"         // shop-prices-read: the products' prices, never change them
	CapOrdersWrite   = "orders-write"   // shop-order-cancel, shop-order-hold: always with the owner's approval; never refunds
	CapProductsWrite = "products-write" // shop-product-texts-update, shop-image-alt-update: always with the owner's approval
	CapPricesWrite   = "prices-write"   // shop-prices-update: always with the owner's approval
	// CapNotify messages the chat the owner linked: themselves, or a group
	// they added the bot to. It speaks as the bot, never as the person.
	CapNotify = "notify" // telegram-send, slack-send, teams-send
	// Spreadsheet accounts: reading rows and adding rows are separate
	// words, so an installation that only reads never holds the write.
	CapRows       = "rows"        // sheets-read-rows: rows of a sheet the owner picked, never changes them
	CapRowsAppend = "rows-append" // sheets-append-row: adds one row to a sheet the owner picked; never changes or deletes a row
	// CRM (crm-account): the owner's contacts, companies and deals. Reads
	// never change anything; each write waits for the owner's OK, and read
	// and write access are separate words, as for shops.
	CapContacts      = "contacts"       // crm-contact-find: one contact by email
	CapCompanies     = "companies"      // crm-company-find: companies by web domain
	CapDeals         = "deals"          // crm-open-deals: a contact's open deals
	CapContactsWrite = "contacts-write" // crm-contact-save: always with the owner's approval; never deletes or merges
	CapNotesWrite    = "notes-write"    // crm-note-add: always with the owner's approval
	// CapBilling reads a billing account: billing-invoices,
	// billing-customer-find, billing-payments-recent, billing-refunds-list,
	// billing-payment-failures,
	// billing-disputes-open. There is no billing write: nothing creates,
	// changes, refunds, pays, cancels or sends anything, so no money moves.
	CapBilling = "billing"
	// Accounting (accounting-account): read-only words, one per kind of
	// record, so an installation's consent asks only for what its steps read.
	// There is no accounting write: nothing creates, approves, changes,
	// pays, voids, emails or deletes anything in the books. CapContacts
	// ("contacts") is the accounting contacts' word too.
	CapInvoices = "invoices" // accounting-invoices: sales invoices, with the customer's email
	CapBills    = "bills"    // accounting-bills: bills to pay
	CapPayments = "payments" // accounting-payments: payments received or made

	// File stores (file-store, ADR-022 in coded): each is consented
	// separately. CapList: file-new lists the picked folder for new files.
	// CapFileRead: file-read reads one file. CapSave: file-save adds a new
	// file the flow made to a folder the owner picked in the flow's
	// settings, never replacing one. CapWrite (shared with calendars):
	// file-write writes a file the run names, and may replace one, always
	// with the owner's approval. Nothing moves or deletes a file.
	CapList     = "list"
	CapFileRead = "read"
	CapSave     = "save"
)

// OAuthKind reports whether accounts of kind are connected by signing in with
// a provider, so their nodes need permission scopes (oauth.ScopeTable) on
// every OAuth provider that signs in for the kind (SignsInFor). A
// chat-account is linked (Telegram: the owner presses Start on a bot; Slack:
// the owner installs an app): no scopes, except where a node sends through an
// OAuth provider's own account (teams-send on microsoft-365), whose scope
// table lists it (see NodeProviders).
func OAuthKind(kind string) bool {
	return kind == KindMail || kind == KindCalendar || kind == KindSpreadsheet || kind == KindAccounting
}

// NodeProviders lists, for a node that only some providers implement, which
// ones. A node not listed works on every provider that offers its kind and
// capability (the mail and calendar nodes).
var NodeProviders = map[string][]string{
	"flowdsl/telegram-send": {Telegram},
	"flowdsl/slack-send":    {Slack},
	"flowdsl/teams-send":    {Microsoft365},
}

// Implements reports whether provider can run the node id: true for a node
// that every provider of its kind runs, else only for the providers
// NodeProviders names.
func Implements(provider, id string) bool {
	ps, ok := NodeProviders[id]
	return !ok || contains(ps, provider)
}

// Need is the profile kind and capability a node needs on its account.
type Need struct {
	Kind       string
	Capability string
}

// NodeNeeds maps every node in this repository to what it needs.
var NodeNeeds = map[string]Need{
	"flowdsl/mail-new":                  {KindMail, CapRead},
	"flowdsl/mail-get-thread":           {KindMail, CapRead},
	"flowdsl/mail-list-recent":          {KindMail, CapRead},
	"flowdsl/mail-list":                 {KindMail, CapRead},
	"flowdsl/mail-batch":                {KindMail, CapMove},
	"flowdsl/mail-label":                {KindMail, CapLabel},
	"flowdsl/mail-move":                 {KindMail, CapMove},
	"flowdsl/mail-draft":                {KindMail, CapDraft},
	"flowdsl/mail-send":                 {KindMail, CapSend},
	"flowdsl/mail-forward":              {KindMail, CapSend},
	"flowdsl/calendar-freebusy":         {KindCalendar, CapFreeBusy},
	"flowdsl/calendar-create-event":     {KindCalendar, CapWrite},
	"flowdsl/calendar-respond":          {KindCalendar, CapSend},
	"flowdsl/calendar-list-events":      {KindCalendar, CapEvents},
	"flowdsl/calendar-find-events":      {KindCalendar, CapWrite},
	"flowdsl/calendar-update-event":     {KindCalendar, CapWrite},
	"flowdsl/shop-order-lookup":         {KindShop, CapOrders},
	"flowdsl/shop-orders-review":        {KindShop, CapReports},
	"flowdsl/shop-stock-low":            {KindShop, CapReports},
	"flowdsl/shop-sales-summary":        {KindShop, CapReports},
	"flowdsl/shop-returns-list":         {KindShop, CapReports},
	"flowdsl/shop-company-accounts":     {KindShop, CapReports},
	"flowdsl/telegram-send":             {KindChat, CapNotify},
	"flowdsl/slack-send":                {KindChat, CapNotify},
	"flowdsl/teams-send":                {KindChat, CapNotify},
	"flowdsl/shop-shipping-digest":      {KindShop, CapReports},
	"flowdsl/shop-refunds-list":         {KindShop, CapReports},
	"flowdsl/shop-invoice-lookup":       {KindShop, CapOrders},
	"flowdsl/shop-slow-movers":          {KindShop, CapReports},
	"flowdsl/shop-catalog-gaps":         {KindShop, CapReports},
	"flowdsl/shop-coupon-check":         {KindShop, CapReports},
	"flowdsl/shop-carts-left":           {KindShop, CapReports},
	"flowdsl/shop-order-pace":           {KindShop, CapReports},
	"flowdsl/shop-risky-orders":         {KindShop, CapReports},
	"flowdsl/shop-product-texts":        {KindShop, CapReports},
	"flowdsl/shop-product-images":       {KindShop, CapReports},
	"flowdsl/shop-prices-read":          {KindShop, CapPrices},
	"flowdsl/shop-order-cancel":         {KindShop, CapOrdersWrite},
	"flowdsl/shop-order-hold":           {KindShop, CapOrdersWrite},
	"flowdsl/shop-product-texts-update": {KindShop, CapProductsWrite},
	"flowdsl/shop-image-alt-update":     {KindShop, CapProductsWrite},
	"flowdsl/shop-prices-update":        {KindShop, CapPricesWrite},
	"flowdsl/billing-invoices":          {KindBilling, CapBilling},
	"flowdsl/billing-customer-find":     {KindBilling, CapBilling},
	"flowdsl/billing-payments-recent":   {KindBilling, CapBilling},
	"flowdsl/billing-refunds-list":      {KindBilling, CapBilling},
	"flowdsl/billing-payment-failures":  {KindBilling, CapBilling},
	"flowdsl/billing-disputes-open":     {KindBilling, CapBilling},
	"flowdsl/crm-contact-find":          {KindCRM, CapContacts},
	"flowdsl/crm-company-find":          {KindCRM, CapCompanies},
	"flowdsl/crm-open-deals":            {KindCRM, CapDeals},
	"flowdsl/crm-contact-save":          {KindCRM, CapContactsWrite},
	"flowdsl/crm-note-add":              {KindCRM, CapNotesWrite},
	"flowdsl/sheets-read-rows":          {KindSpreadsheet, CapRows},
	"flowdsl/sheets-append-row":         {KindSpreadsheet, CapRowsAppend},
	"flowdsl/accounting-invoices":       {KindAccounting, CapInvoices},
	"flowdsl/accounting-bills":          {KindAccounting, CapBills},
	"flowdsl/accounting-contact-find":   {KindAccounting, CapContacts},
	"flowdsl/accounting-payments":       {KindAccounting, CapPayments},
	"flowdsl/file-new":                  {KindFileStore, CapList},
	"flowdsl/file-read":                 {KindFileStore, CapFileRead},
	"flowdsl/file-save":                 {KindFileStore, CapSave},
	"flowdsl/file-write":                {KindFileStore, CapWrite},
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
	// Pending lists capabilities per profile kind that are built and tested
	// but wait for the provider's own review before public use (a scope the
	// provider must approve). Covers ignores them: a host offers them only
	// after the review, with WithPending.
	Pending map[string][]string
	// Limits says, in plain sentences, what this provider does differently
	// or can't do, so a host can tell the owner before they connect.
	Limits []string
}

// WithPendingFor returns the provider with only the named Pending
// capabilities of kind offered too, so a host can turn on one pending
// capability without the others (e.g. Google Sheets without adding events
// to Google Calendar). Names that are not Pending for kind are ignored.
func (p ProviderInfo) WithPendingFor(kind string, caps ...string) ProviderInfo {
	var on []string
	for _, c := range caps {
		if contains(p.Pending[kind], c) {
			on = append(on, c)
		}
	}
	if len(on) == 0 {
		return p
	}
	offers := make(map[string][]string, len(p.Offers)+1)
	for k, cs := range p.Offers {
		offers[k] = append([]string(nil), cs...)
	}
	pending := make(map[string][]string, len(p.Pending))
	for k, cs := range p.Pending {
		for _, c := range cs {
			if k == kind && contains(on, c) {
				if !contains(offers[k], c) {
					offers[k] = append(offers[k], c)
				}
				continue
			}
			pending[k] = append(pending[k], c)
		}
	}
	p.Offers, p.Pending = offers, pending
	return p
}

// WithPending returns the provider with its Pending capabilities offered
// too: for a host whose app the provider has approved for them (or for
// test users while it reviews).
func (p ProviderInfo) WithPending() ProviderInfo {
	if len(p.Pending) == 0 {
		return p
	}
	offers := make(map[string][]string, len(p.Offers)+len(p.Pending))
	for k, caps := range p.Offers {
		offers[k] = append([]string(nil), caps...)
	}
	for k, caps := range p.Pending {
		for _, c := range caps {
			if !contains(offers[k], c) {
				offers[k] = append(offers[k], c)
			}
		}
	}
	p.Offers, p.Pending = offers, nil
	return p
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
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

// SignsInFor reports whether the provider has kind at all, offered or
// pending: a node of that kind needs scopes on it when it is an OAuth kind.
func (p ProviderInfo) SignsInFor(kind string) bool {
	_, offered := p.Offers[kind]
	_, pending := p.Pending[kind]
	return offered || pending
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
			KindCalendar: {CapFreeBusy, CapWrite, CapSend, CapEvents},
		},
		// Posting to Microsoft Teams (teams-send) asks for ChannelMessage.Send
		// or ChatMessage.Send on top of the mail scopes. Built and tested, but
		// Microsoft lets people in other organisations consent to it only for
		// an app from a verified publisher, so a host offers it with
		// WithPending once its app registration is verified.
		Pending: map[string][]string{KindChat: {CapNotify}},
		Limits: []string{
			"Reading events covers the calendars the person owns; calendars shared with them are not read.",
			"Labels are Outlook categories; a new category is set on the message but not added to the mailbox's category list.",
			"Work and school accounts may need an administrator to approve the app first.",
			"Microsoft Teams: work and school accounts only (Graph doesn't post to Teams for personal accounts). A message is posted as the person who connected the account, never as a bot, to a channel of a team they are in or a group chat they are in. Graph can't post to the person's own chat with themselves.",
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
		// Adding events needs calendar.events, a sensitive scope Google
		// reviews on its own: built and tested, offered once Google approves.
		// Reading events needs calendar.events.readonly, also sensitive:
		// built and tested, offered once Google approves it.
		// Google Sheets (a spreadsheet-account on drive.file and the Google
		// Picker) is built and tested against a fake Sheets API; drive.file
		// is not on a host's consent screen until the host adds it and sets
		// up the Picker, so it stays pending until the host turns it on
		// (WithPendingFor).
		Pending: map[string][]string{KindCalendar: {CapWrite, CapEvents}, KindSpreadsheet: {CapRows, CapRowsAppend}},
		Limits: []string{
			"Google Calendar gives free/busy; adding events and reading events wait for Google's review of the calendar.events and calendar.events.readonly permissions, and answering invitations is not built. Reading events covers the calendars the person owns, named one by one (\"all my calendars\" needs the calendar-list permission, not asked for). Busy times come without tentative or out-of-office status.",
			"Gmail has labels, not folders: a move adds the label and takes the message out of the inbox; other labels stay. Archive only leaves the inbox.",
			"Reply drafts don't quote the original message (Gmail shows the thread above it).",
			"Forwards attach the original message whole (as a .eml attachment) rather than quoting it inline.",
			"Gmail's read, modify and compose scopes are restricted: until Google's verification and security assessment are done, only test users added to the Google Cloud project can connect.",
			"New mail is checked by polling the history API; Pub/Sub push (mail.Pusher) can only wake that poll sooner, it never carries mail.",
			"Google Sheets is a connection of its own (drive.file): it reaches only the spreadsheets the person picks in the Google Picker, never their other files, mail or calendar. Picking another spreadsheet later adds it; nothing is searched or listed.",
			"Sheets reads at most 1,000 rows and 100 columns at a time, as the sheet shows them (never formulas). A new row is added after the sheet's table; text is written as text, never as a formula. Rows are never changed or deleted.",
			"Google allows about 60 Sheets reads and 60 writes a minute per person for one app; above that it answers 429 and the node waits and retries.",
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
	WooCommerce: {
		Name:  WooCommerce,
		Title: "WooCommerce",
		OAuth: false,
		Offers: map[string][]string{
			KindShop: {CapOrders},
		},
		Limits: []string{
			"Needs a REST API key with Read permission (WooCommerce > Settings > Advanced > REST API). Only GET requests are ever sent; WooCommerce can't tell us a key's permission, so a Read/Write key is not refused, but it is never used to change anything.",
			"The shop must be on HTTPS, at a public address. Redirects are not followed: give the address the shop answers on.",
			"Tracking numbers come from the WooCommerce Shipment Tracking extension when it is installed; without it an order has a status but no tracking.",
			"Orders are found by order number, or by the customer's billing email. An order whose billing email is not the sender's is never shown.",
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
			"Needs an app the store owner creates for their own store in Shopify's Dev Dashboard with the read_orders scope only and access to customer data, or an Admin API token from a custom app made in the store admin before 2026. A token with any write scope is refused.",
			"Without the read_all_orders scope, Shopify shows only orders from the last 60 days.",
			"Tracking comes from the order's fulfillments: carrier, number and link as the shop or its shipping app recorded them.",
			"Orders are found by order number, or by the order's email. An order whose email is not the sender's is never shown.",
		},
	},
	PrestaShop: {
		Name:  PrestaShop,
		Title: "PrestaShop",
		OAuth: false,
		Offers: map[string][]string{
			KindShop: {CapOrders, CapReports},
		},
		Limits: []string{
			"Needs a Webservice key the shop owner makes (Advanced Parameters > Webservice), with View (GET) ticked only on the resources the automations read. Only GET requests are ever sent; a key that may also change things is not refused, but nothing is ever changed with it.",
			"The shop must be on HTTPS, at a public address. Redirects are not followed: give the address the shop answers on. Without friendly URLs the client uses /webservice/dispatcher.php.",
			"Multistore: one connection reads one shop (its id_shop). Never all shops at once.",
			"Orders are found by order reference or number, or by the customer's account email. An order whose customer email is not the sender's is never shown.",
			"Tracking comes from the order's carrier record (tracking number) and the carrier's tracking link.",
			"Merchandise returns are read from order_returns, which not every PrestaShop version exposes; without it the returns list is empty and says so.",
		},
	},
	Telegram: {
		Name:  Telegram,
		Title: "Telegram",
		OAuth: false,
		Offers: map[string][]string{
			KindChat: {CapNotify},
		},
		Limits: []string{
			"Messages go through Telegram's servers. Telegram does not say where it keeps a bot's chats, so a host that keeps data in one region must say so before the owner links a chat.",
			"The chat is linked by the owner pressing Start on the bot (a one-time deep link the host makes); a bot can't write first to someone who never started it.",
			"Sends only: replies typed in the chat are not read by the node.",
			"Text only, with a bold title and one link button. A long text becomes up to 4 messages of 4096 characters; the rest is cut.",
			"Telegram asks bots to send no more than about one message a second to a chat and 30 a second overall; above that it answers 429 and the node retries later.",
			"If the owner blocks the bot, sending fails and the host is told the chat needs linking again.",
		},
	},
	Slack: {
		Name:  Slack,
		Title: "Slack",
		OAuth: false,
		Offers: map[string][]string{
			KindChat: {CapNotify},
		},
		Limits: []string{
			"The owner installs the host's Slack app in their workspace. A direct message needs the chat:write scope and comes from the app; a channel is picked on Slack's own install screen (the incoming-webhook scope) and gets the messages through that channel's webhook.",
			"Messages go through Slack's servers and stay in the workspace under its own retention settings.",
			"Sends only: replies in Slack are not read.",
			"Text only, with a title and one link button. A long text becomes up to 4 blocks of 3000 characters; the rest is cut.",
			"Slack allows about one message a second to a channel; above that it answers 429 and the node retries later.",
			"If the app is removed, the channel is archived or the webhook is turned off, sending fails and the host is told the chat needs linking again.",
		},
	},
	Magento: {
		Name:  Magento,
		Title: "Magento Open Source / Adobe Commerce",
		OAuth: false,
		Offers: map[string][]string{
			KindShop: {CapOrders},
		},
		Limits: []string{
			"Needs an Integration the store owner creates in the Magento admin (System > Extensions > Integrations) with Resource Access set to Custom and only the resources its flows need ticked; its four keys sign every request (OAuth 1.0a, HMAC-SHA256). Reads are GET requests (the price read is a POST that changes nothing).",
			"Writes are few and named: cancel or hold an order, save a product's texts or an image's alt text, save base or special prices. Each is sent only by its own node, after the owner's OK, and only when the Integration has its resource ticked (Magento_Sales::cancel, Magento_Sales::hold, Magento_Catalog::products, Magento_Catalog::catalog). Nothing refunds, invoices, ships or changes a customer.",
			"Magento has no read-only permission for shipments: the resource that lets the connector read tracking (Magento_Sales::shipment) also lets the keys add shipments. Without it, orders are found but come without tracking.",
			"The order number must be written in full (000000145, not 145): Magento numbers orders per store view and pads them with zeros.",
			"Magento records no delivery: an order is shipped once the store has shipped it; the carrier's page says whether it arrived.",
			"Adobe Commerce as a Cloud Service (SaaS) signs in through Adobe IMS instead of an Integration and is not supported. Adobe I/O Events and Commerce webhooks are not used.",
			"The store must be on HTTPS at a public address, on the standard port. Redirects are not followed: give the address the store answers on (with /index.php if its addresses have it).",
		},
	},
	Stripe: {
		Name:  Stripe,
		Title: "Stripe",
		OAuth: false,
		Offers: map[string][]string{
			KindBilling: {CapBilling},
		},
		Limits: []string{
			"Needs a restricted key (rk_live_ or rk_test_) the account owner makes in the Stripe Dashboard (Developers > API keys > Create restricted key) with Read on Charges, Customers, Disputes and Invoices and None on everything else. A secret key (sk_) or publishable key (pk_) is refused.",
			"Read-only by rule: there is no node that creates, changes, refunds, pays, cancels or sends anything in Stripe, so no money moves through a flow. Before the key is saved, the host asks Stripe to change objects that don't exist (an update with no fields); a key that Stripe doesn't refuse for want of permission is not accepted.",
			"Stripe tells a key nothing about its own permissions; only the write permissions the check tests (customers, invoices, charges and refunds, payment intents, disputes, payouts, transfers, subscriptions, credit notes, payment links, setup intents, payment methods) are proved absent.",
			"Test-mode and sandbox keys (rk_test_) read test data; every answer says whether it is live, and a flow never mixes test data into real messages.",
			"Card and bank details, addresses, phone numbers, metadata, descriptions, receipt links and dispute evidence are never read into a flow. An invoice's payment page link is, for messages to that invoice's own customer.",
			"Stripe Connect is not used: one key reads one Stripe account, never its connected accounts.",
			"Customers are found by exact email. Stripe's email filter is case-sensitive; when it finds no one, Stripe's search (which ignores letter case, is not offered to businesses in India and can lag about a minute) is asked.",
		},
	},
	HubSpot: {
		Name:  HubSpot,
		Title: "HubSpot",
		OAuth: false,
		Offers: map[string][]string{
			KindCRM: {CapContacts, CapCompanies, CapDeals, CapContactsWrite, CapNotesWrite},
		},
		Limits: []string{
			"Needs a key the owner makes in their own HubSpot account: a service key (Development > Keys > Service keys), or the access token of a private app made before HubSpot stopped new ones in 2026. Making either needs a super admin or Developer tools access. Tick only the scopes the automations need; each node lists them (hubspot.Scopes). A key with any other scope, such as sensitive data, is refused.",
			"Reads a contact by email (names, company, job title, lifecycle stage, lead status), companies by web domain (name, domain, industry) and a contact's open deals (name, stage, amount, close date). Never phone numbers, addresses, notes, emails, files, custom properties or sensitive data.",
			"Writes only after the owner's OK: create a contact, or fill in or change the fields the owner saw; add a note to a contact or a deal. Never deletes, merges, assigns owners or changes a deal.",
			"A contact's field is only changed when it still holds what the owner saw; a field the owner did not see is only filled in when empty. Otherwise nothing is saved and the answer says so.",
			"HubSpot has no idempotency key: a note carries a short reference at its end, and the node looks for it on the contact or deal before adding the note again.",
			"HubSpot allows 100 requests per 10 seconds per key on Free and Starter (190 on Professional and Enterprise) and 5 searches per second per account; above that it answers 429 and the node retries later.",
			"The CRM account's data stays where HubSpot hosts it (US, EU and other regions); the host reads it from its own region and keeps only what a run needs.",
		},
	},
	Xero: {
		Name:  Xero,
		Title: "Xero",
		OAuth: true,
		// Nothing is offered until a host has registered a Xero app, run the
		// live test and turned the capabilities on (WithPendingFor): built and
		// tested against a fake Xero API (package xero, xerotest).
		Offers:  map[string][]string{},
		Pending: map[string][]string{KindAccounting: {CapInvoices, CapBills, CapContacts, CapPayments}},
		Limits: []string{
			"Signs in with Xero and asks only for read-only permissions (accounting.invoices.read, accounting.contacts.read, accounting.payments.read): never one that can change the books. Nothing is created, approved, changed, paid, voided, emailed or deleted in Xero.",
			"One connection reads one organisation. If Xero's screen grants several, you pick one and the others are disconnected at once.",
			"Reads sales invoices and bills (number, reference, contact, dates, amounts due and paid, status), contacts by email (name, email, customer or supplier) and payments (date, amount, invoice). Never line items, account codes, tax lines, attachments, notes, addresses, phone numbers, bank or tax details.",
			"Xero allows 60 requests a minute, 5 at a time and 5,000 a day per organisation (1,000 a day on Xero's Starter plan for the app). Over a minute's limit Xero answers 429 and the step is retried later; once the day's requests are used, the organisation's steps fail until Xero's day resets.",
			"A connection no automation uses for 60 days expires at Xero (its refresh token lapses) and needs connecting again.",
			"Xero keeps the books in the United States whatever region the host is in; the host reads them from its own region and keeps only what a run needs.",
		},
	},
	// File stores are built and tested against throwaway servers; a host
	// offers them (WithPending) once its isolated runner and the security
	// review ADR-022 asks for are done.
	SFTP: {
		Name:    SFTP,
		Title:   "SFTP server",
		OAuth:   false,
		Offers:  map[string][]string{},
		Pending: map[string][]string{KindFileStore: {CapList, CapFileRead, CapSave, CapWrite}},
		Limits: []string{
			"SFTP only (file transfer over SSH). No plain FTP, no FTPS, and no shell: the connector asks the server for the sftp subsystem and never runs a command.",
			"Signs in with a password or a private key. A key with a passphrase needs the passphrase too.",
			"The server's host key is pinned when the account is connected; the owner can type the fingerprint their provider shows, and a different key is refused. A server that later shows another key stops every run until the owner connects it again.",
			"Reaches only the folder picked when connecting and the folders inside it. Symbolic links are never followed: a link is skipped when listing and refused when reading or writing.",
			"New files are found by listing one folder (not its subfolders) and comparing modification times: a file copied in with an older time kept (scp -p, rsync -t) is not seen as new, and a file changed in place counts as new again. A file is picked up once it has not changed for a minute, so one still being uploaded waits.",
			"Reads and writes at most 1 MiB per file, as text (UTF-8) or base64. A folder with more than 5,000 entries is not listed.",
			"A file is written under a temporary name and renamed into place; nothing else is ever moved or deleted (a temporary file is removed if its write fails). A new file never replaces one already there; on a server whose rename replaces files (OpenSSH's doesn't), one added at the very same moment could be replaced. Replacing a file on purpose needs OpenSSH's posix-rename.",
			"The server must be at a public internet address.",
		},
	},
	S3: {
		Name:    S3,
		Title:   "S3-compatible storage",
		OAuth:   false,
		Offers:  map[string][]string{},
		Pending: map[string][]string{KindFileStore: {CapList, CapFileRead, CapSave, CapWrite}},
		Limits: []string{
			"Built for services that speak the S3 API with version 4 signatures over HTTPS (Amazon S3, Cloudflare R2, Backblaze B2, Wasabi, MinIO and others); tested against MinIO and rclone's S3 server only so far. One connection reaches one bucket, and only the prefix (folder) picked when connecting.",
			"Needs an access key the owner makes for this purpose, limited to that bucket (and prefix, where the service allows it): list and read for reading flows, write (PutObject) for flows that save files. A key with more rights is not refused, but nothing ever deletes, copies or changes the bucket's settings.",
			"New files are found by listing one folder (not its subfolders) and comparing upload times; a file uploaded again counts as new again.",
			"A new file is written only if no file has that name yet: coded checks first, and sends If-None-Match too. A service that ignores that header (rclone's S3 server does) can replace a file uploaded at the very same moment.",
			"Reads and writes at most 1 MiB per file, as text (UTF-8) or base64. A folder with more than 5,000 files is not listed.",
			"The service must be at a public internet address, over HTTPS. Redirects are not followed.",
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
