package msgraph

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/flowdsl/integrations/mail"
)

var _ mail.DraftReader = (*Client)(nil)

// draftSelect is all ReadDraft asks Graph for. parentFolderId tells a draft
// that was deleted (Outlook moves it to Deleted Items, still isDraft) or
// moved from one still in Drafts.
const draftSelect = "toRecipients,ccRecipients,subject,body,isDraft,parentFolderId"

// ReadDraft reads a draft Draft saved, as it is in the mailbox now: the
// message by its (immutable) id, with the body as text. A draft that is
// gone (404), was sent (isDraft false), or is no longer in the Drafts
// folder (deleted to Deleted Items, or moved) is mail.ErrDraftGone.
//
// It needs Mail.Read, which Mail.ReadWrite (mail-draft) includes and
// mail-send already asks for. It is two GETs and changes nothing.
func (c *Client) ReadDraft(ctx context.Context, draftID string) (mail.DraftNow, error) {
	if draftID == "" {
		return mail.DraftNow{}, fmt.Errorf("msgraph: read draft: an empty draft id")
	}
	var m message
	err := c.call(ctx, http.MethodGet, "/me/messages/"+url.PathEscape(draftID), url.Values{"$select": {draftSelect}}, nil, &m, preferText)
	if IsNotFound(err) {
		return mail.DraftNow{}, fmt.Errorf("msgraph: read draft: %w: %w", mail.ErrDraftGone, err)
	}
	if err != nil {
		return mail.DraftNow{}, err
	}
	if !m.IsDraft {
		return mail.DraftNow{}, fmt.Errorf("msgraph: read draft: %w (it was sent)", mail.ErrDraftGone)
	}
	drafts, err := c.folderID(ctx, "drafts", false)
	if err != nil {
		return mail.DraftNow{}, err
	}
	if m.ParentFolderID != "" && m.ParentFolderID != drafts {
		return mail.DraftNow{}, fmt.Errorf("msgraph: read draft: %w (it is no longer in Drafts)", mail.ErrDraftGone)
	}
	out := mail.DraftNow{Subject: m.Subject}
	for _, r := range m.ToRecipients {
		out.To = append(out.To, r.EmailAddress.Address)
	}
	for _, r := range m.CcRecipients {
		out.Cc = append(out.Cc, r.EmailAddress.Address)
	}
	if m.Body != nil {
		out.Text, out.Cut = mail.CutDraftText(strings.TrimSpace(strings.ReplaceAll(m.Body.Content, "\r\n", "\n")))
	}
	return out, nil
}
