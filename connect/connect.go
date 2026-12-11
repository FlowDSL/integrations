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
	Magento      = "magento"
	WooCommerce  = "woocommerce"
	Shopify      = "shopify"
)

// Account is a resolved mail-account, calendar-account or shop-account
// profile. Secret fields (AccessToken, RefreshToken, Password, ConsumerKey,
// ConsumerSecret, TokenSecret) must never be logged, put in a packet or
// returned to a flow.
type Account struct {
	ProfileID string
	Kind      string // "mail-account", "calendar-account" or "shop-account"
	Provider  string
	Address   string
	TenantID  string
	Scopes    []string

	AccessToken  string
	RefreshToken string

	IMAPHost, SMTPHost string
	IMAPPort, SMTPPort int
	Security           string // "tls" or "starttls"
	Username, Password string

	// Shops (shop-account). BaseURL is the shop's own address, e.g.
	// https://shop.example.com; StoreCode picks a store view where the
	// shop has several (empty: the default). A Magento integration signs
	// with ConsumerKey/ConsumerSecret and AccessToken/TokenSecret (OAuth
	// 1.0a); the tokens don't expire, so there is nothing to refresh.
	// WooCommerce: ConsumerKey/ConsumerSecret are a REST API key's (Read
	// permission). Shopify: BaseURL is https://<store>.myshopify.com, and
	// ConsumerKey/ConsumerSecret are a Dev Dashboard app's client id and
	// secret (the provider gets a token with the client credentials grant),
	// or AccessToken is a fixed Admin API token from a custom app made in
	// the store admin before 2026.
	BaseURL                     string
	StoreCode                   string
	ConsumerKey, ConsumerSecret string
	TokenSecret                 string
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

// ErrNotAllowed means the account works but may not use what the node
// needs (a Magento integration without that resource ticked). The owner
// widens the account's access, or the flow goes without that part.
var ErrNotAllowed = errors.New("the connected account is not allowed to do this")
