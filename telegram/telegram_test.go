package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/flowdsl/integrations/connect"
)

const token = "123456:AAH-secret-token-value"

// fakeBot is a Bot API server: it answers each call with the next reply in
// replies (or ok with a message), and records what it was sent.
type fakeBot struct {
	mu      sync.Mutex
	calls   []call
	replies []string
	nextID  int64
}

type call struct {
	Method string
	Body   map[string]any
}

func (f *fakeBot) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	prefix := "/bot" + token + "/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.Error(w, `{"ok":false,"error_code":401,"description":"Unauthorized"}`, 401)
		return
	}
	var body map[string]any
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call{Method: strings.TrimPrefix(r.URL.Path, prefix), Body: body})
	if len(f.replies) > 0 {
		reply := f.replies[0]
		f.replies = f.replies[1:]
		var probe struct {
			ErrorCode int `json:"error_code"`
		}
		_ = json.Unmarshal([]byte(reply), &probe)
		if probe.ErrorCode != 0 {
			w.WriteHeader(probe.ErrorCode)
		}
		_, _ = w.Write([]byte(reply))
		return
	}
	f.nextID++
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{
		"message_id": f.nextID, "date": 1, "chat": map[string]any{"id": 42, "type": "private"}, "text": body["text"]}})
}

func (f *fakeBot) sent() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]call(nil), f.calls...)
}

func newClient(t *testing.T, f *fakeBot) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return &Client{Token: token, BaseURL: srv.URL, HTTP: srv.Client()}
}

func TestEscapeHTML(t *testing.T) {
	got := EscapeHTML(`<b>Tom & "Jerry"</b> 5 > 3`)
	want := `&lt;b&gt;Tom &amp; &quot;Jerry&quot;&lt;/b&gt; 5 &gt; 3`
	if got != want {
		t.Fatalf("EscapeHTML = %q, want %q", got, want)
	}
	if EscapeHTML("plain text, ünïcode 👋") != "plain text, ünïcode 👋" {
		t.Fatal("text without special characters must be unchanged")
	}
}

func TestRenderTitleBodyAndCleaning(t *testing.T) {
	parts, truncated, err := Render(Text{Title: "New <email>\nin My boss", Body: "From: Ann & Co\r\nline\x00two\x07"})
	if err != nil || truncated {
		t.Fatalf("Render: %v truncated=%v", err, truncated)
	}
	want := "<b>New &lt;email&gt; in My boss</b>\nFrom: Ann &amp; Co\nlinetwo"
	if len(parts) != 1 || parts[0] != want {
		t.Fatalf("Render = %q, want %q", parts, want)
	}
	if _, _, err := Render(Text{Title: "only a title", Body: " \n\t"}); !errors.Is(err, ErrEmpty) {
		t.Fatalf("empty body: %v, want ErrEmpty", err)
	}
	p, _, _ := Render(Text{Body: "bad \xff byte"})
	if !utf8.ValidString(p[0]) {
		t.Fatal("invalid UTF-8 must be replaced")
	}
}

func TestSplitRespectsLimitAndCharacters(t *testing.T) {
	// Emoji are two UTF-16 units each: a cut must never fall inside one.
	s := strings.Repeat("😀", 5000)
	pieces := Split(s, MaxText)
	if strings.Join(pieces, "") != s {
		t.Fatal("pieces must add up to the text")
	}
	for i, p := range pieces {
		if Units(p) > MaxText || !utf8.ValidString(p) || p == "" {
			t.Fatalf("piece %d: %d units, valid=%v", i, Units(p), utf8.ValidString(p))
		}
	}
	// Prefers a line break in the second half of the window.
	text := strings.Repeat("a", 3000) + "\n" + strings.Repeat("b", 3000)
	pieces = Split(text, MaxText)
	if len(pieces) != 2 || pieces[0] != strings.Repeat("a", 3000) || pieces[1] != strings.Repeat("b", 3000) {
		t.Fatalf("split at the line break: got %d pieces (%d, %d)", len(pieces), len(pieces[0]), len(pieces[len(pieces)-1]))
	}
}

func TestRenderLongMessage(t *testing.T) {
	word := "word & <tag> "
	body := strings.Repeat(word, 1000) // 13000 characters
	parts, truncated, err := Render(Text{Title: "Digest", Body: body})
	if err != nil || truncated {
		t.Fatalf("Render: %v truncated=%v", err, truncated)
	}
	if len(parts) != 4 {
		t.Fatalf("13000 characters: %d parts, want 4", len(parts))
	}
	for i, p := range parts {
		// Telegram counts after entity parsing: unescape and drop the tags.
		plain := html.UnescapeString(strings.NewReplacer("<b>", "", "</b>", "").Replace(p))
		if n := Units(plain); n > MaxText {
			t.Fatalf("part %d is %d units after entity parsing, over %d", i, n, MaxText)
		}
		if strings.Contains(p, "<tag>") {
			t.Fatalf("part %d: unescaped markup from the body", i)
		}
	}
	if !strings.HasPrefix(parts[0], "<b>Digest</b>\n") || strings.Contains(parts[1], "<b>") {
		t.Fatal("the title belongs on the first part only")
	}

	huge := strings.Repeat("x", 30000)
	parts, truncated, _ = Render(Text{Body: huge})
	if len(parts) != MaxParts || !truncated || !strings.HasSuffix(parts[MaxParts-1], "…") {
		t.Fatalf("30000 characters: %d parts, truncated=%v", len(parts), truncated)
	}
	if n := Units(parts[MaxParts-1]); n > MaxText {
		t.Fatalf("last part %d units", n)
	}
}

func TestSendSplitsAndAddsTheButtonToTheLastPart(t *testing.T) {
	f := &fakeBot{}
	c := newClient(t, f)
	sent, err := c.Send(context.Background(), "42", Text{Title: "T", Body: strings.Repeat("y ", 3000), LinkURL: "https://coded.ai/app", LinkText: "Open coded.ai"})
	if err != nil {
		t.Fatal(err)
	}
	calls := f.sent()
	if len(calls) != 2 || len(sent.MessageIDs) != 2 || sent.MessageIDs[1] != 2 {
		t.Fatalf("%d calls, ids %v", len(calls), sent.MessageIDs)
	}
	for i, c := range calls {
		if c.Method != "sendMessage" || c.Body["parse_mode"] != "HTML" || c.Body["chat_id"] != "42" {
			t.Fatalf("call %d: %+v", i, c)
		}
		if lp, _ := c.Body["link_preview_options"].(map[string]any); lp["is_disabled"] != true {
			t.Fatalf("call %d: link previews must be off", i)
		}
	}
	if _, ok := calls[0].Body["reply_markup"]; ok {
		t.Fatal("the button goes under the last part only")
	}
	if calls[1].Body["disable_notification"] != true {
		t.Fatal("follow-up parts arrive silently")
	}
	kb, _ := json.Marshal(calls[1].Body["reply_markup"])
	if string(kb) != `{"inline_keyboard":[[{"text":"Open coded.ai","url":"https://coded.ai/app"}]]}` {
		t.Fatalf("reply_markup = %s", kb)
	}
	if _, err := c.Send(context.Background(), "42", Text{Body: "x", LinkURL: "javascript:alert(1)"}); !errors.Is(err, ErrBadLink) {
		t.Fatalf("bad link: %v", err)
	}
}

func TestSendToABlockedChat(t *testing.T) {
	f := &fakeBot{replies: []string{`{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`}}
	c := newClient(t, f)
	_, err := c.Send(context.Background(), "42", Text{Body: "hello"})
	e, ok := AsError(err)
	if !ok || !e.Blocked() || !e.ChatGone() || e.Temporary() || e.RateLimited() {
		t.Fatalf("403: %#v", err)
	}
	if !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Fatal("a blocked chat must read as ErrNeedsReconnect")
	}
	f.replies = []string{`{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`}
	_, err = c.Send(context.Background(), "42", Text{Body: "hello"})
	if e, _ := AsError(err); e == nil || !e.ChatGone() || e.Blocked() {
		t.Fatalf("chat not found: %v", err)
	}
}

func TestSendRateLimited(t *testing.T) {
	limited := `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 3","parameters":{"retry_after":3}}`
	f := &fakeBot{replies: []string{limited}}
	c := newClient(t, f)
	_, err := c.Send(context.Background(), "42", Text{Body: "hello"})
	e, ok := AsError(err)
	if !ok || !e.RateLimited() || !e.Temporary() || e.RetryAfter != 3*time.Second {
		t.Fatalf("429 without waiting: %#v", err)
	}
	if errors.Is(err, connect.ErrNeedsReconnect) {
		t.Fatal("a 429 is not a gone chat")
	}

	// Within MaxRetryWait: waits retry_after, then the retry goes through.
	f.replies = []string{`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 1","parameters":{"retry_after":1}}`}
	c.MaxRetryWait = 2 * time.Second
	start := time.Now()
	sent, err := c.Send(context.Background(), "42", Text{Body: "hello"})
	if err != nil || len(sent.MessageIDs) != 1 {
		t.Fatalf("after waiting: %v %v", sent, err)
	}
	if waited := time.Since(start); waited < time.Second {
		t.Fatalf("waited %s, want at least retry_after", waited)
	}

	// The context ends the wait.
	f.replies = []string{`{"ok":false,"error_code":429,"description":"x","parameters":{"retry_after":2}}`}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.Send(ctx, "42", Text{Body: "hello"}); err == nil {
		t.Fatal("a cancelled wait must fail")
	}
}

func TestErrorsNeverCarryTheToken(t *testing.T) {
	// A server that hangs up: the transport error names the URL.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		_ = conn.Close()
	}))
	defer srv.Close()
	c := &Client{Token: token, BaseURL: srv.URL}
	_, err := c.Send(context.Background(), "42", Text{Body: "x"})
	if err == nil || strings.Contains(err.Error(), "secret-token") || strings.Contains(err.Error(), token) {
		t.Fatalf("error text: %v", err)
	}
	if e, _ := AsError(err); e == nil || !e.Temporary() {
		t.Fatalf("no answer must be temporary: %v", err)
	}
	c = &Client{Token: token, BaseURL: "http://[::1"}
	if _, err := c.GetMe(context.Background()); err == nil || strings.Contains(err.Error(), token) {
		t.Fatalf("bad base URL: %v", err)
	}
	// A reply that isn't JSON.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(502)
		_, _ = w.Write([]byte("<html>bad gateway " + r.URL.Path + "</html>"))
	}))
	defer srv2.Close()
	c = &Client{Token: token, BaseURL: srv2.URL}
	_, err = c.GetMe(context.Background())
	if e, _ := AsError(err); e == nil || e.Code != 502 || !e.Temporary() || strings.Contains(err.Error(), token) {
		t.Fatalf("502: %v", err)
	}
}

func TestGetUpdatesAndStart(t *testing.T) {
	f := &fakeBot{replies: []string{`{"ok":true,"result":[
		{"update_id":7,"message":{"message_id":1,"date":1,"chat":{"id":42,"type":"private","first_name":"Ann"},"from":{"id":42,"is_bot":false,"first_name":"Ann"},"text":"/start abc_DEF-123"}},
		{"update_id":8,"my_chat_member":{"chat":{"id":42,"type":"private"},"from":{"id":42,"is_bot":false,"first_name":"Ann"},"date":2,
		  "old_chat_member":{"status":"member","user":{"id":1,"is_bot":true,"first_name":"coded"}},
		  "new_chat_member":{"status":"kicked","user":{"id":1,"is_bot":true,"first_name":"coded"}}}}]}`}}
	c := newClient(t, f)
	ups, err := c.GetUpdates(context.Background(), 7, 99)
	if err != nil || len(ups) != 2 {
		t.Fatalf("GetUpdates: %v %d", err, len(ups))
	}
	body := f.sent()[0].Body
	if body["timeout"] != float64(50) || body["offset"] != float64(7) {
		t.Fatalf("request %v", body)
	}
	if p, ok := StartPayload(ups[0].Message.Text); !ok || p != "abc_DEF-123" || !ValidStartPayload(p) {
		t.Fatalf("payload %q %v", p, ok)
	}
	if !ups[1].MyChatMember.NewChatMember.Left() {
		t.Fatal("kicked: the person blocked the bot")
	}

	for text, want := range map[string]string{"/start": "", "/start@coded_ai_bot xyz": "xyz", "  /START  xyz ": "xyz"} {
		if p, ok := StartPayload(text); !ok || p != want {
			t.Errorf("StartPayload(%q) = %q %v", text, p, ok)
		}
	}
	if _, ok := StartPayload("hello /start x"); ok {
		t.Error("not a command")
	}
	if cmd, _ := Command("/stop@coded_ai_bot"); cmd != "stop" {
		t.Errorf("Command = %q", cmd)
	}
	if ValidStartPayload(strings.Repeat("a", 65)) || ValidStartPayload("a b") || ValidStartPayload("") {
		t.Error("deep-link parameters are 1-64 of A-Z a-z 0-9 _ -")
	}
	if StartLink("@coded_ai_bot", "abc") != "https://t.me/coded_ai_bot?start=abc" {
		t.Error("StartLink")
	}
}

func TestWebhook(t *testing.T) {
	f := &fakeBot{replies: []string{`{"ok":true,"result":true}`}}
	c := newClient(t, f)
	if err := c.SetWebhook(context.Background(), Webhook{URL: "https://api.example/tg", SecretToken: "bad token!"}); err == nil {
		t.Fatal("invalid secret token must be refused before the call")
	}
	if err := c.SetWebhook(context.Background(), Webhook{URL: "https://api.example/tg", SecretToken: "s3cr3t_-", DropPending: true}); err != nil {
		t.Fatal(err)
	}
	b := f.sent()[0].Body
	if b["secret_token"] != "s3cr3t_-" || b["drop_pending_updates"] != true || len(b["allowed_updates"].([]any)) != 3 {
		t.Fatalf("setWebhook %v", b)
	}
	r := httptest.NewRequest("POST", "/", nil)
	if CheckSecret(r, "s3cr3t_-") {
		t.Fatal("no header")
	}
	r.Header.Set(SecretHeader, "s3cr3t_-")
	if !CheckSecret(r, "s3cr3t_-") || CheckSecret(r, "other") || CheckSecret(r, "") {
		t.Fatal("CheckSecret")
	}
}
