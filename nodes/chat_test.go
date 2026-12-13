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

// linkedChat resolves every profile to one fixed chat-account.
type linkedChat struct {
	fakeCreds
	acct connect.Account
}

func (c *linkedChat) Account(_ context.Context, id string) (connect.Account, error) {
	a := c.acct
	a.ProfileID = id
	return a, nil
}

// chatServer is a fake Slack Web API, Slack webhook and Graph server.
type chatServer struct {
	mu     sync.Mutex
	paths  []string
	bodies []map[string]any
	status int    // 0: 200/201
	reply  string // body for the error
}

func (s *chatServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paths = append(s.paths, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
	s.bodies = append(s.bodies, m)
	if s.status != 0 {
		w.WriteHeader(s.status)
		_, _ = w.Write([]byte(s.reply))
		return
	}
	switch {
	case r.URL.Path == "/chat.postMessage":
		if s.reply != "" {
			_, _ = w.Write([]byte(s.reply))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"channel":"D1","ts":"1700000000.000200"}`))
	case strings.HasPrefix(r.URL.Path, "/services/"):
		_, _ = w.Write([]byte("ok"))
	default:
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"1700000000003"}`))
	}
}

func chatNode(t *testing.T, id string, acct connect.Account, srv *chatServer) (*linkedChat, Handler) {
	t.Helper()
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	acct.APIURL = hs.URL
	creds := &linkedChat{acct: acct}
	return creds, initH(t, New(Deps{Credentials: creds})[id], nil)
}

var chatMsg = packet.ChatMessageRequested{Title: "coded.ai alert", Text: "New email in My boss", LinkURL: "https://coded.ai/app", IdempotencyKey: "inst:m1:alert"}

func TestSlackSend(t *testing.T) {
	// Direct message from the app: chat.postMessage to the member id.
	srv := &chatServer{}
	_, h := chatNode(t, "flowdsl/slack-send", connect.Account{Kind: connect.KindChat, Provider: connect.Slack, BotToken: "xoxb-1", ChatID: "U123"}, srv)
	out, err := h.Handle(ctx, node.NewMockInput("ChatMessageRequested", asMap(t, chatMsg)))
	if err != nil {
		t.Fatal(err)
	}
	if ids, _ := out.Packet("ChatMessageSent").Data()["messageIds"].([]any); len(ids) != 1 || ids[0] != "1700000000.000200" {
		t.Fatalf("out %v", out.Packet("ChatMessageSent").Data())
	}
	if srv.paths[0] != "POST /chat.postMessage Bearer xoxb-1" || srv.bodies[0]["channel"] != "U123" {
		t.Fatalf("sent %v %v", srv.paths, srv.bodies)
	}

	// A channel's webhook: no token sent.
	srv = &chatServer{}
	_, h = chatNode(t, "flowdsl/slack-send", connect.Account{Kind: connect.KindChat, Provider: connect.Slack, WebhookURL: "https://hooks.slack.com/services/T1/B1/x"}, srv)
	out, err = h.Handle(ctx, node.NewMockInput("ChatMessageRequested", asMap(t, chatMsg)))
	if err != nil {
		t.Fatal(err)
	}
	if ids, _ := out.Packet("ChatMessageSent").Data()["messageIds"].([]any); len(ids) != 1 || ids[0] != "webhook" || srv.paths[0] != "POST /services/T1/B1/x " {
		t.Fatalf("webhook: %v %v", out.Packet("ChatMessageSent").Data(), srv.paths)
	}

	// Errors.
	srv = &chatServer{reply: `{"ok":false,"error":"account_inactive"}`}
	creds, h := chatNode(t, "flowdsl/slack-send", connect.Account{Kind: connect.KindChat, Provider: connect.Slack, BotToken: "xoxb-1", ChatID: "U123"}, srv)
	if _, err := h.Handle(ctx, node.NewMockInput("ChatMessageRequested", asMap(t, chatMsg))); code(err) != node.ErrCodePermanent || len(creds.invalid) != 1 {
		t.Fatalf("app removed: %v, invalid %v", err, creds.invalid)
	}
	srv = &chatServer{status: http.StatusTooManyRequests}
	_, h = chatNode(t, "flowdsl/slack-send", connect.Account{Kind: connect.KindChat, Provider: connect.Slack, BotToken: "xoxb-1", ChatID: "U123"}, srv)
	if _, err := h.Handle(ctx, node.NewMockInput("ChatMessageRequested", asMap(t, chatMsg))); code(err) != node.ErrCodeRateLimited {
		t.Fatalf("429: %v", err)
	}
	for name, a := range map[string]connect.Account{
		"webhook elsewhere": {Kind: connect.KindChat, Provider: connect.Slack, WebhookURL: "https://example.com/services/x"},
		"telegram":          {Kind: connect.KindChat, Provider: connect.Telegram, BotToken: "1:x", ChatID: "1"},
		"mail account":      {Kind: connect.KindMail, Provider: connect.Slack, BotToken: "x", ChatID: "U1"},
		"no chat":           {Kind: connect.KindChat, Provider: connect.Slack, BotToken: "x"},
	} {
		srv = &chatServer{}
		_, h = chatNode(t, "flowdsl/slack-send", a, srv)
		if _, err := h.Handle(ctx, node.NewMockInput("ChatMessageRequested", asMap(t, chatMsg))); code(err) != node.ErrCodeValidation || len(srv.paths) != 0 {
			t.Errorf("%s: %v, %d requests", name, err, len(srv.paths))
		}
	}
}

func TestTeamsSend(t *testing.T) {
	ms := connect.Account{Kind: connect.KindChat, Provider: connect.Microsoft365, AccessToken: "tok", TeamID: "team-1", ChatID: "19:alerts@thread.tacv2"}
	srv := &chatServer{}
	_, h := chatNode(t, "flowdsl/teams-send", ms, srv)
	out, err := h.Handle(ctx, node.NewMockInput("ChatMessageRequested", asMap(t, chatMsg)))
	if err != nil {
		t.Fatal(err)
	}
	if ids, _ := out.Packet("ChatMessageSent").Data()["messageIds"].([]any); len(ids) != 1 || ids[0] != "1700000000003" {
		t.Fatalf("out %v", out.Packet("ChatMessageSent").Data())
	}
	if srv.paths[0] != "POST /teams/team-1/channels/19:alerts@thread.tacv2/messages Bearer tok" {
		t.Fatalf("channel: %v", srv.paths)
	}
	if b := srv.bodies[0]["body"].(map[string]any); b["contentType"] != "html" || !strings.Contains(b["content"].(string), "New email in My boss") {
		t.Fatalf("body %v", b)
	}

	chat := ms
	chat.TeamID, chat.ChatID = "", "19:g1@thread.v2"
	srv = &chatServer{}
	_, h = chatNode(t, "flowdsl/teams-send", chat, srv)
	if _, err := h.Handle(ctx, node.NewMockInput("ChatMessageRequested", asMap(t, chatMsg))); err != nil || srv.paths[0] != "POST /chats/19:g1@thread.v2/messages Bearer tok" {
		t.Fatalf("chat: %v %v", err, srv.paths)
	}

	// The chat is gone: the link must be made again.
	srv = &chatServer{status: http.StatusNotFound, reply: `{"error":{"code":"NotFound","message":"gone"}}`}
	creds, h := chatNode(t, "flowdsl/teams-send", chat, srv)
	if _, err := h.Handle(ctx, node.NewMockInput("ChatMessageRequested", asMap(t, chatMsg))); code(err) != node.ErrCodePermanent || len(creds.invalid) != 1 {
		t.Fatalf("404: %v, invalid %v", err, creds.invalid)
	}
	// Token refused: reconnect.
	srv = &chatServer{status: http.StatusUnauthorized, reply: `{"error":{"code":"InvalidAuthenticationToken"}}`}
	creds, h = chatNode(t, "flowdsl/teams-send", chat, srv)
	if _, err := h.Handle(ctx, node.NewMockInput("ChatMessageRequested", asMap(t, chatMsg))); code(err) != node.ErrCodePermanent || len(creds.invalid) != 1 {
		t.Fatalf("401: %v, invalid %v", err, creds.invalid)
	}
	// A personal Slack account is not a Teams chat.
	srv = &chatServer{}
	_, h = chatNode(t, "flowdsl/teams-send", connect.Account{Kind: connect.KindChat, Provider: connect.Slack, BotToken: "x", ChatID: "U1"}, srv)
	if _, err := h.Handle(ctx, node.NewMockInput("ChatMessageRequested", asMap(t, chatMsg))); code(err) != node.ErrCodeValidation || len(srv.paths) != 0 {
		t.Fatalf("slack account: %v", err)
	}
}
