package xero

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/flowdsl/integrations/oauth"
)

// The identity calls a host makes while connecting and disconnecting. The
// nodes never call them. Each takes the host's own HTTP client.

// ConnectionsURL lists the organisations a token reaches; ConnectionsURL +
// "/{id}" removes one.
const ConnectionsURL = "https://api.xero.com/connections"

// RevokeURL is oauth.XeroRevokeURL.
const RevokeURL = oauth.XeroRevokeURL

// TenantOrganisation is the tenant type of an accounting organisation (the
// other is a Xero Practice Manager practice).
const TenantOrganisation = "ORGANISATION"

// Connection is one organisation a token reaches.
type Connection struct {
	ID          string    `json:"id"`         // the connection: what a host removes
	TenantID    string    `json:"tenantId"`   // the organisation: xero-tenant-id
	TenantType  string    `json:"tenantType"` // ORGANISATION or PRACTICEMANAGER
	TenantName  string    `json:"tenantName"`
	AuthEventID string    `json:"authEventId"` // the consent that connected it last
	CreatedAt   time.Time `json:"-"`
	UpdatedAt   time.Time `json:"-"`
	Created     string    `json:"createdDateUtc"`
	Updated     string    `json:"updatedDateUtc"`
}

// Connections lists the organisations the access token reaches.
func Connections(ctx context.Context, h *http.Client, connectionsURL, accessToken string) ([]Connection, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, connectionsURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	resp, err := h.Do(req)
	if err != nil {
		return nil, fmt.Errorf("xero connections: %w", stripURL(err))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, &Error{Status: resp.StatusCode}
	}
	var list []Connection
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("xero connections: the answer is not what Xero sends: %w", err)
	}
	for i := range list {
		list[i].CreatedAt, list[i].UpdatedAt = createdAt(list[i].Created), createdAt(list[i].Updated)
	}
	return list, nil
}

func createdAt(s string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.9999999", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// RemoveConnection removes the app's access to one organisation (DELETE
// /connections/{id}). An organisation already removed (404) is not an
// error.
func RemoveConnection(ctx context.Context, h *http.Client, connectionsURL, accessToken, id string) error {
	if !IsID(id) {
		return fmt.Errorf("xero: connection id %q is not a Xero id", id)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, strings.TrimRight(connectionsURL, "/")+"/"+id, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := h.Do(req)
	if err != nil {
		return fmt.Errorf("xero remove connection: %w", stripURL(err))
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return &Error{Status: resp.StatusCode}
	}
	return nil
}

// Revoke revokes a refresh token, and with it the token set's access to
// its organisations. The client authenticates with HTTP Basic, as Xero's
// examples do. A token already revoked or expired (400) is not an error.
func Revoke(ctx context.Context, h *http.Client, revokeURL, clientID, clientSecret, refreshToken string) error {
	form := url.Values{"token": {refreshToken}, "token_type_hint": {"refresh_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, revokeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.SetBasicAuth(url.QueryEscape(clientID), url.QueryEscape(clientSecret))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := h.Do(req)
	if err != nil {
		return fmt.Errorf("xero revoke: %w", stripURL(err))
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusBadRequest {
		return &Error{Status: resp.StatusCode}
	}
	return nil
}

// AuthEventID reads the authentication_event_id claim of a Xero access
// token: the consent that issued it, which /connections names as each
// organisation's authEventId. The token is not verified: a host calls this
// only on a token it just received from Xero's token endpoint over TLS.
// Empty when the token has no such claim.
func AuthEventID(accessToken string) string {
	parts := strings.Split(accessToken, ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		AuthEventID string `json:"authentication_event_id"`
	}
	if json.Unmarshal(raw, &claims) != nil || !IsID(claims.AuthEventID) {
		return ""
	}
	return claims.AuthEventID
}

// ThisConsent returns the accounting organisations among list that the
// consent authEvent connected: those whose authEventId is authEvent. When
// authEvent is empty, or no organisation names it, it falls back to the
// organisations connected or connected again at or after since (the start
// of the sign-in), and fellBack is true. Practice Manager tenants are never returned.
func ThisConsent(list []Connection, authEvent string, since time.Time) (orgs []Connection, fellBack bool) {
	for _, c := range list {
		if c.TenantType == TenantOrganisation && authEvent != "" && strings.EqualFold(c.AuthEventID, authEvent) && IsID(c.TenantID) && IsID(c.ID) {
			orgs = append(orgs, c)
		}
	}
	if len(orgs) > 0 {
		return orgs, false
	}
	for _, c := range list {
		last := c.CreatedAt
		if c.UpdatedAt.After(last) {
			last = c.UpdatedAt
		}
		if c.TenantType == TenantOrganisation && !last.IsZero() && !last.Before(since) && IsID(c.TenantID) && IsID(c.ID) {
			orgs = append(orgs, c)
		}
	}
	return orgs, true
}

func stripURL(err error) error {
	if ue, ok := err.(*url.Error); ok {
		return ue.Err
	}
	return err
}
