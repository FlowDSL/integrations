package imapsmtp

import (
	"context"
	"errors"

	"github.com/emersion/go-imap/v2"

	"github.com/flowdsl/integrations/mail"
)

var _ mail.DraftReader = (*Client)(nil)

// ReadDraft reads a draft Draft saved, as it is in the Drafts folder now.
//
// A mail client that edits a draft saves the edit as a new message with the
// same Message-ID and removes the old one, so the draft is looked up by its
// Message-ID first (the newest copy that is not marked \Deleted), then by
// the UID Draft returned. It looks only in the folder the draft was saved
// in: a draft that was sent, deleted or moved out of it is gone
// (mail.ErrDraftGone).
//
// It is a read: the folder is opened read-only (EXAMINE) and every body
// fetch is BODY.PEEK, so no flag changes.
func (c *Client) ReadDraft(ctx context.Context, draftID string) (mail.DraftNow, error) {
	r, err := parseRef(draftID)
	if err != nil {
		return mail.DraftNow{}, err
	}
	gone := &Error{Op: "read draft", Err: mail.ErrDraftGone}
	var out mail.DraftNow
	err = c.session(ctx, func(s *session) error {
		d, err := s.selectBox(r.F, false)
		if err != nil {
			var ie *imap.Error
			if errors.As(err, &ie) && ie.Code == imap.ResponseCodeNonExistent {
				return gone
			}
			return err
		}
		uid := imap.UID(0)
		if r.M != "" {
			if uid, err = s.newestByMessageID(r.M); err != nil {
				return err
			}
		}
		if uid == 0 && d.UIDValidity == r.V {
			us, err := s.search(&imap.SearchCriteria{UID: []imap.UIDSet{imap.UIDSetNum(imap.UID(r.U))}, NotFlag: []imap.Flag{imap.FlagDeleted}})
			if err != nil {
				return err
			}
			if len(us) == 1 {
				uid = us[0]
			}
		}
		if uid == 0 {
			return gone
		}
		msgs, err := s.fetchMessages(r.F, d.UIDValidity, []imap.UID{uid}, true, 0)
		if err != nil {
			return err
		}
		if len(msgs) == 0 {
			return gone // expunged between the search and the fetch
		}
		p := msgs[0].parsed
		out = mail.DraftNow{Subject: p.subject}
		for _, a := range p.to {
			out.To = append(out.To, a.Address)
		}
		for _, a := range p.cc {
			out.Cc = append(out.Cc, a.Address)
		}
		out.Text, out.Cut = mail.CutDraftText(p.text)
		return nil
	})
	return out, err
}

// newestByMessageID returns the highest UID, in the selected folder, of a
// message with exactly this Message-ID that is not marked \Deleted, or 0.
// The newest is the latest edit when a client has saved one before removing
// the copy it replaces.
func (s *session) newestByMessageID(msgID string) (imap.UID, error) {
	uids, err := s.search(&imap.SearchCriteria{
		Header:  []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: msgID}},
		NotFlag: []imap.Flag{imap.FlagDeleted},
	})
	if err != nil || len(uids) == 0 {
		return 0, err
	}
	// SEARCH HEADER matches substrings: confirm the exact id.
	msgs, err := s.ic.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{UID: true, Envelope: true}).Collect()
	if err != nil {
		return 0, s.wrap("fetch", err)
	}
	var best imap.UID
	for _, m := range msgs {
		if m.Envelope != nil && trimID(m.Envelope.MessageID) == trimID(msgID) && m.UID > best {
			best = m.UID
		}
	}
	return best, nil
}
