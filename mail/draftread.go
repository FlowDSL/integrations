package mail

import (
	"context"
	"errors"
	"unicode/utf8"
)

// DraftNow is a saved draft as it is in the mailbox at the moment it is read.
type DraftNow struct {
	To      []string // recipient addresses only, no display names, in order
	Cc      []string
	Subject string
	Text    string // the body as plain text, at most MaxDraftText bytes; cut at a rune boundary if longer
	Cut     bool   // true when Text was cut
}

// MaxDraftText bounds DraftNow.Text.
const MaxDraftText = 16 << 10

// ErrDraftGone is returned (wrapped) when the draft is no longer in the mailbox: sent, deleted or moved out of drafts.
var ErrDraftGone = errors.New("mail: the draft is no longer in the mailbox")

// DraftReader is implemented by a Mailbox that can read back a draft it saved.
// draftID is the DraftID that Draft returned.
//
// It is optional: a host asserts it (mb.(mail.DraftReader)) and falls back
// to what it drafted when the provider doesn't implement it. A read changes
// nothing in the mailbox (no read state, no flags).
type DraftReader interface {
	ReadDraft(ctx context.Context, draftID string) (DraftNow, error)
}

// CutDraftText bounds a draft's text to MaxDraftText bytes, cutting at a
// rune boundary, and reports whether it cut.
func CutDraftText(s string) (string, bool) {
	if len(s) <= MaxDraftText {
		return s, false
	}
	n := MaxDraftText
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}
