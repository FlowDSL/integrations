package gmail

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/flowdsl/integrations/mail"
)

var _ mail.DraftReader = (*Client)(nil)

// ReadDraft reads a draft Draft saved, as it is in Gmail now
// (users.drafts.get, format full). The draft id is the Gmail draft id part
// of the DraftID; it stays the same when the person edits the draft in
// Gmail (only the draft's message id changes), so the edit is what comes
// back. A draft that was sent or deleted is a 404: mail.ErrDraftGone.
//
// drafts.get is allowed by gmail.compose and gmail.readonly (and
// gmail.modify), the scopes mail-draft and mail-send already need. It
// changes nothing: no label, no read state.
func (c *Client) ReadDraft(ctx context.Context, draftID string) (mail.DraftNow, error) {
	gid, _ := splitDraftID(draftID)
	if gid == "" {
		return mail.DraftNow{}, fmt.Errorf("gmail: read draft: an empty draft id")
	}
	var d draft
	err := c.call(ctx, http.MethodGet, "/drafts/"+url.PathEscape(gid), url.Values{"format": {"full"}}, nil, &d)
	if IsNotFound(err) {
		return mail.DraftNow{}, fmt.Errorf("gmail: read draft: %w: %w", mail.ErrDraftGone, err)
	}
	if err != nil {
		return mail.DraftNow{}, err
	}
	p := d.Message.Payload
	out := mail.DraftNow{Subject: decodeWords(p.header("Subject"))}
	for _, a := range parseAddrs(p.header("To")) {
		out.To = append(out.To, a.Address)
	}
	for _, a := range parseAddrs(p.header("Cc")) {
		out.Cc = append(out.Cc, a.Address)
	}
	out.Text, out.Cut = mail.CutDraftText(p.text())
	return out, nil
}
