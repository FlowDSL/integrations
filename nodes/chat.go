package nodes

import (
	"context"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/msgraph"
	"github.com/flowdsl/integrations/packet"
	"github.com/flowdsl/integrations/slack"
)

// SlackMaxRetryWait: a 429 whose Retry-After is this short is waited out
// inside the call; a longer one fails as RATE_LIMITED for the runtime to
// retry.
const SlackMaxRetryWait = 10 * time.Second

// SlackSend is flowdsl/slack-send: ChatMessageRequested → ChatMessageSent.
// It posts to the Slack chat the owner linked: their direct message with the
// app (a bot token and their member id), or the channel an incoming webhook
// was made for.
type SlackSend struct {
	deps    Deps
	account string
}

func (*SlackSend) NodeID() string      { return "flowdsl/slack-send" }
func (*SlackSend) OperationID() string { return "slack_send" }

func (h *SlackSend) Init(s node.Settings) (err error) {
	h.account, err = account(s)
	return err
}

func (h *SlackSend) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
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
	hook := a.WebhookURL != ""
	if a.Kind != connect.KindChat || a.Provider != connect.Slack || (!hook && (a.BotToken == "" || a.ChatID == "")) {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, `setting "account" must be a linked Slack chat`, nil)
	}
	c := &slack.Client{Token: a.BotToken, BaseURL: a.APIURL, MaxRetryWait: SlackMaxRetryWait}
	t := slack.Text{Title: req.Title, Body: req.Text, LinkURL: req.LinkURL, LinkText: req.LinkText}
	var sent slack.Sent
	if hook {
		sent, err = c.PostWebhook(ctx, a.WebhookURL, t)
	} else {
		sent, err = c.PostMessage(ctx, a.ChatID, t)
	}
	switch err {
	case nil:
	case slack.ErrEmpty:
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input ChatMessageRequested: text is empty", err)
	case slack.ErrBadLink:
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input ChatMessageRequested: linkUrl must be an http or https URL", err)
	case slack.ErrBadWebhook:
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, `setting "account": the webhook is not a Slack incoming webhook`, err)
	default:
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	id := sent.TS
	if id == "" {
		id = "webhook" // a webhook returns no message id
	}
	return emit("ChatMessageSent", packet.ChatMessageSent{MessageIDs: []string{id}, Truncated: sent.Truncated})
}

// TeamsSend is flowdsl/teams-send: ChatMessageRequested → ChatMessageSent.
// It posts, as the owner, to the Teams channel (TeamID and ChatID) or group
// chat (ChatID) the owner linked, with their Microsoft 365 token.
type TeamsSend struct {
	deps    Deps
	account string
}

func (*TeamsSend) NodeID() string      { return "flowdsl/teams-send" }
func (*TeamsSend) OperationID() string { return "teams_send" }

func (h *TeamsSend) Init(s node.Settings) (err error) {
	h.account, err = account(s)
	return err
}

func (h *TeamsSend) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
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
	if a.Kind != connect.KindChat || a.Provider != connect.Microsoft365 || a.ChatID == "" {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, `setting "account" must be a linked Microsoft Teams channel or chat`, nil)
	}
	opts := []msgraph.Option{}
	if a.APIURL != "" {
		opts = append(opts, msgraph.WithBaseURL(a.APIURL))
	}
	c, err := msgraph.New(a, opts...)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	t := msgraph.ChatText{Title: req.Title, Body: req.Text, LinkURL: req.LinkURL, LinkText: req.LinkText}
	var p msgraph.Posted
	if a.TeamID != "" {
		p, err = c.PostChannelMessage(ctx, a.TeamID, a.ChatID, t)
	} else {
		p, err = c.PostChatMessage(ctx, a.ChatID, t)
	}
	switch {
	case err == nil:
	case err == msgraph.ErrEmpty:
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input ChatMessageRequested: text is empty", err)
	case err == msgraph.ErrBadLink:
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input ChatMessageRequested: linkUrl must be an http or https URL", err)
	case msgraph.TargetGone(err):
		// The channel or chat is gone, or the owner left it: the link, not
		// the account, must be made again.
		if h.deps.Credentials != nil {
			_ = h.deps.Credentials.Invalid(ctx, h.account, err)
		}
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodePermanent, "the Teams channel or chat can't be reached; link it again", err)
	default:
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("ChatMessageSent", packet.ChatMessageSent{MessageIDs: []string{p.ID}, Truncated: p.Truncated})
}
