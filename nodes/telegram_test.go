package nodes

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// chatCreds resolves every profile to a linked Telegram chat on a fake Bot
// API server.
type chatCreds struct {
	fakeCreds
	apiURL string
	kind   string
}

func (c *chatCreds) Account(_ context.Context, id string) (connect.Account, error) {
	kind := c.kind
	if kind == "" {
		kind = connect.KindChat
	}
	return connect.Account{ProfileID: id, Kind: kind, Provider: connect.Telegram, BotToken: "1:tok", ChatID: "42", APIURL: c.apiURL}, nil
}

type botServer struct {
	mu     sync.Mutex
	bodies []map[string]any
	reply  string // empty: ok
}

func (b *botServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bodies = append(b.bodies, m)
	if b.reply != "" {
		var p struct {
			ErrorCode int `json:"error_code"`
		}
		_ = json.Unmarshal([]byte(b.reply), &p)
		w.WriteHeader(p.ErrorCode)
		_, _ = w.Write([]byte(b.reply))
		return
	}
	_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":` + string(rune('0'+len(b.bodies))) + `,"date":1,"chat":{"id":42,"type":"private"}}}`))
}

func telegramNode(t *testing.T, kind string, bot *botServer, settings node.Settings) (*chatCreds, Handler) {
	t.Helper()
	srv := httptest.NewServer(bot)
	t.Cleanup(srv.Close)
	creds := &chatCreds{apiURL: srv.URL, kind: kind}
	h := New(Deps{Credentials: creds})["flowdsl/telegram-send"]
	return creds, initH(t, h, settings)
}

func TestTelegramSend(t *testing.T) {
	bot := &botServer{}
	_, h := telegramNode(t, "", bot, node.Settings{"silent": true})
	in := asMap(t, packet.ChatMessageRequested{Title: "Sort my email", Text: "New email in <My boss> from Ann & Co", LinkURL: "https://coded.ai/app", IdempotencyKey: "inst:m1:alert"})
	out, err := h.Handle(ctx, node.NewMockInput("ChatMessageRequested", in))
	if err != nil {
		t.Fatal(err)
	}
	p := out.Packet("ChatMessageSent")
	if p == nil {
		t.Fatalf("output %v", out.Packets())
	}
	if ids, _ := p.Data()["messageIds"].([]any); len(ids) != 1 || ids[0] != "1" {
		t.Fatalf("messageIds %v", p.Data())
	}
	b := bot.bodies[0]
	if b["text"] != "<b>Sort my email</b>\nNew email in &lt;My boss&gt; from Ann &amp; Co" || b["chat_id"] != "42" || b["disable_notification"] != true {
		t.Fatalf("sent %v", b)
	}

	// A long text: several messages, one id each.
	bot.bodies = nil
	long := asMap(t, packet.ChatMessageRequested{Text: strings.Repeat("line of text\n", 700), IdempotencyKey: "inst:m2:alert"})
	out, err = h.Handle(ctx, node.NewMockInput("ChatMessageRequested", long))
	if err != nil {
		t.Fatal(err)
	}
	if ids, _ := out.Packet("ChatMessageSent").Data()["messageIds"].([]any); len(ids) != 3 || len(bot.bodies) != 3 {
		t.Fatalf("9100 characters: %d ids, %d calls", len(ids), len(bot.bodies))
	}
}

func TestTelegramSendErrors(t *testing.T) {
	msg := asMap(t, packet.ChatMessageRequested{Text: "hi", IdempotencyKey: "inst:m1:alert"})

	// Blocked: permanent, and the host is told the chat needs linking again.
	bot := &botServer{reply: `{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`}
	creds, h := telegramNode(t, "", bot, nil)
	_, err := h.Handle(ctx, node.NewMockInput("ChatMessageRequested", msg))
	if code(err) != node.ErrCodePermanent || len(creds.invalid) != 1 || creds.invalid[0] != "prof_1" {
		t.Fatalf("403: %v, invalid %v", err, creds.invalid)
	}

	// 429 longer than the node waits: RATE_LIMITED for the runtime to retry.
	bot = &botServer{reply: `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 30","parameters":{"retry_after":30}}`}
	creds, h = telegramNode(t, "", bot, nil)
	_, err = h.Handle(ctx, node.NewMockInput("ChatMessageRequested", msg))
	if code(err) != node.ErrCodeRateLimited || len(creds.invalid) != 0 || len(bot.bodies) != 1 {
		t.Fatalf("429: %v (%d calls)", err, len(bot.bodies))
	}

	// Server error: temporary.
	bot = &botServer{reply: `{"ok":false,"error_code":502,"description":"Bad Gateway"}`}
	_, h = telegramNode(t, "", bot, nil)
	if _, err = h.Handle(ctx, node.NewMockInput("ChatMessageRequested", msg)); code(err) != node.ErrCodeTemporary {
		t.Fatalf("502: %v", err)
	}

	// Not a chat-account: refused before anything is sent.
	bot = &botServer{}
	_, h = telegramNode(t, connect.KindMail, bot, nil)
	if _, err = h.Handle(ctx, node.NewMockInput("ChatMessageRequested", msg)); code(err) != node.ErrCodeValidation || len(bot.bodies) != 0 {
		t.Fatalf("mail-account: %v", err)
	}

	// Bad packets.
	_, h = telegramNode(t, "", bot, nil)
	for name, in := range map[string]map[string]any{
		"no key":        {"text": "hi"},
		"blank text":    {"text": "  ", "idempotencyKey": "inst:m1:alert"},
		"bad link":      {"text": "hi", "linkUrl": "file:///etc/passwd", "idempotencyKey": "inst:m1:alert"},
		"unknown field": {"text": "hi", "chatId": "99", "idempotencyKey": "inst:m1:alert"},
	} {
		if _, err := h.Handle(ctx, node.NewMockInput("ChatMessageRequested", in)); code(err) != node.ErrCodeValidation {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(bot.bodies) != 0 {
		t.Fatal("a bad packet must send nothing")
	}
}
