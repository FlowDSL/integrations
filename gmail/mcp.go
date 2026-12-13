package gmail

// Gmail over Google's MCP server: a second transport behind mail.Mailbox.
//
// It is OFF by default. Importing this package still registers only the REST
// client for the "google" provider, and mail.Open("google") still returns a
// *Client. A host opts in by building the MCP client itself:
//
//	mb, err := gmail.NewMCP(acct)            // *MCPClient, a mail.Mailbox
//
// or by registering the opener under a provider name of its own choosing:
//
//	mail.Register("google-mcp", gmail.MCPOpener())
//
// Why it exists: Google's Workspace AI Tools Addendum requires AI-driven
// access to Gmail to use Google's MCP server from 2027-02-01 (coded ADR-027).
// The token is the same OAuth access token (scope gmail.modify); the OAuth
// client must be marked "AI-powered agent" in the Google console.
//
// The tools are narrower than the REST API, so this is not a drop-in. Every
// difference is either a typed error or a documented weaker behaviour:
//
//   - Move out of the inbox (archive, and any move that leaves INBOX) and
//     Move to Trash need a person to confirm every call (MCP form
//     elicitation). This client has no person to ask, so Google answers
//     JSON-RPC -32021 and the client returns an error for which
//     errors.Is(err, ErrConfirmationRequired) holds. Nothing is changed.
//     Moves that only add labels (the message is already out of the inbox),
//     and Move to Inbox, work.
//   - create_draft cannot set a Message-ID header, so the REST client's
//     idempotency stamp is lost. A retried Draft is found instead by this
//     client's own memory of the key (same process) and by comparing the
//     request with the newest drafts (WithDraftLookup, default 10): same
//     thread, recipients, subject and body. A retry in another process
//     whose draft falls outside that window can leave a duplicate draft.
//     Drafts never send, so a duplicate is clutter, not a second mail.
//   - A reply draft keeps the thread (threadId) but has no In-Reply-To or
//     References and no quoted original; the subject is set here ("Re: ").
//     It threads in Gmail only, not in the recipient's mail client.
//   - A reply draft with no To needs the original's Reply-To, which the read
//     tools do not return. It is read from the original as RAW (works on
//     messages without attachments); when that fails Draft returns an error
//     wrapping ErrNotSupportedOverMCP asking for To, never a guess.
//   - Forward puts the original inline in the body, not attached whole.
//     forward sends at once, with no draft to find again, so a retry could
//     send twice: this client remembers the key (same process) and looks in
//     Sent for a forward of that message to those recipients in the last
//     WithForwardLookup window (default 1h) before sending.
//   - Send of a draft that is gone ("draft could not be found") cannot tell
//     "already sent" from "never existed": the draft id carries the draft's
//     subject, recipients and creation time, and a search of Sent for them
//     decides. Found means a retry after the send and is reported as the
//     send; not found is the tool's error, never a second send.
//   - Reads carry no Message-ID, In-Reply-To or Reply-To header:
//     EmailReceived.InternetMessageID and ReplyTo stay empty.
//   - Send and Forward are absent on the "self" endpoint (DefaultMCPSelfURL).
//
// New mail: the cursor is the last seen internalDate (epoch) plus the ids
// seen in that second; New runs search_threads "after:<epoch seconds>" (exact
// to the second, newest first) and reads the threads it finds. With
// WithInboxCountCheck the cursor also holds the Inbox counts from
// list_labels (messagesTotal, messagesUnread, threadsTotal, threadsUnread,
// 1 request instead of search_threads' 10): when all four equal the cursor's
// the poll stops there. A message that arrives and is read while another
// leaves the inbox between two checks leaves the counts unchanged, so a full
// search still runs when the last one is older than the safety interval.
//
// Not tested against live Google: the tests run against recorded-shape fake
// JSON-RPC responses. The request shapes follow the 2026-12-11 spike; the
// response shapes of get_thread, list_drafts and the address fields are
// decoded leniently because the spike did not record them.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	netmail "net/mail"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/packet"
)

// MCPClient talks to Gmail through Google's MCP server as one account. It
// implements mail.Mailbox. It is not registered for any provider.
type MCPClient struct {
	acct       connect.Account
	endpoint   string
	hc         *http.Client
	now        func() time.Time
	maxRetries int
	maxWait    time.Duration
	maxPages   int
	pageSize   int

	countCheck  bool
	safety      time.Duration
	draftLookup int
	fwdLookback time.Duration
	labelsMu    sync.Mutex
	labels      map[string]mcpLabel // by id, loaded once
	doneMu      sync.Mutex
	drafts      map[string]packet.DraftSaved // idempotency key → draft
	forwards    map[string]packet.MailSent   // idempotency key → forward
}

var _ mail.Mailbox = (*MCPClient)(nil)

// MCPOption configures an MCPClient.
type MCPOption func(*MCPClient)

// WithMCPURL points the client at another endpoint (DefaultMCPSelfURL, tests).
func WithMCPURL(u string) MCPOption { return func(c *MCPClient) { c.endpoint = u } }

// WithMCPHTTPClient sets the HTTP client.
func WithMCPHTTPClient(hc *http.Client) MCPOption { return func(c *MCPClient) { c.hc = hc } }

// WithMCPClock sets the clock (tests).
func WithMCPClock(now func() time.Time) MCPOption { return func(c *MCPClient) { c.now = now } }

// WithMCPRetry sets how often a throttled request is retried and the longest
// wait the client accepts.
func WithMCPRetry(times int, maxWait time.Duration) MCPOption {
	return func(c *MCPClient) { c.maxRetries, c.maxWait = times, maxWait }
}

// WithMCPPaging sets the search page size and the most pages New reads.
func WithMCPPaging(pageSize, maxPages int) MCPOption {
	return func(c *MCPClient) { c.pageSize, c.maxPages = pageSize, maxPages }
}

// WithInboxCountCheck makes New (for the Inbox) call list_labels first and
// skip the search when the four Inbox counts are those of the cursor. A full
// search still runs when the last one is older than safetyInterval (use a
// day or so; 0 means every poll searches, which turns the check off).
func WithInboxCountCheck(safetyInterval time.Duration) MCPOption {
	return func(c *MCPClient) { c.countCheck, c.safety = safetyInterval > 0, safetyInterval }
}

// WithDraftLookup sets how many of the newest drafts Draft compares with a
// new request to find a retry's draft (default 10; 0 turns it off, leaving
// only the client's memory of keys).
func WithDraftLookup(n int) MCPOption { return func(c *MCPClient) { c.draftLookup = n } }

// WithForwardLookup sets how far back Forward looks in Sent for an earlier
// forward of the same message to the same recipients (default 1h; 0 turns
// it off, leaving only the client's memory of keys).
func WithForwardLookup(d time.Duration) MCPOption { return func(c *MCPClient) { c.fwdLookback = d } }

// NewMCP returns an MCP client for a resolved google account. It is the
// opt-in: nothing in this package uses it unless the host calls it.
func NewMCP(acct connect.Account, opts ...MCPOption) (*MCPClient, error) {
	if acct.Provider != connect.Google {
		return nil, fmt.Errorf("gmail: account provider is %q, want %q", acct.Provider, connect.Google)
	}
	if acct.AccessToken == "" {
		return nil, fmt.Errorf("gmail: %w: no access token", connect.ErrNeedsReconnect)
	}
	c := &MCPClient{
		acct: acct, endpoint: DefaultMCPURL, hc: &http.Client{Timeout: 60 * time.Second}, now: time.Now,
		maxRetries: 3, maxWait: 30 * time.Second, maxPages: 10, pageSize: 50,
		draftLookup: 10, fwdLookback: time.Hour,
		drafts: map[string]packet.DraftSaved{}, forwards: map[string]packet.MailSent{},
	}
	for _, o := range opts {
		o(c)
	}
	if u, err := url.Parse(c.endpoint); err != nil || u.Host == "" {
		return nil, errors.New("gmail: invalid MCP URL")
	}
	return c, nil
}

// MCPOpener is a mail.Opener for the MCP transport. Register it under a
// provider name of your own; the "google" registration stays the REST client.
func MCPOpener(opts ...MCPOption) mail.Opener {
	return func(_ context.Context, a connect.Account) (mail.Mailbox, error) { return NewMCP(a, opts...) }
}

// ---------------------------------------------------------------- shapes

// flexInt reads a JSON number or a numeric string.
type flexInt int64

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		fl, ferr := strconv.ParseFloat(s, 64)
		if ferr != nil {
			return nil // not a number: leave 0
		}
		n = int64(fl)
	}
	*f = flexInt(n)
	return nil
}

// flexAddrs reads an address field the spike did not record the shape of:
// a string ("Ada <a@x>, b@y"), an object ({name|displayName, email|address})
// or an array of either.
type flexAddrs []packet.Address

func (f *flexAddrs) UnmarshalJSON(b []byte) error {
	var one any
	if err := json.Unmarshal(b, &one); err != nil {
		return nil
	}
	*f = collectAddrs(one, nil)
	return nil
}

func collectAddrs(v any, out []packet.Address) []packet.Address {
	switch x := v.(type) {
	case string:
		return append(out, parseAddrs(x)...)
	case []any:
		for _, e := range x {
			out = collectAddrs(e, out)
		}
	case map[string]any:
		a := packet.Address{}
		for _, k := range []string{"email", "address", "emailAddress"} {
			if s, ok := x[k].(string); ok && s != "" {
				a.Address = s
				break
			}
		}
		for _, k := range []string{"name", "displayName"} {
			if s, ok := x[k].(string); ok && s != "" {
				a.Name = s
				break
			}
		}
		if a.Address != "" {
			out = append(out, a)
		}
	}
	return out
}

type mcpMessage struct {
	ID            string            `json:"id"`
	MessageID     string            `json:"messageId"`
	ThreadID      string            `json:"threadId"`
	InternalDate  flexInt           `json:"internalDate"`
	Date          string            `json:"date"`
	LabelIDs      []string          `json:"labelIds"`
	Sender        flexAddrs         `json:"sender"`
	To            flexAddrs         `json:"toRecipients"`
	Cc            flexAddrs         `json:"ccRecipients"`
	Subject       string            `json:"subject"`
	Snippet       string            `json:"snippet"`
	PlaintextBody string            `json:"plaintextBody"`
	HTMLBody      string            `json:"htmlBody"`
	Attachments   []json.RawMessage `json:"attachments"`
	ViewURL       string            `json:"viewUrl"`
	Raw           string            `json:"raw"`
}

func (m *mcpMessage) id() string {
	if m.ID != "" {
		return m.ID
	}
	return m.MessageID
}

func (m *mcpMessage) has(l string) bool {
	for _, x := range m.LabelIDs {
		if x == l {
			return true
		}
	}
	return false
}

func (m *mcpMessage) received() time.Time {
	if m.InternalDate > 0 {
		return time.UnixMilli(int64(m.InternalDate)).UTC()
	}
	if t, err := netmail.ParseDate(m.Date); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, m.Date); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func (m *mcpMessage) ms() int64 { return m.received().UnixMilli() }

func (m *mcpMessage) text() string {
	body := m.PlaintextBody
	if strings.TrimSpace(body) == "" {
		body = htmlToText(m.HTMLBody)
	}
	return strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
}

// unwrapMessage reads a get_message result, which may sit under "message".
func unwrapMessage(raw json.RawMessage) (*mcpMessage, error) {
	var env struct {
		mcpMessage
		Message *mcpMessage `json:"message"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	if env.Message != nil {
		return env.Message, nil
	}
	return &env.mcpMessage, nil
}

type mcpLabel struct {
	ID   string
	Name string
	Type string
	// Inbox counts, filled for INBOX.
	Counts inboxCounts
}

func (l *mcpLabel) UnmarshalJSON(b []byte) error {
	var v struct {
		LabelID        string  `json:"labelId"`
		ID             string  `json:"id"`
		DisplayName    string  `json:"displayName"`
		Name           string  `json:"name"`
		Type           string  `json:"type"`
		MessagesTotal  flexInt `json:"messagesTotal"`
		MessagesUnread flexInt `json:"messagesUnread"`
		ThreadsTotal   flexInt `json:"threadsTotal"`
		ThreadsUnread  flexInt `json:"threadsUnread"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	l.ID, l.Name, l.Type = v.LabelID, v.DisplayName, strings.ToLower(v.Type)
	if l.ID == "" {
		l.ID = v.ID
	}
	if l.Name == "" {
		l.Name = v.Name
	}
	l.Counts = inboxCounts{int64(v.MessagesTotal), int64(v.MessagesUnread), int64(v.ThreadsTotal), int64(v.ThreadsUnread)}
	return nil
}

// inboxCounts are the four Inbox figures list_labels returns.
type inboxCounts struct {
	MT int64 `json:"mt"`
	MU int64 `json:"mu"`
	TT int64 `json:"tt"`
	TU int64 `json:"tu"`
}

func (c *MCPClient) listLabels(ctx context.Context, fresh bool) (map[string]mcpLabel, error) {
	c.labelsMu.Lock()
	defer c.labelsMu.Unlock()
	if c.labels != nil && !fresh {
		return c.labels, nil
	}
	var resp struct {
		Labels []mcpLabel `json:"labels"`
	}
	if err := c.tool(ctx, "list_labels", nil, &resp); err != nil {
		return nil, err
	}
	m := make(map[string]mcpLabel, len(resp.Labels))
	for _, l := range resp.Labels {
		m[l.ID] = l
	}
	c.labels = m
	return m, nil
}

func (c *MCPClient) inboxCounts(ctx context.Context) (inboxCounts, error) {
	all, err := c.listLabels(ctx, true)
	if err != nil {
		return inboxCounts{}, err
	}
	l, ok := all["INBOX"]
	if !ok {
		return inboxCounts{}, errors.New("gmail mcp: list_labels has no INBOX")
	}
	return l.Counts, nil
}

// labelNames lists the message's own labels by name; system labels are left out.
func (c *MCPClient) labelNames(ctx context.Context, ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	all, err := c.listLabels(ctx, false)
	if err != nil {
		return nil
	}
	var out []string
	for _, id := range ids {
		l, ok := all[id]
		if !ok || l.Name == "" {
			continue
		}
		user := l.Type == "user" || l.Type == "" && strings.HasPrefix(id, "Label_")
		if user {
			out = append(out, l.Name)
		}
	}
	return out
}

// labelID resolves a folder or label name like the REST client does: a system
// label, "archive", or a user label of that name, created when create is set.
func (c *MCPClient) labelID(ctx context.Context, name string, create bool) (string, error) {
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
	find := func(all map[string]mcpLabel) string {
		for _, l := range all {
			if strings.EqualFold(l.Name, name) {
				return l.ID
			}
		}
		return ""
	}
	all, err := c.listLabels(ctx, false)
	if err != nil {
		return "", err
	}
	if id := find(all); id != "" {
		return id, nil
	}
	if !create {
		return "", &ToolError{Tool: "list_labels", Text: fmt.Sprintf("not found: no label named %q", name)}
	}
	var made struct {
		LabelID string `json:"labelId"`
		ID      string `json:"id"`
		Label   *struct {
			LabelID string `json:"labelId"`
		} `json:"label"`
	}
	err = c.tool(ctx, "create_label", map[string]any{"displayName": name}, &made)
	if err != nil {
		var te *ToolError
		if errors.As(err, &te) { // made meanwhile: look it up again
			if all, lerr := c.listLabels(ctx, true); lerr == nil {
				if id := find(all); id != "" {
					return id, nil
				}
			}
		}
		return "", err
	}
	id := made.LabelID
	if id == "" && made.Label != nil {
		id = made.Label.LabelID
	}
	if id == "" {
		id = made.ID
	}
	if id == "" {
		return "", fmt.Errorf("gmail mcp: create_label returned no label id")
	}
	c.labelsMu.Lock()
	if c.labels != nil {
		c.labels[id] = mcpLabel{ID: id, Name: name, Type: "user"}
	}
	c.labelsMu.Unlock()
	return id, nil
}

// folderQuery is the Gmail search that lists a folder.
func (c *MCPClient) folderQuery(ctx context.Context, lid string) (string, error) {
	switch lid {
	case "INBOX":
		return "in:inbox", nil
	case "SENT":
		return "in:sent", nil
	case "DRAFT":
		return "in:drafts", nil
	case "SPAM":
		return "in:spam", nil
	case "TRASH":
		return "in:trash", nil
	case "STARRED":
		return "is:starred", nil
	case "IMPORTANT":
		return "is:important", nil
	case archive:
		return "-in:inbox -in:sent -in:drafts -in:spam -in:trash", nil
	}
	all, err := c.listLabels(ctx, false)
	if err != nil {
		return "", err
	}
	l, ok := all[lid]
	if !ok {
		return "", &ToolError{Tool: "list_labels", Text: "not found: unknown label " + lid}
	}
	return `label:"` + strings.ReplaceAll(l.Name, `"`, "") + `"`, nil
}

// inFolder reports whether a message belongs to the folder resolved to lid.
func inFolder(m *mcpMessage, lid string) bool {
	if lid == archive {
		return !m.has("INBOX") && !m.has("SENT") && !m.has("DRAFT") && !m.has("SPAM") && !m.has("TRASH")
	}
	return m.has(lid)
}

func (c *MCPClient) webLink(threadID string) string {
	return "https://mail.google.com/mail/u/?authuser=" + url.QueryEscape(c.acct.Address) + "#all/" + url.PathEscape(threadID)
}

func (c *MCPClient) emailReceived(ctx context.Context, m *mcpMessage, folder string, includeBody bool, maxBody int) packet.EmailReceived {
	e := packet.EmailReceived{
		MessageID:      m.id(),
		ThreadID:       m.ThreadID,
		Subject:        m.Subject,
		ReceivedAt:     m.received(),
		Snippet:        cut(htmlUnescape(m.Snippet), 500),
		HasAttachments: len(m.Attachments) > 0,
		IsRead:         !m.has("UNREAD"),
		Folder:         folder,
		Labels:         c.labelNames(ctx, m.LabelIDs),
		WebLink:        m.ViewURL,
		To:             m.To,
		Cc:             m.Cc,
	}
	if len(m.Sender) > 0 {
		e.From = m.Sender[0]
	}
	if e.WebLink == "" {
		e.WebLink = c.webLink(m.ThreadID)
	}
	if includeBody {
		e.BodyText = cut(m.text(), maxBody)
	}
	return e
}

// ---------------------------------------------------------------- reads

func (c *MCPClient) getMessage(ctx context.Context, id, format string) (*mcpMessage, error) {
	var raw json.RawMessage
	if err := c.tool(ctx, "get_message", map[string]any{"messageId": id, "messageFormat": format}, &raw); err != nil {
		return nil, err
	}
	m, err := unwrapMessage(raw)
	if err != nil {
		return nil, fmt.Errorf("gmail mcp: decode get_message output: %w", err)
	}
	if m.ID == "" && m.MessageID == "" {
		m.ID = id
	}
	return m, nil
}

func (c *MCPClient) getThread(ctx context.Context, id, format string) ([]mcpMessage, error) {
	var t struct {
		Messages []mcpMessage `json:"messages"`
		Thread   *struct {
			Messages []mcpMessage `json:"messages"`
		} `json:"thread"`
	}
	if err := c.tool(ctx, "get_thread", map[string]any{"threadId": id, "messageFormat": format}, &t); err != nil {
		return nil, err
	}
	if len(t.Messages) == 0 && t.Thread != nil {
		t.Messages = t.Thread.Messages
	}
	for i := range t.Messages {
		if t.Messages[i].ThreadID == "" {
			t.Messages[i].ThreadID = id
		}
	}
	return t.Messages, nil
}

// searchThreads returns thread ids, newest first. truncated is true when more
// pages were left after max threads or maxPages pages.
func (c *MCPClient) searchThreads(ctx context.Context, query string, max int) (ids []string, truncated bool, err error) {
	size := c.pageSize
	if max > 0 && max < size {
		size = max
	}
	token := ""
	seen := map[string]bool{}
	for page := 0; page < c.maxPages; page++ {
		args := map[string]any{"query": query, "pageSize": size}
		if token != "" {
			args["pageToken"] = token
		}
		var resp struct {
			Threads []struct {
				ID string `json:"id"`
			} `json:"threads"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := c.tool(ctx, "search_threads", args, &resp); err != nil {
			return nil, false, err
		}
		for _, t := range resp.Threads {
			if t.ID != "" && !seen[t.ID] {
				seen[t.ID] = true
				ids = append(ids, t.ID)
			}
		}
		if max > 0 && len(ids) >= max {
			return ids[:max], resp.NextPageToken != "" || len(ids) > max, nil
		}
		if resp.NextPageToken == "" {
			return ids, false, nil
		}
		token = resp.NextPageToken
	}
	return ids, true, nil
}

// mcpCursor is the mail-new position: the last seen internalDate (ms since
// the epoch) and the ids of messages already handled in that same second
// (search_threads is exact to the second only), plus, with the count check,
// the Inbox counts and the time of the last full search.
type mcpCursor struct {
	K     string       `json:"k"` // "mcp": a REST cursor is refused
	V     int          `json:"v"`
	MS    int64        `json:"ms"`
	IDs   []string     `json:"ids,omitempty"`
	Inbox *inboxCounts `json:"inbox,omitempty"`
	Full  int64        `json:"full,omitempty"`
}

func encodeMCPCursor(c mcpCursor) string {
	c.K, c.V = "mcp", 1
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeMCPCursor(s string) (mcpCursor, error) {
	var c mcpCursor
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil || c.K != "mcp" || c.V != 1 || c.MS <= 0 {
		return mcpCursor{}, errors.New("gmail mcp: unreadable mail cursor")
	}
	return c, nil
}

func (c *MCPClient) resolveFolder(ctx context.Context, folder string) (string, error) {
	if folder == "" {
		folder = "Inbox"
	}
	return c.labelID(ctx, folder, false)
}

// New returns the folder's messages that arrived after the cursor, oldest
// first, and the cursor to commit once they are handled. An empty cursor
// starts from now and reads nothing. See the file comment for the cursor.
func (c *MCPClient) New(ctx context.Context, cur string, opt mail.NewOptions) ([]packet.EmailReceived, string, error) {
	folder := opt.Folder
	if folder == "" {
		folder = "Inbox"
	}
	lid, err := c.resolveFolder(ctx, folder)
	if err != nil {
		return nil, "", err
	}
	if lid == archive {
		return nil, "", &ToolError{Tool: "search_threads", Text: "unsupported: new mail can't be watched in Archive; pick a label"}
	}
	fq, err := c.folderQuery(ctx, lid)
	if err != nil {
		return nil, "", err
	}
	now := c.now().UTC()
	useCount := c.countCheck && lid == "INBOX"
	if cur == "" {
		return c.startCursor(ctx, lid, fq, now, useCount)
	}
	pos, err := decodeMCPCursor(cur)
	if err != nil {
		return nil, "", err
	}
	if useCount {
		counts, err := c.inboxCounts(ctx)
		if err != nil {
			return nil, "", err
		}
		if pos.Inbox != nil && *pos.Inbox == counts && pos.Full > 0 && now.Sub(time.Unix(pos.Full, 0)) < c.safety {
			return nil, cur, nil // nothing moved: no search
		}
		pos.Inbox = &counts
	} else {
		pos.Inbox = nil
	}
	floorSec := pos.MS / 1000
	ids, truncated, err := c.searchThreads(ctx, fmt.Sprintf("%s after:%d", fq, floorSec), 0)
	if err != nil {
		return nil, "", err
	}
	if truncated {
		return nil, "", fmt.Errorf("gmail mcp: more than %d new threads since the cursor; raise WithMCPPaging", c.pageSize*c.maxPages)
	}
	format := "METADATA_ONLY"
	if opt.IncludeBody {
		format = "FULL_CONTENT"
	}
	handled := map[string]bool{}
	for _, id := range pos.IDs {
		handled[id] = true
	}
	var got []mcpMessage
	for _, tid := range ids {
		msgs, err := c.getThread(ctx, tid, format)
		if IsToolNotFound(err) {
			continue // deleted since
		}
		if err != nil {
			return nil, "", err
		}
		for _, m := range msgs {
			if m.ms() < floorSec*1000 || handled[m.id()] || m.has("DRAFT") || !inFolder(&m, lid) {
				continue
			}
			got = append(got, m)
		}
	}
	sort.SliceStable(got, func(i, j int) bool { return got[i].ms() < got[j].ms() })
	out := make([]packet.EmailReceived, 0, len(got))
	for i := range got {
		out = append(out, c.emailReceived(ctx, &got[i], folder, opt.IncludeBody, opt.MaxBodyChars))
	}
	next := mcpCursor{MS: pos.MS, Inbox: pos.Inbox}
	if pos.Inbox != nil {
		next.Full = now.Unix()
	}
	maxMS := pos.MS
	for i := range got {
		if got[i].ms() > maxMS {
			maxMS = got[i].ms()
		}
	}
	next.MS = maxMS
	// ids already handled in the new last second
	sec := maxMS / 1000
	keep := map[string]bool{}
	if pos.MS/1000 == sec {
		for _, id := range pos.IDs {
			keep[id] = true
		}
	}
	for i := range got {
		if got[i].ms()/1000 == sec {
			keep[got[i].id()] = true
		}
	}
	for id := range keep {
		next.IDs = append(next.IDs, id)
	}
	sort.Strings(next.IDs)
	return out, encodeMCPCursor(next), nil
}

// startCursor starts "from now": at the newest message the folder holds (by
// the server's own clock), or a minute ago when it is empty.
func (c *MCPClient) startCursor(ctx context.Context, lid, fq string, now time.Time, useCount bool) ([]packet.EmailReceived, string, error) {
	cur := mcpCursor{MS: now.Add(-time.Minute).UnixMilli()}
	if useCount {
		counts, err := c.inboxCounts(ctx)
		if err != nil {
			return nil, "", err
		}
		cur.Inbox, cur.Full = &counts, now.Unix()
	}
	ids, _, err := c.searchThreads(ctx, fq, 1)
	if err != nil {
		return nil, "", err
	}
	if len(ids) > 0 {
		msgs, err := c.getThread(ctx, ids[0], "METADATA_ONLY")
		if err != nil && !IsToolNotFound(err) {
			return nil, "", err
		}
		var newest int64
		for i := range msgs {
			if inFolder(&msgs[i], lid) && !msgs[i].has("DRAFT") && msgs[i].ms() > newest {
				newest = msgs[i].ms()
			}
		}
		if newest > 0 {
			cur.MS = newest
			for i := range msgs {
				if inFolder(&msgs[i], lid) && msgs[i].ms()/1000 == newest/1000 {
					cur.IDs = append(cur.IDs, msgs[i].id())
				}
			}
			sort.Strings(cur.IDs)
		}
	}
	return nil, encodeMCPCursor(cur), nil
}

// Recent returns the newest messages in the folder, newest first, read from
// the newest opt.Limit threads. It reads only: UNREAD stays as it is.
func (c *MCPClient) Recent(ctx context.Context, opt mail.RecentOptions) ([]packet.EmailReceived, error) {
	folder := opt.Folder
	if folder == "" {
		folder = "Inbox"
	}
	limit := opt.Limit
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	lid, err := c.resolveFolder(ctx, folder)
	if err != nil {
		return nil, err
	}
	fq, err := c.folderQuery(ctx, lid)
	if err != nil {
		return nil, err
	}
	ids, _, err := c.searchThreads(ctx, fq, limit)
	if err != nil {
		return nil, err
	}
	format := "METADATA_ONLY"
	if opt.IncludeBody {
		format = "FULL_CONTENT"
	}
	var all []mcpMessage
	for _, tid := range ids {
		msgs, err := c.getThread(ctx, tid, format)
		if IsToolNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			if inFolder(&m, lid) && !m.has("DRAFT") {
				all = append(all, m)
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].ms() > all[j].ms() })
	if len(all) > limit {
		all = all[:limit]
	}
	out := make([]packet.EmailReceived, 0, len(all))
	for i := range all {
		out = append(out, c.emailReceived(ctx, &all[i], folder, opt.IncludeBody, opt.MaxBodyChars))
	}
	return out, nil
}

// Thread returns the message's conversation, oldest first.
func (c *MCPClient) Thread(ctx context.Context, messageID string, opt mail.ThreadOptions) (packet.MailThread, error) {
	m, err := c.getMessage(ctx, messageID, "METADATA_ONLY")
	if err != nil {
		return packet.MailThread{}, err
	}
	all, err := c.getThread(ctx, m.ThreadID, "FULL_CONTENT")
	if err != nil {
		return packet.MailThread{}, err
	}
	msgs := all[:0]
	for _, x := range all {
		if !x.has("DRAFT") {
			msgs = append(msgs, x)
		}
	}
	sort.SliceStable(msgs, func(i, j int) bool { return msgs[i].ms() < msgs[j].ms() })
	if opt.MaxMessages > 0 && len(msgs) > opt.MaxMessages {
		msgs = msgs[len(msgs)-opt.MaxMessages:]
	}
	out := packet.MailThread{ThreadID: m.ThreadID, Messages: make([]packet.ThreadMessage, 0, len(msgs))}
	for i := range msgs {
		x := &msgs[i]
		var from packet.Address
		if len(x.Sender) > 0 {
			from = x.Sender[0]
		}
		out.Messages = append(out.Messages, packet.ThreadMessage{
			MessageID: x.id(), From: from, To: x.To, Cc: x.Cc, SentAt: x.received(),
			BodyText:  cut(x.text(), opt.MaxBodyChars),
			FromOwner: strings.EqualFold(from.Address, c.acct.Address) || x.has("SENT"),
		})
	}
	return out, nil
}

// ---------------------------------------------------------------- label, move

// Label adds a Gmail label, created when missing and createIfMissing is set.
func (c *MCPClient) Label(ctx context.Context, req packet.MailChangeRequested, createIfMissing bool) (packet.MailChanged, error) {
	if strings.TrimSpace(req.Label) == "" {
		return packet.MailChanged{}, errors.New("gmail: label is empty")
	}
	m, err := c.getMessage(ctx, req.MessageID, "METADATA_ONLY")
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
	if err := c.tool(ctx, "label_message", map[string]any{"messageId": req.MessageID, "labelIds": []string{lid}}, nil); err != nil {
		return packet.MailChanged{}, err
	}
	return packet.MailChanged{MessageID: req.MessageID, Change: "labelled", Label: req.Label}, nil
}

// Move gives the message the folder's label and takes it out of the inbox,
// like the REST client. Leaving the inbox (and Trash) needs a person's
// confirmation on every call over MCP; without one the error satisfies
// errors.Is(err, ErrConfirmationRequired) and nothing changes. A move whose
// message is already out of the inbox only adds the label and works.
func (c *MCPClient) Move(ctx context.Context, req packet.MailChangeRequested, createIfMissing bool) (packet.MailChanged, error) {
	if strings.TrimSpace(req.Folder) == "" {
		return packet.MailChanged{}, errors.New("gmail: folder is empty")
	}
	lid, err := c.labelID(ctx, req.Folder, createIfMissing)
	if err != nil {
		return packet.MailChanged{}, err
	}
	m, err := c.getMessage(ctx, req.MessageID, "METADATA_ONLY")
	if err != nil {
		return packet.MailChanged{}, err
	}
	done := packet.MailChanged{MessageID: req.MessageID, Change: "unchanged", Folder: req.Folder}
	id := req.MessageID
	switch lid {
	case archive:
		if !m.has("INBOX") {
			return done, nil
		}
		err = c.tool(ctx, "update_message_labels", map[string]any{"messageId": id, "removeLabelIds": []string{"INBOX"}}, nil)
	case "TRASH":
		if m.has("TRASH") {
			return done, nil
		}
		err = c.tool(ctx, "trash_message", map[string]any{"messageId": id}, nil)
	case "INBOX":
		if m.has("INBOX") {
			return done, nil
		}
		err = c.tool(ctx, "label_message", map[string]any{"messageId": id, "labelIds": []string{"INBOX"}}, nil)
	default:
		switch {
		case m.has(lid) && !m.has("INBOX"):
			return done, nil
		case !m.has("INBOX"):
			err = c.tool(ctx, "label_message", map[string]any{"messageId": id, "labelIds": []string{lid}}, nil)
		default:
			err = c.tool(ctx, "update_message_labels", map[string]any{"messageId": id, "addLabelIds": []string{lid}, "removeLabelIds": []string{"INBOX"}}, nil)
		}
	}
	if err != nil {
		return packet.MailChanged{}, err
	}
	done.Change = "moved"
	return done, nil
}

// ---------------------------------------------------------------- drafts, send, forward

func addrList(as []packet.Address) []string {
	out := make([]string, 0, len(as))
	for _, a := range as {
		if a.Address != "" {
			out = append(out, a.Address)
		}
	}
	return out
}

// readOriginal reads who a reply goes to from the original's raw headers:
// the read tools do not return Reply-To.
func (c *MCPClient) replyRecipients(ctx context.Context, id string, fallbackFrom []packet.Address) ([]packet.Address, error) {
	m, err := c.getMessage(ctx, id, "RAW")
	if err != nil || m.Raw == "" {
		return nil, fmt.Errorf("%w: the original's Reply-To is not returned by the read tools and its raw form could not be read (%v); pass To explicitly", ErrNotSupportedOverMCP, err)
	}
	b, derr := base64.URLEncoding.DecodeString(m.Raw)
	if derr != nil {
		if b, derr = base64.RawURLEncoding.DecodeString(m.Raw); derr != nil {
			return nil, fmt.Errorf("%w: undecodable raw original; pass To explicitly", ErrNotSupportedOverMCP)
		}
	}
	msg, perr := netmail.ReadMessage(strings.NewReader(string(b)))
	if perr != nil {
		return nil, fmt.Errorf("%w: unreadable raw original; pass To explicitly", ErrNotSupportedOverMCP)
	}
	from := firstAddr(msg.Header.Get("From"))
	if from.Address == "" && len(fallbackFrom) > 0 {
		from = fallbackFrom[0]
	}
	return mail.ReplyRecipients(from, parseAddrs(msg.Header.Get("Reply-To")))
}

func normBody(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")) }

func fingerprint(thread string, to, cc []string, subject, body string) string {
	norm := func(l []string) string {
		c := make([]string, len(l))
		for i, a := range l {
			c[i] = strings.ToLower(strings.TrimSpace(a))
		}
		sort.Strings(c)
		return strings.Join(c, ",")
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{thread, norm(to), norm(cc), strings.TrimSpace(subject), normBody(body)}, "\x00")))
	return hex.EncodeToString(sum[:])
}

type draftMeta struct {
	S  string   `json:"s"`  // subject
	To []string `json:"t"`  // recipients
	At int64    `json:"at"` // created, epoch seconds
}

// mcpDraftID joins Google's draft id and what Send needs to look for the sent
// message after the draft is gone.
func mcpDraftID(gid string, m draftMeta) string {
	b, _ := json.Marshal(m)
	return gid + "~" + base64.RawURLEncoding.EncodeToString(b)
}

func splitMCPDraftID(s string) (string, draftMeta, bool) {
	i := strings.LastIndexByte(s, '~')
	if i < 0 {
		return s, draftMeta{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(s[i+1:])
	var m draftMeta
	if err != nil || json.Unmarshal(b, &m) != nil {
		return s, draftMeta{}, false
	}
	return s[:i], m, true
}

type mcpDraft struct {
	ID      string      `json:"id"`
	DraftID string      `json:"draftId"`
	Message *mcpMessage `json:"message"`
	mcpMessage
}

func (d *mcpDraft) gid() string {
	if d.ID != "" {
		return d.ID
	}
	return d.DraftID
}

func (d *mcpDraft) msg() *mcpMessage {
	if d.Message != nil {
		return d.Message
	}
	return &d.mcpMessage
}

// findDraft looks at the newest drafts for one equal to the request.
func (c *MCPClient) findDraft(ctx context.Context, fp string) (*mcpDraft, error) {
	if c.draftLookup <= 0 {
		return nil, nil
	}
	var list struct {
		Drafts []mcpDraft `json:"drafts"`
	}
	if err := c.tool(ctx, "list_drafts", map[string]any{"view": "DRAFT_VIEW_METADATA_ONLY"}, &list); err != nil {
		return nil, err
	}
	for i, d := range list.Drafts {
		if i >= c.draftLookup {
			break
		}
		var full mcpDraft
		if err := c.tool(ctx, "get_draft", map[string]any{"draftId": d.gid(), "messageFormat": "FULL_CONTENT"}, &full); err != nil {
			if IsToolNotFound(err) {
				continue
			}
			return nil, err
		}
		full.ID, full.DraftID = d.gid(), "" // the listing's id is the draft's
		m := full.msg()
		if fingerprint(m.ThreadID, addrList(m.To), addrList(m.Cc), m.Subject, m.text()) == fp || fingerprint("", addrList(m.To), addrList(m.Cc), m.Subject, m.text()) == fp {
			return &full, nil
		}
	}
	return nil, nil
}

// Draft saves a draft and never sends. See the file comment for how a retry
// is recognised without a Message-ID, and for what a reply draft lacks.
func (c *MCPClient) Draft(ctx context.Context, req packet.DraftRequested) (packet.DraftSaved, error) {
	if req.IdempotencyKey == "" {
		return packet.DraftSaved{}, errors.New("gmail: idempotencyKey is required")
	}
	c.doneMu.Lock()
	prev, ok := c.drafts[req.IdempotencyKey]
	c.doneMu.Unlock()
	if ok {
		return prev, nil
	}
	var orig *mcpMessage
	if req.InReplyTo != "" {
		var err error
		if orig, err = c.getMessage(ctx, req.InReplyTo, "METADATA_ONLY"); err != nil {
			return packet.DraftSaved{}, err
		}
		if len(req.To) == 0 {
			to, err := c.replyRecipients(ctx, req.InReplyTo, orig.Sender)
			if err != nil {
				return packet.DraftSaved{}, err
			}
			req.To = to
		}
		if req.Subject == "" {
			req.Subject = mail.ReplySubject(orig.Subject)
		}
	}
	if len(req.To) == 0 {
		return packet.DraftSaved{}, errors.New("gmail: draft has no recipients")
	}
	thread := ""
	if orig != nil {
		thread = orig.ThreadID
	}
	to, cc := addrList(req.To), addrList(req.Cc)
	fp := fingerprint(thread, to, cc, req.Subject, req.BodyText)
	saved := packet.DraftSaved{}
	meta := draftMeta{S: req.Subject, To: to, At: c.now().Unix()}
	if d, err := c.findDraft(ctx, fp); err != nil {
		return packet.DraftSaved{}, err
	} else if d != nil {
		m := d.msg()
		if t := m.received(); !t.IsZero() {
			meta.At = t.Unix()
		}
		saved = packet.DraftSaved{DraftID: mcpDraftID(d.gid(), meta), ThreadID: m.ThreadID, WebLink: c.webLink(m.ThreadID)}
	} else {
		args := map[string]any{"to": to, "subject": req.Subject, "body": req.BodyText}
		if len(cc) > 0 {
			args["cc"] = cc
		}
		if orig != nil {
			args["replyToMessageId"] = orig.id()
		}
		var made mcpDraft
		if err := c.tool(ctx, "create_draft", args, &made); err != nil {
			return packet.DraftSaved{}, err
		}
		tid := made.msg().ThreadID
		if tid == "" {
			tid = made.ThreadID
		}
		if made.gid() == "" {
			return packet.DraftSaved{}, errors.New("gmail mcp: create_draft returned no draft id")
		}
		saved = packet.DraftSaved{DraftID: mcpDraftID(made.gid(), meta), ThreadID: tid, WebLink: c.webLink(tid)}
	}
	c.doneMu.Lock()
	c.drafts[req.IdempotencyKey] = saved
	c.doneMu.Unlock()
	return saved, nil
}

// findSent looks in Sent for a message with this subject (case-insensitive),
// sent since after, to the recipients; it returns the newest.
func (c *MCPClient) findSent(ctx context.Context, subject string, to []string, after time.Time) (string, time.Time, error) {
	q := fmt.Sprintf(`in:sent after:%d subject:"%s"`, after.Unix(), strings.ReplaceAll(subject, `"`, ""))
	if len(to) > 0 {
		q += " to:" + to[0]
	}
	ids, _, err := c.searchThreads(ctx, q, 5)
	if err != nil {
		return "", time.Time{}, err
	}
	var best *mcpMessage
	for _, tid := range ids {
		msgs, err := c.getThread(ctx, tid, "METADATA_ONLY")
		if IsToolNotFound(err) {
			continue
		}
		if err != nil {
			return "", time.Time{}, err
		}
		for i := range msgs {
			m := &msgs[i]
			if !m.has("SENT") || m.ms() < after.UnixMilli() || !strings.EqualFold(strings.TrimSpace(m.Subject), strings.TrimSpace(subject)) {
				continue
			}
			if len(to) > 0 && !containsAddr(m.To, to[0]) {
				continue
			}
			if best == nil || m.ms() > best.ms() {
				best = m
			}
		}
	}
	if best == nil {
		return "", time.Time{}, nil
	}
	return best.id(), best.received(), nil
}

func containsAddr(as []packet.Address, addr string) bool {
	for _, a := range as {
		if strings.EqualFold(a.Address, addr) {
			return true
		}
	}
	return false
}

// Send sends a saved draft, refusing without an approval. A repeated
// send_message fails with "draft could not be found" and sends nothing; the
// error does not say whether the draft was sent, so the draft id's subject,
// recipients and time are looked up in Sent: found is reported as the send,
// not found stays an error. Never a second send.
func (c *MCPClient) Send(ctx context.Context, req packet.DraftApproved) (packet.MailSent, error) {
	if !approved(req.Approval) {
		return packet.MailSent{}, connect.ErrNotApproved
	}
	gid, meta, hasMeta := splitMCPDraftID(req.DraftID)
	var sent mcpDraft
	err := c.tool(ctx, "send_message", map[string]any{"draftId": gid}, &sent)
	if err != nil && hasMeta && IsToolNotFound(err) {
		id, at, ferr := c.findSent(ctx, meta.S, meta.To, time.Unix(meta.At, 0).Add(-time.Minute))
		if ferr != nil {
			return packet.MailSent{}, ferr
		}
		if id != "" {
			return packet.MailSent{MessageID: id, SentAt: at}, nil
		}
		return packet.MailSent{}, err
	}
	if err != nil {
		return packet.MailSent{}, err
	}
	id := sent.ID
	if id == "" {
		id = sent.MessageID
	}
	return packet.MailSent{MessageID: id, SentAt: c.now().UTC()}, nil
}

// Forward forwards a message, refusing without an approval. The original is
// inline in the body, not attached. forward sends at once, so before it runs
// this client checks its own memory of the key and Sent (see the file
// comment); a retry in another process after the lookback window can send
// twice.
func (c *MCPClient) Forward(ctx context.Context, req packet.ForwardApproved) (packet.MailSent, error) {
	if !approved(req.Approval) {
		return packet.MailSent{}, connect.ErrNotApproved
	}
	if req.IdempotencyKey == "" {
		return packet.MailSent{}, errors.New("gmail: idempotencyKey is required")
	}
	if len(req.To) == 0 {
		return packet.MailSent{}, errors.New("gmail: forward has no recipients")
	}
	c.doneMu.Lock()
	prev, ok := c.forwards[req.IdempotencyKey]
	c.doneMu.Unlock()
	if ok {
		return prev, nil
	}
	orig, err := c.getMessage(ctx, req.MessageID, "METADATA_ONLY")
	if err != nil {
		return packet.MailSent{}, err
	}
	to := addrList(req.To)
	if c.fwdLookback > 0 {
		subj := "Fwd: " + orig.Subject
		if id, at, err := c.findSent(ctx, subj, to, c.now().Add(-c.fwdLookback)); err != nil {
			return packet.MailSent{}, err
		} else if id != "" {
			s := packet.MailSent{MessageID: id, SentAt: at}
			c.rememberForward(req.IdempotencyKey, s)
			return s, nil
		}
	}
	args := map[string]any{"messageId": req.MessageID, "to": to}
	if strings.TrimSpace(req.Comment) != "" {
		args["forwardText"] = req.Comment
	}
	var sent mcpDraft
	if err := c.tool(ctx, "forward", args, &sent); err != nil {
		return packet.MailSent{}, err
	}
	id := sent.ID
	if id == "" {
		id = sent.MessageID
	}
	s := packet.MailSent{MessageID: id, SentAt: c.now().UTC()}
	c.rememberForward(req.IdempotencyKey, s)
	return s, nil
}

func (c *MCPClient) rememberForward(key string, s packet.MailSent) {
	c.doneMu.Lock()
	c.forwards[key] = s
	c.doneMu.Unlock()
}
