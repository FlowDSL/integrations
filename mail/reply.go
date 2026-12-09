package mail

import (
	"errors"
	"strings"

	"github.com/flowdsl/integrations/packet"
)

// ErrNoReplyRecipient means a reply draft names no recipient and the
// original has neither a Reply-To nor a sender to fall back on.
var ErrNoReplyRecipient = errors.New("mail: the original has no Reply-To or sender to reply to")

// ReplyRecipients is who a reply goes to when the caller names no one: the
// original's Reply-To when it has one (RFC 5322 section 3.6.2), else its
// sender. Only them: a reply is not a reply-all, so the original's other
// recipients are left off.
func ReplyRecipients(from packet.Address, replyTo []packet.Address) ([]packet.Address, error) {
	var out []packet.Address
	for _, a := range replyTo {
		if a.Address != "" {
			out = append(out, a)
		}
	}
	if len(out) > 0 {
		return out, nil
	}
	if from.Address != "" {
		return []packet.Address{from}, nil
	}
	return nil, ErrNoReplyRecipient
}

// ReplySubject is a reply's subject: "Re: " and the original's, unless that
// already starts with "Re:".
func ReplySubject(subject string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(subject)), "re:") {
		return subject
	}
	return "Re: " + subject
}
