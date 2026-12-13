package msgraph

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/packet"
)

// wellKnown maps folder names people type to Graph's well-known folder names.
var wellKnown = map[string]string{
	"inbox": "inbox", "archive": "archive", "drafts": "drafts",
	"sent": "sentitems", "sent items": "sentitems", "sentitems": "sentitems",
	"deleted": "deleteditems", "deleted items": "deleteditems", "deleteditems": "deleteditems", "trash": "deleteditems",
	"junk": "junkemail", "junk email": "junkemail", "junkemail": "junkemail", "spam": "junkemail",
}

// folderID resolves a folder name to its Graph id: a well-known name, or a
// top-level folder with that display name, created when create is set.
func (c *Client) folderID(ctx context.Context, name string, create bool) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "inbox"
	}
	var f struct {
		ID string `json:"id"`
	}
	if wk, ok := wellKnown[strings.ToLower(name)]; ok {
		err := c.call(ctx, http.MethodGet, "/me/mailFolders/"+wk, url.Values{"$select": {"id"}}, nil, &f)
		return f.ID, err
	}
	var page struct {
		Value []struct {
			ID string `json:"id"`
		} `json:"value"`
	}
	q := url.Values{"$filter": {"displayName eq " + odataString(name)}, "$select": {"id"}}
	if err := c.call(ctx, http.MethodGet, "/me/mailFolders", q, nil, &page); err != nil {
		return "", err
	}
	if len(page.Value) > 0 {
		return page.Value[0].ID, nil
	}
	if !create {
		return "", fmt.Errorf("msgraph: no folder named %q", name)
	}
	err := c.call(ctx, http.MethodPost, "/me/mailFolders", nil, map[string]any{"displayName": name}, &f)
	return f.ID, err
}

// cursor is the mail-new position: everything received at or before Since
// has been seen, and IDs lists the messages received exactly at Since, so
// the next "received at or after Since" query skips them.
type cursor struct {
	V     int       `json:"v"`
	Since time.Time `json:"since"`
	IDs   []string  `json:"ids,omitempty"`
}

func encodeCursor(c cursor) string {
	c.V = 1
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s string) (cursor, error) {
	var c cursor
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil || c.V != 1 || c.Since.IsZero() {
		return cursor{}, fmt.Errorf("msgraph: unreadable mail cursor")
	}
	return c, nil
}

// New returns messages received in the folder since the cursor, oldest
// first, and the cursor to commit once they are handled.
//
// An empty cursor starts from now: it returns no messages, only a cursor, so
// connecting a mailbox never replays its history. The position is the
// received time plus the ids seen at that instant, not a Graph delta link:
// a delta query's first call walks the whole folder.
func (c *Client) New(ctx context.Context, cur string, opt mail.NewOptions) ([]packet.EmailReceived, string, error) {
	if cur == "" {
		return nil, encodeCursor(cursor{Since: c.now().UTC().Truncate(time.Second)}), nil
	}
	pos, err := decodeCursor(cur)
	if err != nil {
		return nil, "", err
	}
	folder := opt.Folder
	if folder == "" {
		folder = "Inbox"
	}
	fid, err := c.folderID(ctx, folder, false)
	if err != nil {
		return nil, "", err
	}
	sel := messageSelect
	var prefer []string
	if opt.IncludeBody {
		sel += ",body"
		prefer = append(prefer, preferText)
	}
	q := url.Values{
		"$filter":  {"receivedDateTime ge " + pos.Since.UTC().Format(time.RFC3339)},
		"$orderby": {"receivedDateTime asc"},
		"$select":  {sel},
		"$top":     {"50"},
	}
	seen := make(map[string]bool, len(pos.IDs))
	for _, id := range pos.IDs {
		seen[id] = true
	}
	var out []packet.EmailReceived
	next := pos
	path := "/me/mailFolders/" + url.PathEscape(fid) + "/messages"
	for page := 0; page < c.maxPages && path != ""; page++ {
		var p messagePage
		if err := c.call(ctx, http.MethodGet, path, q, nil, &p, prefer...); err != nil {
			return nil, "", err
		}
		for i := range p.Value {
			m := &p.Value[i]
			if seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			out = append(out, m.emailReceived(folder, opt.IncludeBody, opt.MaxBodyChars))
			at := m.ReceivedDateTime.UTC()
			switch {
			case at.After(next.Since):
				next.Since, next.IDs = at, []string{m.ID}
			case at.Equal(next.Since):
				next.IDs = append(next.IDs, m.ID)
			}
		}
		path, q = p.NextLink, nil // a nextLink carries its own query
	}
	return out, encodeCursor(next), nil
}

// Recent returns the newest messages in the folder, newest first. It reads
// only, so read state and the mail-new cursor stay as they are.
func (c *Client) Recent(ctx context.Context, opt mail.RecentOptions) ([]packet.EmailReceived, error) {
	folder := opt.Folder
	if folder == "" {
		folder = "Inbox"
	}
	limit := opt.Limit
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	fid, err := c.folderID(ctx, folder, false)
	if err != nil {
		return nil, err
	}
	sel := messageSelect
	var prefer []string
	if opt.IncludeBody {
		sel += ",body"
		prefer = append(prefer, preferText)
	}
	q := url.Values{"$orderby": {"receivedDateTime desc"}, "$select": {sel}, "$top": {strconv.Itoa(limit)}}
	var p messagePage
	if err := c.call(ctx, http.MethodGet, "/me/mailFolders/"+url.PathEscape(fid)+"/messages", q, nil, &p, prefer...); err != nil {
		return nil, err
	}
	out := make([]packet.EmailReceived, 0, len(p.Value))
	for i := range p.Value {
		if len(out) == limit {
			break
		}
		out = append(out, p.Value[i].emailReceived(folder, opt.IncludeBody, opt.MaxBodyChars))
	}
	return out, nil
}

// List returns the folder's emails received in [After, Before), oldest
// first unless NewestFirst, leaving out those with any of ExcludeLabels as a
// category. It reads only. Categories are checked here rather than in the
// filter (a lambda on categories with not is not accepted on every
// mailbox), over at most maxPages pages of the window.
func (c *Client) List(ctx context.Context, opt mail.ListOptions) ([]packet.EmailReceived, bool, error) {
	folder := opt.Folder
	if folder == "" {
		folder = "Inbox"
	}
	limit := opt.Limit
	if limit <= 0 || limit > mail.MaxList {
		limit = mail.MaxList
	}
	fid, err := c.folderID(ctx, folder, false)
	if err != nil {
		return nil, false, err
	}
	sel := messageSelect
	var prefer []string
	if opt.IncludeBody {
		sel += ",body"
		prefer = append(prefer, preferText)
	}
	// receivedDateTime is always in the filter: Graph orders by a property
	// only when the filter names it first.
	after := opt.After
	if after.IsZero() {
		after = time.Unix(0, 0)
	}
	filter := "receivedDateTime ge " + after.UTC().Format(time.RFC3339)
	if !opt.Before.IsZero() {
		filter += " and receivedDateTime lt " + opt.Before.UTC().Format(time.RFC3339)
	}
	order := "receivedDateTime asc"
	if opt.NewestFirst {
		order = "receivedDateTime desc"
	}
	q := url.Values{"$filter": {filter}, "$orderby": {order}, "$select": {sel}, "$top": {strconv.Itoa(limit + 1)}}
	excluded := map[string]bool{}
	for _, l := range opt.ExcludeLabels {
		if l = strings.TrimSpace(l); l != "" {
			excluded[strings.ToLower(l)] = true
		}
	}
	out := make([]packet.EmailReceived, 0, limit)
	more := false
	path := "/me/mailFolders/" + url.PathEscape(fid) + "/messages"
pages:
	for page := 0; page < c.maxPages && path != ""; page++ {
		var p messagePage
		if err := c.call(ctx, http.MethodGet, path, q, nil, &p, prefer...); err != nil {
			return nil, false, err
		}
	msgs:
		for i := range p.Value {
			m := &p.Value[i]
			for _, cat := range m.Categories {
				if excluded[strings.ToLower(cat)] {
					continue msgs
				}
			}
			if len(out) == limit {
				more = true
				break pages
			}
			out = append(out, m.emailReceived(folder, opt.IncludeBody, opt.MaxBodyChars))
		}
		path, q = p.NextLink, nil
		if path != "" && page == c.maxPages-1 {
			more = true
		}
	}
	return out, more, nil
}

var _ mail.Lister = (*Client)(nil)

// Thread returns the message's conversation, oldest first, at most
// opt.MaxMessages (the newest ones).
func (c *Client) Thread(ctx context.Context, messageID string, opt mail.ThreadOptions) (packet.MailThread, error) {
	var m message
	if err := c.call(ctx, http.MethodGet, "/me/messages/"+url.PathEscape(messageID), url.Values{"$select": {"conversationId"}}, nil, &m); err != nil {
		return packet.MailThread{}, err
	}
	// $orderby with a conversationId filter is rejected by Graph as an
	// inefficient filter, so sort here.
	q := url.Values{
		"$filter": {"conversationId eq " + odataString(m.ConversationID)},
		"$select": {messageSelect + ",body"},
		"$top":    {"50"},
	}
	var p messagePage
	if err := c.call(ctx, http.MethodGet, "/me/messages", q, nil, &p, preferText); err != nil {
		return packet.MailThread{}, err
	}
	msgs := p.Value
	when := func(m message) time.Time {
		if !m.SentDateTime.IsZero() {
			return m.SentDateTime
		}
		return m.ReceivedDateTime
	}
	sort.SliceStable(msgs, func(i, j int) bool { return when(msgs[i]).Before(when(msgs[j])) })
	if opt.MaxMessages > 0 && len(msgs) > opt.MaxMessages {
		msgs = msgs[len(msgs)-opt.MaxMessages:]
	}
	t := packet.MailThread{ThreadID: m.ConversationID, Messages: make([]packet.ThreadMessage, 0, len(msgs))}
	for i := range msgs {
		x := &msgs[i]
		tm := packet.ThreadMessage{
			MessageID: x.ID,
			From:      addr(x.From),
			To:        addrs(x.ToRecipients),
			Cc:        addrs(x.CcRecipients),
			SentAt:    when(*x).UTC(),
			FromOwner: x.From != nil && strings.EqualFold(x.From.EmailAddress.Address, c.acct.Address),
		}
		if x.Body != nil {
			tm.BodyText = cut(x.Body.Content, opt.MaxBodyChars)
		}
		t.Messages = append(t.Messages, tm)
	}
	return t, nil
}

// Label adds an Outlook category. A category does not have to exist in the
// mailbox's category list to be set on a message, and creating one needs
// MailboxSettings.ReadWrite, which we don't ask for: createIfMissing has no
// effect here.
func (c *Client) Label(ctx context.Context, req packet.MailChangeRequested, _ bool) (packet.MailChanged, error) {
	if req.Label == "" {
		return packet.MailChanged{}, errors.New("msgraph: label is empty")
	}
	var m message
	path := "/me/messages/" + url.PathEscape(req.MessageID)
	if err := c.call(ctx, http.MethodGet, path, url.Values{"$select": {"categories"}}, nil, &m); err != nil {
		return packet.MailChanged{}, err
	}
	for _, cat := range m.Categories {
		if strings.EqualFold(cat, req.Label) {
			return packet.MailChanged{MessageID: req.MessageID, Change: "unchanged", Label: cat}, nil
		}
	}
	cats := append(append([]string{}, m.Categories...), req.Label)
	if err := c.call(ctx, http.MethodPatch, path, nil, map[string]any{"categories": cats}, nil); err != nil {
		return packet.MailChanged{}, err
	}
	return packet.MailChanged{MessageID: req.MessageID, Change: "labelled", Label: req.Label}, nil
}

// Move moves a message. With immutable ids the message keeps its id, so a
// retry sees it is already there and changes nothing.
func (c *Client) Move(ctx context.Context, req packet.MailChangeRequested, createIfMissing bool) (packet.MailChanged, error) {
	if req.Folder == "" {
		return packet.MailChanged{}, errors.New("msgraph: folder is empty")
	}
	dest, err := c.folderID(ctx, req.Folder, createIfMissing)
	if err != nil {
		return packet.MailChanged{}, err
	}
	var m message
	path := "/me/messages/" + url.PathEscape(req.MessageID)
	if err := c.call(ctx, http.MethodGet, path, url.Values{"$select": {"parentFolderId"}}, nil, &m); err != nil {
		return packet.MailChanged{}, err
	}
	if m.ParentFolderID == dest {
		return packet.MailChanged{MessageID: req.MessageID, Change: "unchanged", Folder: req.Folder}, nil
	}
	if err := c.call(ctx, http.MethodPost, path+"/move", nil, map[string]any{"destinationId": dest}, nil); err != nil {
		return packet.MailChanged{}, err
	}
	return packet.MailChanged{MessageID: req.MessageID, Change: "moved", Folder: req.Folder}, nil
}

// findByKey returns the message stamped with this idempotency key, if any.
func (c *Client) findByKey(ctx context.Context, key string) (*message, error) {
	q := url.Values{
		"$filter": {fmt.Sprintf("singleValueExtendedProperties/Any(ep: ep/id eq %s and ep/value eq %s)", odataString(IdempotencyProperty), odataString(key))},
		"$select": {"id,conversationId,isDraft,sentDateTime,webLink"},
		"$top":    {"1"},
	}
	var p messagePage
	if err := c.call(ctx, http.MethodGet, "/me/messages", q, nil, &p); err != nil {
		return nil, err
	}
	if len(p.Value) == 0 {
		return nil, nil
	}
	return &p.Value[0], nil
}

func stamp(key string) []extendedProperty {
	return []extendedProperty{{ID: IdempotencyProperty, Value: key}}
}

// Draft saves a draft in the owner's mailbox: a reply in the thread when
// InReplyTo is set (Outlook quotes the original under it and sets the
// subject), otherwise a new message. A reply with no To goes to the
// original's Reply-To, else its sender. It never sends.
func (c *Client) Draft(ctx context.Context, req packet.DraftRequested) (packet.DraftSaved, error) {
	if req.IdempotencyKey == "" {
		return packet.DraftSaved{}, errors.New("msgraph: idempotencyKey is required")
	}
	if found, err := c.findByKey(ctx, req.IdempotencyKey); err != nil {
		return packet.DraftSaved{}, err
	} else if found != nil {
		return packet.DraftSaved{DraftID: found.ID, ThreadID: found.ConversationID, WebLink: found.WebLink}, nil
	}
	if len(req.To) == 0 {
		if req.InReplyTo == "" {
			return packet.DraftSaved{}, errors.New("msgraph: a new message needs a recipient in to")
		}
		// Named explicitly rather than left to createReply, so every
		// provider applies the same rule (mail.ReplyRecipients).
		var orig message
		if err := c.call(ctx, http.MethodGet, "/me/messages/"+url.PathEscape(req.InReplyTo), url.Values{"$select": {"from,replyTo"}}, nil, &orig); err != nil {
			return packet.DraftSaved{}, err
		}
		to, err := mail.ReplyRecipients(addr(orig.From), addrs(orig.ReplyTo))
		if err != nil {
			return packet.DraftSaved{}, err
		}
		req.To = to
	}
	msg := map[string]any{
		"toRecipients":                  recipients(req.To),
		"singleValueExtendedProperties": stamp(req.IdempotencyKey),
	}
	if len(req.Cc) > 0 {
		msg["ccRecipients"] = recipients(req.Cc)
	}
	var d message
	if req.InReplyTo != "" {
		// The key goes in with the draft, in one call: a crash can't leave
		// an unstamped draft for a retry to duplicate.
		body := map[string]any{"message": msg, "comment": req.BodyText}
		if err := c.call(ctx, http.MethodPost, "/me/messages/"+url.PathEscape(req.InReplyTo)+"/createReply", nil, body, &d); err != nil {
			return packet.DraftSaved{}, err
		}
	} else {
		msg["subject"] = req.Subject
		msg["body"] = itemBody{ContentType: "Text", Content: req.BodyText}
		if err := c.call(ctx, http.MethodPost, "/me/messages", nil, msg, &d); err != nil {
			return packet.DraftSaved{}, err
		}
	}
	return packet.DraftSaved{DraftID: d.ID, ThreadID: d.ConversationID, WebLink: d.WebLink}, nil
}

func approved(a packet.Approval) bool { return a.By != "" && !a.At.IsZero() }

// Send sends a saved draft. It refuses without an approval. If the draft was
// already sent (a retry after a crash), it reports that send instead of
// sending again.
func (c *Client) Send(ctx context.Context, req packet.DraftApproved) (packet.MailSent, error) {
	if !approved(req.Approval) {
		return packet.MailSent{}, connect.ErrNotApproved
	}
	var m message
	path := "/me/messages/" + url.PathEscape(req.DraftID)
	if err := c.call(ctx, http.MethodGet, path, url.Values{"$select": {"id,isDraft,sentDateTime"}}, nil, &m); err != nil {
		return packet.MailSent{}, err
	}
	if !m.IsDraft {
		return packet.MailSent{MessageID: req.DraftID, SentAt: m.SentDateTime.UTC()}, nil
	}
	if err := c.call(ctx, http.MethodPost, path+"/send", nil, nil, nil); err != nil {
		return packet.MailSent{}, err
	}
	return packet.MailSent{MessageID: req.DraftID, SentAt: c.now().UTC()}, nil
}

// Forward forwards a message. It refuses without an approval. The forward is
// made as a stamped draft and then sent, so a retry finds it and does not
// forward twice.
func (c *Client) Forward(ctx context.Context, req packet.ForwardApproved) (packet.MailSent, error) {
	if !approved(req.Approval) {
		return packet.MailSent{}, connect.ErrNotApproved
	}
	if req.IdempotencyKey == "" {
		return packet.MailSent{}, errors.New("msgraph: idempotencyKey is required")
	}
	if len(req.To) == 0 {
		return packet.MailSent{}, errors.New("msgraph: forward has no recipients")
	}
	d, err := c.findByKey(ctx, req.IdempotencyKey)
	if err != nil {
		return packet.MailSent{}, err
	}
	if d != nil && !d.IsDraft {
		return packet.MailSent{MessageID: d.ID, SentAt: d.SentDateTime.UTC()}, nil
	}
	if d == nil {
		body := map[string]any{
			"toRecipients": recipients(req.To),
			"comment":      req.Comment,
			"message":      map[string]any{"singleValueExtendedProperties": stamp(req.IdempotencyKey)},
		}
		d = &message{}
		if err := c.call(ctx, http.MethodPost, "/me/messages/"+url.PathEscape(req.MessageID)+"/createForward", nil, body, d); err != nil {
			return packet.MailSent{}, err
		}
	}
	if err := c.call(ctx, http.MethodPost, "/me/messages/"+url.PathEscape(d.ID)+"/send", nil, nil, nil); err != nil {
		return packet.MailSent{}, err
	}
	return packet.MailSent{MessageID: d.ID, SentAt: c.now().UTC()}, nil
}
