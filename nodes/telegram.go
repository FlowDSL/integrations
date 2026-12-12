package nodes

import (
	"context"
	"strconv"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/telegram"
)

// TelegramMaxRetryWait: a 429 whose retry_after is this short is waited out
// inside the call; a longer one fails as RATE_LIMITED for the runtime to
// retry.
const TelegramMaxRetryWait = 10 * time.Second

// TelegramSend is flowdsl/telegram-send: ChatMessageRequested →
// ChatMessageSent. It messages the chat-account the owner linked, as the
// profile's bot.
type TelegramSend struct {
	deps    Deps
	account string
	silent  bool
}

func (*TelegramSend) NodeID() string      { return "flowdsl/telegram-send" }
func (*TelegramSend) OperationID() string { return "telegram_send" }

func (h *TelegramSend) Init(s node.Settings) (err error) {
	h.silent = boolSetting(s, "silent", false)
	h.account, err = account(s)
	return err
}

func (h *TelegramSend) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.ChatMessageRequested](in, "ChatMessageRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if err := required("ChatMessageRequested", map[string]string{"text": req.Text, "idempotencyKey": req.IdempotencyKey}); err != nil {
		return node.NodeOutput{}, err
	}
	a, err := resolve(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	if a.Kind != connect.KindChat || a.Provider != connect.Telegram || a.BotToken == "" || a.ChatID == "" {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, `setting "account" must be a linked Telegram chat`, nil)
	}
	c := &telegram.Client{Token: a.BotToken, BaseURL: a.APIURL, MaxRetryWait: TelegramMaxRetryWait}
	sent, err := c.Send(ctx, a.ChatID, telegram.Text{
		Title: req.Title, Body: req.Text, LinkURL: req.LinkURL, LinkText: req.LinkText, Silent: req.Silent || h.silent,
	})
	switch err {
	case nil:
	case telegram.ErrEmpty:
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input ChatMessageRequested: text is empty", err)
	case telegram.ErrBadLink:
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input ChatMessageRequested: linkUrl must be an http or https URL", err)
	default:
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	out := packet.ChatMessageSent{Truncated: sent.Truncated}
	for _, id := range sent.MessageIDs {
		out.MessageIDs = append(out.MessageIDs, strconv.FormatInt(id, 10))
	}
	return emit("ChatMessageSent", out)
}
