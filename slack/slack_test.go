package slack

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
)

// fake is a Slack Web API and webhook server.
type fake struct {
	mu       sync.Mutex
	posts    []map[string]any
	hooks    []map[string]any
	forms    []url.Values
	auth     []string
	reply    string // chat.postMessage reply; empty: ok
	hookCode int    // webhook status; 0: 200 "ok"
	hookBody string
	limited  int // answer 429 this many times first
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	if f.limited > 0 {
		f.limited--
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	switch {
	case strings.HasPrefix(r.URL.Path, "/services/"):
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		f.hooks = append(f.hooks, m)
		if f.hookCode != 0 {
			w.WriteHeader(f.hookCode)
			_, _ = w.Write([]byte(f.hookBody))
			return
		}
		_, _ = w.Write([]byte("ok"))
	case r.URL.Path == "/chat.postMessage":
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		f.posts = append(f.posts, m)
		if f.reply != "" {
			_, _ = w.Write([]byte(f.reply))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"channel":"D0APP","ts":"1700000000.000100"}`))
	case r.URL.Path == "/oauth.v2.access":
		form, _ := url.ParseQuery(string(raw))
		f.forms = append(f.forms, form)
		if form.Get("code") != "good" || form.Get("client_secret") != "shh" {
			_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_code"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"app_id":"A1","access_token":"xoxb-17-secret","token_type":"bot","scope":"chat:write,incoming-webhook","bot_user_id":"U0BOT","team":{"id":"T1","name":"Example Co"},"enterprise":null,"authed_user":{"id":"U123"},"incoming_webhook":{"channel":"#alerts","channel_id":"C1","configuration_url":"https://example.slack.com/services/B1","url":"https://hooks.slack.com/services/T1/B1/xyz"}}`))
	case r.URL.Path == "/auth.revoke":
		_, _ = w.Write([]byte(`{"ok":true,"revoked":true}`))
	case r.URL.Path == "/auth.test":
		_, _ = w.Write([]byte(`{"ok":true,"team_id":"T1","user_id":"U0BOT"}`))
	default:
		http.NotFound(w, r)
	}
}

func server(t *testing.T, f *fake) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return &Client{Token: "xoxb-17-secret", BaseURL: srv.URL}
}

var ctx = context.Background()

func TestPostMessage(t *testing.T) {
	f := &fake{}
	c := server(t, f)
	sent, err := c.PostMessage(ctx, "U123", Text{Title: "coded.ai alert", Body: "New email in <My boss> from Ann & Co <!channel>", LinkURL: "https://coded.ai/app", LinkText: "Open in coded.ai"})
	if err != nil {
		t.Fatal(err)
	}
	if sent.TS == "" || sent.Channel != "D0APP" || sent.Truncated {
		t.Fatalf("sent %+v", sent)
	}
	if f.auth[0] != "Bearer xoxb-17-secret" {
		t.Fatalf("auth %q", f.auth[0])
	}
	p := f.posts[0]
	if p["channel"] != "U123" || p["unfurl_links"] != false || p["unfurl_media"] != false {
		t.Fatalf("payload %v", p)
	}
	// Fallback text is escaped; blocks are plain_text, so a mention shows as
	// typed and pings nobody.
	if !strings.Contains(p["text"].(string), "&lt;!channel&gt;") || !strings.Contains(p["text"].(string), "Ann &amp; Co") {
		t.Fatalf("fallback %q", p["text"])
	}
	blocks := p["blocks"].([]any)
	if len(blocks) != 3 {
		t.Fatalf("blocks %v", blocks)
	}
	h := blocks[0].(map[string]any)["text"].(map[string]any)
	s := blocks[1].(map[string]any)["text"].(map[string]any)
	if h["type"] != "plain_text" || h["text"] != "coded.ai alert" || s["type"] != "plain_text" || s["text"] != "New email in <My boss> from Ann & Co <!channel>" {
		t.Fatalf("header %v, section %v", h, s)
	}
	btn := blocks[2].(map[string]any)["elements"].([]any)[0].(map[string]any)
	if btn["url"] != "https://coded.ai/app" || btn["text"].(map[string]any)["text"] != "Open in coded.ai" {
		t.Fatalf("button %v", btn)
	}
}

func TestBuildLimits(t *testing.T) {
	if _, _, err := Build(Text{Body: "  \n"}); err != ErrEmpty {
		t.Fatalf("empty: %v", err)
	}
	if _, _, err := Build(Text{Body: "x", LinkURL: "javascript:alert(1)"}); err != ErrBadLink {
		t.Fatalf("bad link: %v", err)
	}
	p, truncated, err := Build(Text{Title: strings.Repeat("T", 300), Body: strings.Repeat("word ", 4000)})
	if err != nil {
		t.Fatal(err)
	}
	if !truncated || len(p.Blocks) != 1+MaxParts {
		t.Fatalf("20000 characters: %d blocks, truncated %v", len(p.Blocks), truncated)
	}
	if n := len([]rune(p.Blocks[0].Text.Text)); n != MaxTitle {
		t.Fatalf("title %d characters", n)
	}
	for _, b := range p.Blocks[1:] {
		if n := len([]rune(b.Text.Text)); n > MaxSection {
			t.Fatalf("section %d characters", n)
		}
	}
	if n := len([]rune(p.Text)); n > MaxFallback {
		t.Fatalf("fallback %d characters", n)
	}
	// Control characters go; CRLF folds.
	p, _, _ = Build(Text{Body: "a\r\nb\x00c"})
	if p.Blocks[0].Text.Text != "a\nbc" {
		t.Fatalf("clean %q", p.Blocks[0].Text.Text)
	}
}

func TestPostMessageErrors(t *testing.T) {
	for reply, want := range map[string]func(*Error) bool{
		`{"ok":false,"error":"channel_not_found"}`: (*Error).ChatGone,
		`{"ok":false,"error":"token_revoked"}`:     (*Error).ChatGone,
		`{"ok":false,"error":"account_inactive"}`:  (*Error).ChatGone,
		`{"ok":false,"error":"internal_error"}`:    (*Error).Temporary,
	} {
		f := &fake{reply: reply}
		c := server(t, f)
		_, err := c.PostMessage(ctx, "C1", Text{Body: "hi"})
		e, ok := AsError(err)
		if !ok || !want(e) {
			t.Fatalf("%s: %v", reply, err)
		}
		if strings.Contains(err.Error(), "xoxb") {
			t.Fatalf("token in error: %v", err)
		}
		if e.ChatGone() != errors.Is(err, connect.ErrNeedsReconnect) {
			t.Fatalf("%s: unwrap", reply)
		}
	}

	// 429: waited out once within MaxRetryWait, else returned with the wait.
	f := &fake{limited: 1}
	c := server(t, f)
	c.MaxRetryWait = 2 * time.Second
	if _, err := c.PostMessage(ctx, "C1", Text{Body: "hi"}); err != nil || len(f.posts) != 1 {
		t.Fatalf("429 then ok: %v, %d posts", err, len(f.posts))
	}
	f = &fake{limited: 2}
	c = server(t, f)
	_, err := c.PostMessage(ctx, "C1", Text{Body: "hi"})
	if e, ok := AsError(err); !ok || !e.RateLimited() || e.RetryAfter != time.Second || !e.Temporary() {
		t.Fatalf("429: %v", err)
	}
}

func TestPostWebhook(t *testing.T) {
	f := &fake{}
	c := server(t, f)
	c.Token = ""
	hook := "https://hooks.slack.com/services/T1/B1/xyz"
	if _, err := c.PostWebhook(ctx, hook, Text{Title: "coded.ai alert", Body: "New email"}); err != nil {
		t.Fatal(err)
	}
	if len(f.hooks) != 1 || f.auth[0] != "" {
		t.Fatalf("hooks %v auth %v", f.hooks, f.auth)
	}
	for _, bad := range []string{"https://example.com/services/T1/B1/x", "http://hooks.slack.com/services/T1/B1/x", "https://hooks.slack.com/other", "https://u:p@hooks.slack.com/services/x", "https://hooks.slack.com:8443/services/x", "https://hooks.slack.com/services/x?y=1"} {
		if _, err := c.PostWebhook(ctx, bad, Text{Body: "x"}); err != ErrBadWebhook {
			t.Fatalf("%s: %v", bad, err)
		}
	}
	f.hookCode, f.hookBody = http.StatusNotFound, "no_service"
	_, err := c.PostWebhook(ctx, hook, Text{Body: "x"})
	e, ok := AsError(err)
	if !ok || !e.ChatGone() || e.Code != "no_service" || strings.Contains(err.Error(), "xyz") {
		t.Fatalf("404: %v", err)
	}
	f.hookCode, f.hookBody = http.StatusInternalServerError, "<html>oops</html>"
	_, err = c.PostWebhook(ctx, hook, Text{Body: "x"})
	if e, ok := AsError(err); !ok || !e.Temporary() || e.ChatGone() {
		t.Fatalf("500: %v", err)
	}
}

func TestInstall(t *testing.T) {
	app := App{ClientID: "1.2", ClientSecret: "shh", RedirectURL: "https://coded.ai/app/connections/slack"}
	u, _ := url.Parse(app.InstallURL("st", []string{ScopeIncomingWebhook}))
	q := u.Query()
	if u.Host != "slack.com" || u.Path != "/oauth/v2/authorize" || q.Get("scope") != "incoming-webhook" || q.Get("state") != "st" || q.Get("user_scope") != "" {
		t.Fatalf("install URL %s", u)
	}
	f := &fake{}
	c := server(t, f)
	c.Token = ""
	in, err := c.Exchange(ctx, app, "good")
	if err != nil {
		t.Fatal(err)
	}
	if in.BotToken != "xoxb-17-secret" || in.TeamID != "T1" || in.UserID != "U123" || in.Webhook == nil || in.Webhook.ChannelID != "C1" || len(in.Scopes) != 2 {
		t.Fatalf("install %+v", in)
	}
	if f.forms[0].Get("redirect_uri") != app.RedirectURL || f.auth[0] != "" {
		t.Fatalf("form %v", f.forms[0])
	}
	_, err = c.Exchange(ctx, app, "bad")
	if e, ok := AsError(err); !ok || e.Code != "invalid_code" || strings.Contains(err.Error(), "shh") {
		t.Fatalf("bad code: %v", err)
	}
	c.Token = in.BotToken
	if err := c.Revoke(ctx); err != nil {
		t.Fatal(err)
	}
	if team, bot, err := c.AuthTest(ctx); err != nil || team != "T1" || bot != "U0BOT" {
		t.Fatalf("auth.test %s %s %v", team, bot, err)
	}
}

func TestVerify(t *testing.T) {
	now := time.Unix(1700000000, 0)
	body := []byte(`{"type":"event_callback","team_id":"T1","event":{"type":"app_uninstalled"}}`)
	h := http.Header{}
	ts := strconv.FormatInt(now.Unix(), 10)
	h.Set("X-Slack-Request-Timestamp", ts)
	h.Set("X-Slack-Signature", Sign("sign", ts, body))
	if err := Verify("sign", h, body, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if Verify("other", h, body, now) == nil || Verify("sign", h, append(body, ' '), now) == nil || Verify("sign", h, body, now.Add(6*time.Minute)) == nil || Verify("", h, body, now) == nil {
		t.Fatal("a bad signature, body, age or secret passed")
	}
	e, err := ParseEvent(body)
	if err != nil || !e.Removed() || e.TeamID != "T1" {
		t.Fatalf("event %+v %v", e, err)
	}
	e, _ = ParseEvent([]byte(`{"type":"event_callback","event":{"type":"tokens_revoked","tokens":{"oauth":["U1"]}}}`))
	if e.Removed() {
		t.Fatal("a user token revoked is not the app removed")
	}
}
