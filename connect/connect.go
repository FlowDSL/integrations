// Package connect is the contract between these nodes and the host that runs
// them. Nodes never store credentials: the host keeps each account as a
// profile (profiles/*.schema.json), encrypted as it sees fit, and resolves it
// for a node at run time.
package connect

import (
	"context"
	"errors"
)

// Provider names, as in the profiles' "provider" enum.
const (
	Microsoft365 = "microsoft-365"
	Google       = "google"
	IMAPSMTP     = "imap-smtp"
	WooCommerce  = "woocommerce"
	Shopify      = "shopify"
	PrestaShop   = "prestashop"
	Telegram     = "telegram"
	Slack        = "slack"
	Magento      = "magento"
	Stripe       = "stripe"
	HubSpot      = "hubspot"
	Xero         = "xero"
)

// Account is a resolved mail-account, calendar-account, shop-account,
// chat-account, spreadsheet-account or crm-account profile. Secret fields
// (AccessToken, RefreshToken, Password, APISecret, TokenSecret, BotToken) must
// never be logged, put in a packet or returned to a flow.
type Account struct {
	ProfileID string
	Kind      string // "mail-account", "calendar-account", "shop-account", "chat-account", "spreadsheet-account", "crm-account", "billing-account" or "accounting-account"
	Provider  string
	Address   string
	TenantID  string
	Scopes    []string

	// AccessToken is also a Stripe restricted key (rk_live_… or rk_test_…)
	// on a billing-account (kind "billing-account"): read-only, never a
	// secret key (package stripe).
	AccessToken  string
	RefreshToken string

	IMAPHost, SMTPHost string
	IMAPPort, SMTPPort int
	Security           string // "tls" or "starttls"
	Username, Password string

	// Shop accounts (shop-account). StoreURL is the shop's HTTPS address:
	// https://example.com for WooCommerce and PrestaShop,
	// https://<name>.myshopify.com for Shopify. APIKey and APISecret are a WooCommerce REST API key's consumer
	// key and secret, or a Shopify Dev Dashboard app's client id and secret
	// (the provider gets a token with the client credentials grant). A
	// Shopify app created in the store admin before 2026 has a fixed Admin
	// API access token instead: AccessToken, with no APIKey or APISecret.
	StoreURL          string
	APIKey, APISecret string
	// StoreCode picks one store where the shop has several: PrestaShop's
	// multistore shop id (id_shop, digits), or Magento's store view code.
	// Empty means the shop the address answers for (Magento: the default
	// store view). A PrestaShop Webservice key is APIKey, with no APISecret.
	StoreCode string
	// TimeZone is the shop's IANA time zone, for providers whose dates carry
	// none (PrestaShop). Empty means UTC.
	TimeZone string
	// Magento: an Integration's four keys are APIKey (consumer key),
	// APISecret (consumer secret), AccessToken and TokenSecret (access
	// token secret), used to sign requests (OAuth 1.0a).
	TokenSecret string

	// chat-account (Telegram): the bot that sends, the chat it sends to and,
	// optionally, a self-hosted Bot API server (empty: api.telegram.org).
	// Slack: BotToken is the app's bot token (xoxb-) and ChatID the channel
	// or the owner's member id (a direct message from the app), or
	// WebhookURL an incoming webhook for one channel. Microsoft Teams
	// (provider microsoft-365): AccessToken is the owner's, and ChatID is a
	// channel of TeamID, or a chat when TeamID is empty.
	BotToken   string
	ChatID     string
	APIURL     string
	WebhookURL string
	TeamID     string

	// spreadsheet-account (Google Sheets): the ids of the spreadsheets the
	// owner picked for this account in the provider's file picker. The host
	// records them from the picker's answer; nobody types them. A node
	// refuses any spreadsheet that is not in this list, whatever the token
	// could open.
	Files []string

	// crm-account (HubSpot): AccessToken is the key the owner pasted (a
	// service key, or an older private app's access token). AccountID is the
	// CRM account's own id (HubSpot's hub id), which the host learns when it
	// checks the key; Region is where the CRM account is hosted ("na1",
	// "eu1", …), from the key's prefix. Neither is secret. APIURL, when set,
	// replaces the provider's API address (tests, a regional address).
	AccountID string
	Region    string

	// accounting-account (Xero): AccessToken is the owner's OAuth access
	// token, refreshed by the host. TenantID is the one organisation the
	// connection reads (Xero's tenantId, sent as xero-tenant-id); Address is
	// its name, for people. APIURL, when set, replaces the provider's API
	// address (tests).
}

// Credentials is implemented by the host. A node calls Account with the
// profile id from its "account" setting.
type Credentials interface {
	// Account returns the profile with a usable access token. The host
	// refreshes OAuth tokens before returning them.
	Account(ctx context.Context, profileID string) (Account, error)

	// Invalid tells the host the provider rejected the account (revoked or
	// expired consent, changed password). The host marks it as needing
	// reconnection and tells the owner.
	Invalid(ctx context.Context, profileID string, reason error) error
}

// Cursors is implemented by the host. mail-new reads a cursor before polling
// and the host commits the returned one only after the run has handled the
// messages, so a crash never loses or repeats an email.
type Cursors interface {
	Get(ctx context.Context, profileID, folder string) (string, error)
}

// ErrNeedsReconnect means the owner has to connect the account again.
var ErrNeedsReconnect = errors.New("account needs reconnecting")

// ErrNotApproved is returned by nodes that send in the owner's name when a
// packet carries no approval.
var ErrNotApproved = errors.New("send refused: no approval from the account owner")
