package gmail

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	netmail "net/mail"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-message/charset"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/packet"
)

type header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type body struct {
	Size         int    `json:"size"`
	Data         string `json:"data"`
	AttachmentID string `json:"attachmentId"`
}

type part struct {
	MimeType string   `json:"mimeType"`
	Filename string   `json:"filename"`
	Headers  []header `json:"headers"`
	Body     body     `json:"body"`
	Parts    []part   `json:"parts"`
}

type message struct {
	ID           string   `json:"id"`
	ThreadID     string   `json:"threadId"`
	LabelIDs     []string `json:"labelIds"`
	Snippet      string   `json:"snippet"`
	InternalDate string   `json:"internalDate"`
	Payload      *part    `json:"payload"`
	Raw          string   `json:"raw"`
}

type label struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

func (m *message) has(labelID string) bool {
	for _, l := range m.LabelIDs {
		if l == labelID {
			return true
		}
	}
	return false
}

func (m *message) received() time.Time {
	ms, err := strconv.ParseInt(m.InternalDate, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

func (p *part) header(name string) string {
	if p == nil {
		return ""
	}
	for _, h := range p.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

var words = &mime.WordDecoder{CharsetReader: charset.Reader}

func decodeWords(s string) string {
	if out, err := words.DecodeHeader(s); err == nil {
		return out
	}
	return s
}

func parseAddrs(s string) []packet.Address {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	p := netmail.AddressParser{WordDecoder: words}
	l, err := p.ParseList(s)
	if err != nil {
		return nil
	}
	out := make([]packet.Address, 0, len(l))
	for _, a := range l {
		out = append(out, packet.Address{Name: a.Name, Address: a.Address})
	}
	return out
}

func firstAddr(s string) packet.Address {
	if l := parseAddrs(s); len(l) > 0 {
		return l[0]
	}
	return packet.Address{}
}

// text returns the message's text: its first text/plain part, else its
// first text/html part turned into text.
func (p *part) text() string {
	var plain, html string
	var walk func(q *part)
	walk = func(q *part) {
		if q == nil || plain != "" {
			return
		}
		mt := strings.ToLower(q.MimeType)
		if q.Filename == "" && q.Body.Data != "" {
			switch {
			case mt == "text/plain" && plain == "":
				plain = decodeBody(q)
			case mt == "text/html" && html == "":
				html = htmlToText(decodeBody(q))
			}
		}
		for i := range q.Parts {
			walk(&q.Parts[i])
		}
	}
	walk(p)
	if strings.TrimSpace(plain) == "" {
		plain = html
	}
	return strings.TrimSpace(strings.ReplaceAll(plain, "\r\n", "\n"))
}

func decodeBody(q *part) string {
	raw, err := base64.URLEncoding.DecodeString(q.Body.Data)
	if err != nil {
		if raw, err = base64.RawURLEncoding.DecodeString(q.Body.Data); err != nil {
			return ""
		}
	}
	_, params, _ := mime.ParseMediaType(q.header("Content-Type"))
	cs := strings.ToLower(params["charset"])
	if cs == "" || cs == "utf-8" || cs == "us-ascii" || utf8.Valid(raw) && cs == "" {
		return string(raw)
	}
	r, err := charset.Reader(cs, bytes.NewReader(raw))
	if err != nil {
		return string(raw)
	}
	b, _ := io.ReadAll(r)
	return string(b)
}

func (p *part) hasAttachments() bool {
	if p == nil {
		return false
	}
	if p.Filename != "" && p.Body.AttachmentID != "" {
		return true
	}
	for i := range p.Parts {
		if p.Parts[i].hasAttachments() {
			return true
		}
	}
	return false
}

func importance(p *part) string {
	imp := strings.ToLower(strings.TrimSpace(p.header("Importance")))
	pri := p.header("X-Priority")
	switch {
	case imp == "high" || imp == "low" || imp == "normal":
		return imp
	case strings.HasPrefix(pri, "1"), strings.HasPrefix(pri, "2"):
		return "high"
	case strings.HasPrefix(pri, "4"), strings.HasPrefix(pri, "5"):
		return "low"
	}
	return ""
}

func cut(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

func (c *Client) webLink(threadID string) string {
	return "https://mail.google.com/mail/u/?authuser=" + url.QueryEscape(c.acct.Address) + "#all/" + url.PathEscape(threadID)
}

func (c *Client) emailReceived(ctx context.Context, m *message, folder string, includeBody bool, maxBody int) packet.EmailReceived {
	p := m.Payload
	e := packet.EmailReceived{
		MessageID:         m.ID,
		ThreadID:          m.ThreadID,
		InternetMessageID: p.header("Message-ID"),
		From:              firstAddr(p.header("From")),
		To:                parseAddrs(p.header("To")),
		Cc:                parseAddrs(p.header("Cc")),
		ReplyTo:           parseAddrs(p.header("Reply-To")),
		Subject:           decodeWords(p.header("Subject")),
		ReceivedAt:        m.received(),
		Snippet:           cut(htmlUnescape(m.Snippet), 500),
		HasAttachments:    p.hasAttachments(),
		IsRead:            !m.has("UNREAD"),
		Importance:        importance(p),
		Folder:            folder,
		Labels:            c.labelNames(ctx, m.LabelIDs),
		WebLink:           c.webLink(m.ThreadID),
	}
	if includeBody {
		e.BodyText = cut(p.text(), maxBody)
	}
	return e
}

// labelNames lists the message's own labels by name; system labels (INBOX,
// UNREAD, CATEGORY_* …) are left out.
func (c *Client) labelNames(ctx context.Context, ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	all, err := c.allLabels(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, id := range ids {
		if l, ok := all[id]; ok && l.Type == "user" {
			out = append(out, l.Name)
		}
	}
	return out
}

func (c *Client) allLabels(ctx context.Context) (map[string]label, error) {
	if c.labels != nil {
		return c.labels, nil
	}
	var resp struct {
		Labels []label `json:"labels"`
	}
	if err := c.call(ctx, http.MethodGet, "/labels", nil, nil, &resp); err != nil {
		return nil, err
	}
	c.labels = make(map[string]label, len(resp.Labels))
	for _, l := range resp.Labels {
		c.labels[l.ID] = l
	}
	return c.labels, nil
}

// system folders: names people type → Gmail system label. "archive" has
// no label: it means "not in the inbox".
var system = map[string]string{
	"inbox": "INBOX", "sent": "SENT", "sent items": "SENT", "sentitems": "SENT", "sent mail": "SENT",
	"drafts": "DRAFT", "draft": "DRAFT", "spam": "SPAM", "junk": "SPAM", "junk email": "SPAM", "junkemail": "SPAM",
	"trash": "TRASH", "deleted": "TRASH", "deleted items": "TRASH", "deleteditems": "TRASH", "bin": "TRASH",
	"starred": "STARRED", "important": "IMPORTANT",
}

const archive = "archive"

// labelID resolves a folder or label name: a system label, "archive", or
// a user label of that name, created when create is set.
func (c *Client) labelID(ctx context.Context, name string, create bool) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Inbox"
	}
	if id, ok := system[strings.ToLower(name)]; ok {
		return id, nil
	}
	if strings.EqualFold(name, archive) || strings.EqualFold(name, "all mail") {
		return archive, nil
	}
	all, err := c.allLabels(ctx)
	if err != nil {
		return "", err
	}
	for _, l := range all {
		if strings.EqualFold(l.Name, name) {
			return l.ID, nil
		}
	}
	if !create {
		return "", &Error{Status: http.StatusNotFound, Reason: "notFound", Message: fmt.Sprintf("no label named %q", name)}
	}
	var l label
	err = c.call(ctx, http.MethodPost, "/labels", nil, map[string]string{"name": name, "labelListVisibility": "labelShow", "messageListVisibility": "show"}, &l)
	var ge *Error
	if errors.As(err, &ge) && ge.Status == http.StatusConflict {
		c.labels = nil // made meanwhile: look it up again
		return c.labelID(ctx, name, false)
	}
	if err != nil {
		return "", err
	}
	c.labels[l.ID] = l
	return l.ID, nil
}

func (c *Client) get(ctx context.Context, id, format string) (*message, error) {
	var m message
	q := url.Values{"format": {format}}
	if format == "metadata" {
		q["metadataHeaders"] = []string{"Message-ID", "References", "In-Reply-To", "Subject", "From", "To", "Cc", "Reply-To"}
	}
	if err := c.call(ctx, http.MethodGet, "/messages/"+url.PathEscape(id), q, nil, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// cursor is the mail-new position: a historyId, plus the poll time for when
// Google has expired that historyId.
type cursor struct {
	V     int    `json:"v"`
	H     string `json:"h"`
	Since int64  `json:"since"`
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
	if err != nil || c.V != 1 || c.H == "" {
		return cursor{}, errors.New("gmail: unreadable mail cursor")
	}
	return c, nil
}

func (c *Client) historyID(ctx context.Context) (string, error) {
	var p struct {
		HistoryID string `json:"historyId"`
	}
	if err := c.call(ctx, http.MethodGet, "/profile", nil, nil, &p); err != nil {
		return "", err
	}
	return p.HistoryID, nil
}

// New returns the messages added to the folder's label since the cursor,
// oldest first, and the cursor to commit once they are handled. An empty
// cursor starts from now and reads nothing.
func (c *Client) New(ctx context.Context, cur string, opt mail.NewOptions) ([]packet.EmailReceived, string, error) {
	now := c.now().UTC()
	if cur == "" {
		h, err := c.historyID(ctx)
		if err != nil {
			return nil, "", err
		}
		return nil, encodeCursor(cursor{H: h, Since: now.Unix()}), nil
	}
	pos, err := decodeCursor(cur)
	if err != nil {
		return nil, "", err
	}
	folder := opt.Folder
	if folder == "" {
		folder = "Inbox"
	}
	lid, err := c.labelID(ctx, folder, false)
	if err != nil {
		return nil, "", err
	}
	if lid == archive {
		return nil, "", &Error{Status: http.StatusBadRequest, Reason: "unsupported", Message: "new mail can't be watched in Archive; pick a label"}
	}
	format := "metadata"
	if opt.IncludeBody {
		format = "full"
	}
	ids, next, err := c.historyAdded(ctx, pos.H, lid)
	if IsNotFound(err) {
		// The historyId expired (Google keeps about a week): search
		// instead, from a minute before the last poll. The overlap can
		// deliver a message twice, never lose one; flows are idempotent
		// per message.
		if next, err = c.historyID(ctx); err != nil {
			return nil, "", err
		}
		ids, err = c.search(ctx, lid, fmt.Sprintf("after:%d", pos.Since-60), 500)
	}
	if err != nil {
		return nil, "", err
	}
	var out []packet.EmailReceived
	for _, id := range ids {
		m, err := c.get(ctx, id, format)
		if IsNotFound(err) {
			continue // deleted since
		}
		if err != nil {
			return nil, "", err
		}
		if !m.has(lid) || m.has("DRAFT") {
			continue
		}
		out = append(out, c.emailReceived(ctx, m, folder, opt.IncludeBody, opt.MaxBodyChars))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ReceivedAt.Before(out[j].ReceivedAt) })
	return out, encodeCursor(cursor{H: next, Since: now.Unix()}), nil
}

// historyAdded lists the ids of messages added with the label since
// startHistoryID, oldest first, and the historyId to continue from.
func (c *Client) historyAdded(ctx context.Context, start, labelID string) ([]string, string, error) {
	q := url.Values{"startHistoryId": {start}, "historyTypes": {"messageAdded"}, "labelId": {labelID}, "maxResults": {"500"}}
	var ids []string
	seen := map[string]bool{}
	next := start
	for page := 0; page < c.maxPages; page++ {
		var resp struct {
			History []struct {
				ID            string `json:"id"`
				MessagesAdded []struct {
					Message message `json:"message"`
				} `json:"messagesAdded"`
			} `json:"history"`
			NextPageToken string `json:"nextPageToken"`
			HistoryID     string `json:"historyId"`
		}
		if err := c.call(ctx, http.MethodGet, "/history", q, nil, &resp); err != nil {
			return nil, "", err
		}
		for _, h := range resp.History {
			for _, a := range h.MessagesAdded {
				if !seen[a.Message.ID] {
					seen[a.Message.ID] = true
					ids = append(ids, a.Message.ID)
				}
			}
			next = h.ID
		}
		if resp.NextPageToken == "" {
			if resp.HistoryID != "" {
				next = resp.HistoryID
			}
			return ids, next, nil
		}
		q.Set("pageToken", resp.NextPageToken)
	}
	// More than maxPages: continue from the last record read next time.
	return ids, next, nil
}

// search lists message ids with the label and query, newest first.
func (c *Client) search(ctx context.Context, labelID, query string, max int) ([]string, error) {
	q := url.Values{"maxResults": {strconv.Itoa(min(max, 500))}}
	if labelID != "" && labelID != archive {
		q.Set("labelIds", labelID)
	}
	if query != "" {
		q.Set("q", query)
	}
	var ids []string
	for page := 0; page < c.maxPages && len(ids) < max; page++ {
		var resp struct {
			Messages      []message `json:"messages"`
			NextPageToken string    `json:"nextPageToken"`
		}
		if err := c.call(ctx, http.MethodGet, "/messages", q, nil, &resp); err != nil {
			return nil, err
		}
		for _, m := range resp.Messages {
			ids = append(ids, m.ID)
		}
		if resp.NextPageToken == "" {
			break
		}
		q.Set("pageToken", resp.NextPageToken)
	}
	if len(ids) > max {
		ids = ids[:max]
	}
	return ids, nil
}

// Recent returns the newest messages with the folder's label, newest first.
// It reads only: no history cursor moves and UNREAD stays as it is.
func (c *Client) Recent(ctx context.Context, opt mail.RecentOptions) ([]packet.EmailReceived, error) {
	folder := opt.Folder
	if folder == "" {
		folder = "Inbox"
	}
	limit := opt.Limit
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	lid, err := c.labelID(ctx, folder, false)
	if err != nil {
		return nil, err
	}
	query := ""
	if lid == archive {
		query = "-in:inbox -in:sent -in:drafts -in:spam -in:trash"
	}
	ids, err := c.search(ctx, lid, query, limit)
	if err != nil {
		return nil, err
	}
	format := "metadata"
	if opt.IncludeBody {
		format = "full"
	}
	out := make([]packet.EmailReceived, 0, len(ids))
	for _, id := range ids {
		m, err := c.get(ctx, id, format)
		if IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, c.emailReceived(ctx, m, folder, opt.IncludeBody, opt.MaxBodyChars))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ReceivedAt.After(out[j].ReceivedAt) })
	return out, nil
}

// listScan bounds how many ids of a window List looks at, oldest first: the
// newest listScan emails of the window (two list pages), of which it returns
// the oldest. A window with more says so (more = true).
const listScan = 1000

// List returns the emails with the folder's label received in [After,
// Before), oldest first unless NewestFirst, leaving out those with any of
// ExcludeLabels. It reads only. The exclusion is asked of Gmail's search
// (-label:) and checked again on every message read, so a label name the
// search spells differently still excludes.
func (c *Client) List(ctx context.Context, opt mail.ListOptions) ([]packet.EmailReceived, bool, error) {
	folder := opt.Folder
	if folder == "" {
		folder = "Inbox"
	}
	limit := opt.Limit
	if limit <= 0 || limit > mail.MaxList {
		limit = mail.MaxList
	}
	lid, err := c.labelID(ctx, folder, false)
	if err != nil {
		return nil, false, err
	}
	var terms []string
	if lid == archive {
		terms = append(terms, "-in:inbox -in:sent -in:drafts -in:spam -in:trash")
	}
	// Gmail's after: and before: take seconds; the exact bounds are checked
	// on each message below.
	if !opt.After.IsZero() {
		terms = append(terms, "after:"+strconv.FormatInt(opt.After.Unix()-1, 10))
	}
	if !opt.Before.IsZero() {
		terms = append(terms, "before:"+strconv.FormatInt(opt.Before.Unix()+1, 10))
	}
	excluded := map[string]bool{}
	for _, name := range opt.ExcludeLabels {
		if strings.TrimSpace(name) == "" {
			continue
		}
		id, err := c.labelID(ctx, name, false)
		if IsNotFound(err) {
			continue // no such label yet: nothing carries it
		}
		if err != nil {
			return nil, false, err
		}
		excluded[id] = true
		terms = append(terms, "-label:"+labelTerm(name))
	}
	scan := listScan
	if opt.NewestFirst {
		scan = min(listScan, 4*limit+1)
	}
	ids, err := c.search(ctx, lid, strings.Join(terms, " "), scan)
	if err != nil {
		return nil, false, err
	}
	more := len(ids) >= scan
	if !opt.NewestFirst {
		for i, j := 0, len(ids)-1; i < j; i, j = i+1, j-1 {
			ids[i], ids[j] = ids[j], ids[i]
		}
	}
	format := "metadata"
	if opt.IncludeBody {
		format = "full"
	}
	out := make([]packet.EmailReceived, 0, min(limit, len(ids)))
next:
	for _, id := range ids {
		if len(out) == limit {
			more = true
			break
		}
		m, err := c.get(ctx, id, format)
		if IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		for _, l := range m.LabelIDs {
			if excluded[l] {
				continue next
			}
		}
		at := m.received()
		if (!opt.After.IsZero() && at.Before(opt.After)) || (!opt.Before.IsZero() && !at.Before(opt.Before)) {
			continue
		}
		out = append(out, c.emailReceived(ctx, m, folder, opt.IncludeBody, opt.MaxBodyChars))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if opt.NewestFirst {
			return out[i].ReceivedAt.After(out[j].ReceivedAt)
		}
		return out[i].ReceivedAt.Before(out[j].ReceivedAt)
	})
	return out, more, nil
}

// labelTerm spells a label name for Gmail's search: lower case, spaces and
// slashes as hyphens, quoted when anything else is left.
func labelTerm(name string) string {
	t := strings.NewReplacer(" ", "-", "/", "-").Replace(strings.ToLower(strings.TrimSpace(name)))
	if strings.ContainsAny(t, `"():{}`) {
		return `"` + strings.ReplaceAll(t, `"`, "") + `"`
	}
	return t
}

var _ mail.Lister = (*Client)(nil)

// Thread returns the message's conversation, oldest first.
func (c *Client) Thread(ctx context.Context, messageID string, opt mail.ThreadOptions) (packet.MailThread, error) {
	m, err := c.get(ctx, messageID, "minimal")
	if err != nil {
		return packet.MailThread{}, err
	}
	var t struct {
		ID       string    `json:"id"`
		Messages []message `json:"messages"`
	}
	if err := c.call(ctx, http.MethodGet, "/threads/"+url.PathEscape(m.ThreadID), url.Values{"format": {"full"}}, nil, &t); err != nil {
		return packet.MailThread{}, err
	}
	msgs := t.Messages[:0]
	for _, x := range t.Messages {
		if !x.has("DRAFT") {
			msgs = append(msgs, x)
		}
	}
	sort.SliceStable(msgs, func(i, j int) bool { return msgs[i].received().Before(msgs[j].received()) })
	if opt.MaxMessages > 0 && len(msgs) > opt.MaxMessages {
		msgs = msgs[len(msgs)-opt.MaxMessages:]
	}
	out := packet.MailThread{ThreadID: m.ThreadID, Messages: make([]packet.ThreadMessage, 0, len(msgs))}
	for i := range msgs {
		x := &msgs[i]
		from := firstAddr(x.Payload.header("From"))
		out.Messages = append(out.Messages, packet.ThreadMessage{
			MessageID: x.ID, From: from, To: parseAddrs(x.Payload.header("To")), Cc: parseAddrs(x.Payload.header("Cc")),
			SentAt: x.received(), BodyText: cut(x.Payload.text(), opt.MaxBodyChars),
			FromOwner: strings.EqualFold(from.Address, c.acct.Address) || x.has("SENT"),
		})
	}
	return out, nil
}

// Label adds a Gmail label, created when missing and createIfMissing is set.
func (c *Client) Label(ctx context.Context, req packet.MailChangeRequested, createIfMissing bool) (packet.MailChanged, error) {
	if strings.TrimSpace(req.Label) == "" {
		return packet.MailChanged{}, errors.New("gmail: label is empty")
	}
	m, err := c.get(ctx, req.MessageID, "minimal")
	if err != nil {
		return packet.MailChanged{}, err
	}
	lid, err := c.labelID(ctx, req.Label, createIfMissing)
	if err != nil {
		return packet.MailChanged{}, err
	}
	if lid == archive {
		return packet.MailChanged{}, errors.New("gmail: Archive is not a label; use mail-move")
	}
	if m.has(lid) {
		return packet.MailChanged{MessageID: req.MessageID, Change: "unchanged", Label: req.Label}, nil
	}
	if err := c.call(ctx, http.MethodPost, "/messages/"+url.PathEscape(req.MessageID)+"/modify", nil, map[string]any{"addLabelIds": []string{lid}}, nil); err != nil {
		return packet.MailChanged{}, err
	}
	return packet.MailChanged{MessageID: req.MessageID, Change: "labelled", Label: req.Label}, nil
}

// Move gives the message the folder's label and takes it out of the inbox,
// which is what moving means in Gmail. "Archive" only leaves the inbox,
// "Inbox" puts it back, "Trash" trashes it. Other labels the message has
// stay.
func (c *Client) Move(ctx context.Context, req packet.MailChangeRequested, createIfMissing bool) (packet.MailChanged, error) {
	if strings.TrimSpace(req.Folder) == "" {
		return packet.MailChanged{}, errors.New("gmail: folder is empty")
	}
	lid, err := c.labelID(ctx, req.Folder, createIfMissing)
	if err != nil {
		return packet.MailChanged{}, err
	}
	m, err := c.get(ctx, req.MessageID, "minimal")
	if err != nil {
		return packet.MailChanged{}, err
	}
	done := packet.MailChanged{MessageID: req.MessageID, Change: "unchanged", Folder: req.Folder}
	path := "/messages/" + url.PathEscape(req.MessageID)
	switch lid {
	case archive:
		if !m.has("INBOX") {
			return done, nil
		}
		err = c.call(ctx, http.MethodPost, path+"/modify", nil, map[string]any{"removeLabelIds": []string{"INBOX"}}, nil)
	case "TRASH":
		if m.has("TRASH") {
			return done, nil
		}
		err = c.call(ctx, http.MethodPost, path+"/trash", nil, nil, nil)
	case "INBOX":
		if m.has("INBOX") {
			return done, nil
		}
		err = c.call(ctx, http.MethodPost, path+"/modify", nil, map[string]any{"addLabelIds": []string{"INBOX"}}, nil)
	default:
		if m.has(lid) && !m.has("INBOX") {
			return done, nil
		}
		err = c.call(ctx, http.MethodPost, path+"/modify", nil, map[string]any{"addLabelIds": []string{lid}, "removeLabelIds": []string{"INBOX"}}, nil)
	}
	if err != nil {
		return packet.MailChanged{}, err
	}
	done.Change = "moved"
	return done, nil
}

// stampID is the Message-ID a draft or forward made for an idempotency key
// gets, so a retry finds it instead of making another.
func (c *Client) stampID(kind, key string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + c.acct.Address + "\x00" + key))
	domain := "flowdsl.invalid"
	if i := strings.LastIndexByte(c.acct.Address, '@'); i >= 0 && i < len(c.acct.Address)-1 {
		domain = c.acct.Address[i+1:]
	}
	return "<flowdsl." + hex.EncodeToString(sum[:16]) + "@" + domain + ">"
}

type draft struct {
	ID      string  `json:"id"`
	Message message `json:"message"`
}

// findDraft returns the draft whose message has this Message-ID.
func (c *Client) findDraft(ctx context.Context, msgID string) (*draft, error) {
	var resp struct {
		Drafts []draft `json:"drafts"`
	}
	if err := c.call(ctx, http.MethodGet, "/drafts", url.Values{"q": {"rfc822msgid:" + msgID}, "maxResults": {"1"}}, nil, &resp); err != nil {
		return nil, err
	}
	if len(resp.Drafts) == 0 {
		return nil, nil
	}
	return &resp.Drafts[0], nil
}

// findSent returns the id of a sent message with this Message-ID.
func (c *Client) findSent(ctx context.Context, msgID string) (string, error) {
	ids, err := c.search(ctx, "SENT", "rfc822msgid:"+msgID, 1)
	if err != nil || len(ids) == 0 {
		return "", err
	}
	return ids[0], nil
}

// draftID joins Gmail's draft id and the key's stamp, so Send can tell a
// sent draft from a deleted one after Gmail removes the draft.
func draftID(gmailID, stamp string) string {
	return gmailID + "~" + base64.RawURLEncoding.EncodeToString([]byte(stamp))
}

func splitDraftID(s string) (gmailID, stamp string) {
	i := strings.LastIndexByte(s, '~')
	if i < 0 {
		return s, ""
	}
	b, err := base64.RawURLEncoding.DecodeString(s[i+1:])
	if err != nil {
		return s, ""
	}
	return s[:i], string(b)
}

// Draft saves a draft: a reply in the thread when InReplyTo is set (Gmail
// threads it; the original is not quoted), otherwise a new message. It
// never sends.
func (c *Client) Draft(ctx context.Context, req packet.DraftRequested) (packet.DraftSaved, error) {
	if req.IdempotencyKey == "" {
		return packet.DraftSaved{}, errors.New("gmail: idempotencyKey is required")
	}
	stamp := c.stampID("draft", req.IdempotencyKey)
	if d, err := c.findDraft(ctx, stamp); err != nil {
		return packet.DraftSaved{}, err
	} else if d != nil {
		return packet.DraftSaved{DraftID: draftID(d.ID, stamp), ThreadID: d.Message.ThreadID, WebLink: c.webLink(d.Message.ThreadID)}, nil
	}
	var orig *message
	if req.InReplyTo != "" {
		var err error
		if orig, err = c.get(ctx, req.InReplyTo, "metadata"); err != nil {
			return packet.DraftSaved{}, err
		}
	}
	if orig != nil {
		if len(req.To) == 0 {
			to, err := mail.ReplyRecipients(firstAddr(orig.Payload.header("From")), parseAddrs(orig.Payload.header("Reply-To")))
			if err != nil {
				return packet.DraftSaved{}, err
			}
			req.To = to
		}
		if req.Subject == "" {
			req.Subject = mail.ReplySubject(decodeWords(orig.Payload.header("Subject")))
		}
	}
	raw, err := buildDraft(c.acct.Address, stamp, c.now(), req, orig)
	if err != nil {
		return packet.DraftSaved{}, err
	}
	msg := map[string]any{"raw": base64.URLEncoding.EncodeToString(raw)}
	if orig != nil {
		msg["threadId"] = orig.ThreadID
	}
	var d draft
	if err := c.call(ctx, http.MethodPost, "/drafts", nil, map[string]any{"message": msg}, &d); err != nil {
		return packet.DraftSaved{}, err
	}
	return packet.DraftSaved{DraftID: draftID(d.ID, stamp), ThreadID: d.Message.ThreadID, WebLink: c.webLink(d.Message.ThreadID)}, nil
}

func approved(a packet.Approval) bool { return a.By != "" && !a.At.IsZero() }

// Send sends a saved draft, refusing without an approval. When the draft is
// gone it looks for the sent message by the draft's Message-ID: found means
// a retry after the send, and it reports that send instead of sending
// again; not found is an error, never a second send.
func (c *Client) Send(ctx context.Context, req packet.DraftApproved) (packet.MailSent, error) {
	if !approved(req.Approval) {
		return packet.MailSent{}, connect.ErrNotApproved
	}
	gid, stamp := splitDraftID(req.DraftID)
	var d draft
	err := c.call(ctx, http.MethodGet, "/drafts/"+url.PathEscape(gid), url.Values{"format": {"minimal"}}, nil, &d)
	if IsNotFound(err) {
		if stamp != "" {
			if id, err := c.findSent(ctx, stamp); err != nil {
				return packet.MailSent{}, err
			} else if id != "" {
				m, err := c.get(ctx, id, "minimal")
				if err != nil {
					return packet.MailSent{}, err
				}
				return packet.MailSent{MessageID: id, SentAt: m.received()}, nil
			}
		}
		return packet.MailSent{}, &Error{Status: http.StatusNotFound, Reason: "notFound", Message: "the draft is gone and no sent message matches it"}
	}
	if err != nil {
		return packet.MailSent{}, err
	}
	var sent message
	if err := c.call(ctx, http.MethodPost, "/drafts/send", nil, map[string]string{"id": gid}, &sent); err != nil {
		return packet.MailSent{}, err
	}
	return packet.MailSent{MessageID: sent.ID, SentAt: c.now().UTC()}, nil
}

// Forward forwards a message with the original attached whole
// (message/rfc822), refusing without an approval. The forward is made as a
// draft stamped with the idempotency key and then sent, so a retry finds
// the draft (and sends it) or the sent message (and stops).
func (c *Client) Forward(ctx context.Context, req packet.ForwardApproved) (packet.MailSent, error) {
	if !approved(req.Approval) {
		return packet.MailSent{}, connect.ErrNotApproved
	}
	if req.IdempotencyKey == "" {
		return packet.MailSent{}, errors.New("gmail: idempotencyKey is required")
	}
	if len(req.To) == 0 {
		return packet.MailSent{}, errors.New("gmail: forward has no recipients")
	}
	stamp := c.stampID("forward", req.IdempotencyKey)
	if id, err := c.findSent(ctx, stamp); err != nil {
		return packet.MailSent{}, err
	} else if id != "" {
		m, err := c.get(ctx, id, "minimal")
		if err != nil {
			return packet.MailSent{}, err
		}
		return packet.MailSent{MessageID: id, SentAt: m.received()}, nil
	}
	d, err := c.findDraft(ctx, stamp)
	if err != nil {
		return packet.MailSent{}, err
	}
	if d == nil {
		orig, err := c.get(ctx, req.MessageID, "raw")
		if err != nil {
			return packet.MailSent{}, err
		}
		origRaw, err := base64.URLEncoding.DecodeString(orig.Raw)
		if err != nil {
			if origRaw, err = base64.RawURLEncoding.DecodeString(orig.Raw); err != nil {
				return packet.MailSent{}, fmt.Errorf("gmail: read original: %w", err)
			}
		}
		raw, err := buildForward(c.acct.Address, stamp, c.now(), req, origRaw)
		if err != nil {
			return packet.MailSent{}, err
		}
		d = &draft{}
		if err := c.call(ctx, http.MethodPost, "/drafts", nil, map[string]any{"message": map[string]any{"raw": base64.URLEncoding.EncodeToString(raw)}}, d); err != nil {
			return packet.MailSent{}, err
		}
	}
	var sent message
	if err := c.call(ctx, http.MethodPost, "/drafts/send", nil, map[string]string{"id": d.ID}, &sent); err != nil {
		return packet.MailSent{}, err
	}
	return packet.MailSent{MessageID: sent.ID, SentAt: c.now().UTC()}, nil
}
