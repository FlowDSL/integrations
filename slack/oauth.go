package slack

import (
	"context"
	"net/url"
	"strings"
)

// App is a host's Slack app: what installing it needs.
type App struct {
	ClientID string
	// ClientSecret is a secret: never logged, never in an error.
	ClientSecret string
	// RedirectURL must be one of the app's redirect URLs, on HTTPS.
	RedirectURL string
	// AuthorizeURL defaults to DefaultAuthorizeURL (tests point it elsewhere).
	AuthorizeURL string
}

// InstallURL is where to send the person to install the app with scopes (bot
// scopes only). state is the host's one-time value, checked on the way back.
func (a App) InstallURL(state string, scopes []string) string {
	base := a.AuthorizeURL
	if base == "" {
		base = DefaultAuthorizeURL
	}
	v := url.Values{
		"client_id":    {a.ClientID},
		"scope":        {strings.Join(scopes, ",")},
		"redirect_uri": {a.RedirectURL},
		"state":        {state},
	}
	return base + "?" + v.Encode()
}

// Webhook is the incoming webhook an install made for the channel the person
// picked (scope incoming-webhook).
type Webhook struct {
	// URL is a secret: anyone holding it can post to the channel.
	URL       string `json:"url"`
	Channel   string `json:"channel"`
	ChannelID string `json:"channel_id"`
	// ConfigurationURL is the page in Slack where the webhook can be
	// removed.
	ConfigurationURL string `json:"configuration_url"`
}

// Install is the result of an install (oauth.v2.access).
type Install struct {
	AppID string
	// TeamID and TeamName are the workspace's.
	TeamID, TeamName string
	// EnterpriseID is set for an Enterprise Grid org install.
	EnterpriseID string
	// BotToken (xoxb-…) is a secret. It is the same for everyone who installs
	// the app in one workspace; it doesn't expire unless the app turned on
	// token rotation (which this package doesn't support).
	BotToken  string
	BotUserID string
	// Scopes are the bot scopes the app now holds in the workspace: what was
	// asked for now and in earlier installs there.
	Scopes []string
	// UserID is the member id of the person who installed it.
	UserID string
	// Webhook is set when the install asked for incoming-webhook.
	Webhook *Webhook
}

// Exchange finishes an install: it trades the code Slack sent to the
// redirect URL for the app's token in that workspace (oauth.v2.access).
func (c *Client) Exchange(ctx context.Context, app App, code string) (Install, error) {
	if app.ClientID == "" || app.ClientSecret == "" {
		return Install{}, &Error{Method: "oauth.v2.access", Code: "no client credentials"}
	}
	form := url.Values{
		"client_id":     {app.ClientID},
		"client_secret": {app.ClientSecret},
		"code":          {code},
		"redirect_uri":  {app.RedirectURL},
	}
	var out struct {
		AppID       string `json:"app_id"`
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		Scope       string `json:"scope"`
		BotUserID   string `json:"bot_user_id"`
		Team        struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"team"`
		Enterprise *struct {
			ID string `json:"id"`
		} `json:"enterprise"`
		AuthedUser struct {
			ID string `json:"id"`
		} `json:"authed_user"`
		IncomingWebhook *Webhook `json:"incoming_webhook"`
		RefreshToken    string   `json:"refresh_token"`
	}
	if err := c.call(ctx, "oauth.v2.access", nil, form, "", &out); err != nil {
		return Install{}, err
	}
	if out.AccessToken == "" || out.TokenType != "bot" {
		return Install{}, &Error{Method: "oauth.v2.access", Code: "no bot token in the reply"}
	}
	if out.RefreshToken != "" {
		// Token rotation turned on for the app: the bot token would expire
		// in 12 hours and nothing here refreshes it.
		return Install{}, &Error{Method: "oauth.v2.access", Code: "token rotation is on for the app; turn it off"}
	}
	in := Install{
		AppID: out.AppID, TeamID: out.Team.ID, TeamName: out.Team.Name,
		BotToken: out.AccessToken, BotUserID: out.BotUserID, UserID: out.AuthedUser.ID,
		Webhook: out.IncomingWebhook,
	}
	if out.Enterprise != nil {
		in.EnterpriseID = out.Enterprise.ID
	}
	for _, s := range strings.Split(out.Scope, ",") {
		if s = strings.TrimSpace(s); s != "" {
			in.Scopes = append(in.Scopes, s)
		}
	}
	if in.Webhook != nil && !ValidWebhookURL(in.Webhook.URL) {
		return Install{}, &Error{Method: "oauth.v2.access", Code: "the webhook is not on " + WebhookHost}
	}
	return in, nil
}

// ValidWebhookURL reports whether u is a Slack incoming webhook:
// https://hooks.slack.com/services/…, with no user info, port or query. A
// host sends a message only to such a URL, so a stored value can never point
// a request at another host.
func ValidWebhookURL(u string) bool {
	p, err := url.Parse(u)
	return err == nil && p.Scheme == "https" && p.Host == WebhookHost && p.User == nil &&
		strings.HasPrefix(p.Path, "/services/") && len(p.Path) > len("/services/") && p.RawQuery == "" && p.Fragment == ""
}
