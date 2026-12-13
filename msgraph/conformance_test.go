package msgraph

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/mail/mailtest"
)

// graphMailbox is a stateful fake of the Graph mail routes msgraph uses:
// folders, messages with immutable ids, categories, moves, drafts stamped
// with the idempotency property, replies, forwards and sends.
type graphMailbox struct {
	mu      sync.Mutex
	clock   time.Time
	seq     int
	folders map[string]string // id → display name
	msgs    map[string]*fakeMsg
	sent    []mailtest.Outgoing
}

type fakeMsg struct {
	message
	stamp string
}

var wellKnownIDs = map[string]string{"inbox": "f-inbox", "drafts": "f-drafts", "sentitems": "f-sent", "archive": "f-archive", "deleteditems": "f-deleted", "junkemail": "f-junk"}

func newGraphMailbox() *graphMailbox {
	g := &graphMailbox{clock: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC), folders: map[string]string{}, msgs: map[string]*fakeMsg{}}
	for wk, id := range wellKnownIDs {
		g.folders[id] = wk
	}
	return g
}

func (g *graphMailbox) now() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.clock
}

func (g *graphMailbox) tick() {
	g.mu.Lock()
	g.clock = g.clock.Add(time.Second)
	g.mu.Unlock()
}

func (g *graphMailbox) newID(prefix string) string {
	g.seq++
	return fmt.Sprintf("%s-%d", prefix, g.seq)
}

func (g *graphMailbox) deliver(in mailtest.Incoming) {
	g.mu.Lock()
	defer g.mu.Unlock()
	id := g.newID("AAMk")
	conv := g.newID("conv")
	if in.InReplyTo != "" {
		for _, m := range g.msgs {
			if m.InternetMessageID == in.InReplyTo {
				conv = m.ConversationID
			}
		}
	}
	from := recipient{EmailAddress: emailAddress{Name: in.From.Name, Address: in.From.Address}}
	var replyTo []recipient
	for _, a := range in.ReplyTo {
		replyTo = append(replyTo, recipient{EmailAddress: emailAddress{Name: a.Name, Address: a.Address}})
	}
	g.msgs[id] = &fakeMsg{message: message{
		ID: id, ConversationID: conv, InternetMessageID: "<" + id + "@client.example>",
		From: &from, ReplyTo: replyTo, ToRecipients: []recipient{{EmailAddress: emailAddress{Address: "me@example.com"}}},
		Subject: in.Subject, ReceivedDateTime: g.clock, SentDateTime: g.clock, BodyPreview: in.Body,
		Body: &itemBody{ContentType: "Text", Content: in.Body}, ParentFolderID: "f-inbox",
		WebLink: "https://outlook.office.com/owa/?ItemID=" + id,
	}}
}

func (g *graphMailbox) outgoing(subject string) []mailtest.Outgoing {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []mailtest.Outgoing
	for _, o := range g.sent {
		if strings.Contains(o.Subject, subject) {
			out = append(out, o)
		}
	}
	return out
}

var (
	reMsgPath    = regexp.MustCompile(`^/me/messages/([^/]+)(/[a-zA-Z]+)?$`)
	reFolderMsgs = regexp.MustCompile(`^/me/mailFolders/([^/]+)/messages$`)
	reFolder     = regexp.MustCompile(`^/me/mailFolders/([^/]+)$`)
	reQuoted     = regexp.MustCompile(`'((?:[^']|'')*)'`)
	reGE         = regexp.MustCompile(`receivedDateTime ge (\S+)`)
	reLT         = regexp.MustCompile(`receivedDateTime lt (\S+)`)
)

func unquote(s string) string { return strings.ReplaceAll(s, "''", "'") }

func (g *graphMailbox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer tok" {
		reply(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"code": "InvalidAuthenticationToken"}})
		return
	}
	var body map[string]any
	if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
		_ = json.Unmarshal(raw, &body)
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1.0")
	filter := r.URL.Query().Get("$filter")
	notFound := func() {
		reply(w, http.StatusNotFound, map[string]any{"error": map[string]string{"code": "ErrorItemNotFound", "message": "not found"}})
	}
	switch {
	case r.Method == http.MethodGet && path == "/me/mailFolders":
		name := unquote(reQuoted.FindStringSubmatch(filter)[1])
		var v []map[string]string
		for id, n := range g.folders {
			if strings.EqualFold(n, name) {
				v = append(v, map[string]string{"id": id})
			}
		}
		reply(w, http.StatusOK, map[string]any{"value": v})
	case r.Method == http.MethodPost && path == "/me/mailFolders":
		id := g.newID("f")
		g.folders[id] = body["displayName"].(string)
		reply(w, http.StatusCreated, map[string]string{"id": id})
	case r.Method == http.MethodGet && reFolder.MatchString(path):
		wk := reFolder.FindStringSubmatch(path)[1]
		id, ok := wellKnownIDs[wk]
		if !ok {
			notFound()
			return
		}
		reply(w, http.StatusOK, map[string]string{"id": id})
	case r.Method == http.MethodGet && reFolderMsgs.MatchString(path):
		fid := reFolderMsgs.FindStringSubmatch(path)[1]
		var since, until time.Time
		if ge := reGE.FindStringSubmatch(filter); ge != nil {
			since, _ = time.Parse(time.RFC3339, ge[1])
		}
		if lt := reLT.FindStringSubmatch(filter); lt != nil {
			until, _ = time.Parse(time.RFC3339, lt[1])
		}
		var v []message
		for _, m := range g.msgs {
			if m.ParentFolderID == fid && !m.ReceivedDateTime.Before(since) && (until.IsZero() || m.ReceivedDateTime.Before(until)) {
				mm := m.message
				if !strings.Contains(r.URL.Query().Get("$select"), "body") {
					mm.Body = nil
				}
				v = append(v, mm)
			}
		}
		desc := strings.HasSuffix(r.URL.Query().Get("$orderby"), "desc")
		sort.Slice(v, func(i, j int) bool {
			if v[i].ReceivedDateTime.Equal(v[j].ReceivedDateTime) {
				return (v[i].ID < v[j].ID) != desc
			}
			return v[i].ReceivedDateTime.Before(v[j].ReceivedDateTime) != desc
		})
		if top, err := strconv.Atoi(r.URL.Query().Get("$top")); err == nil && len(v) > top {
			v = v[:top]
		}
		reply(w, http.StatusOK, map[string]any{"value": v})
	case r.Method == http.MethodGet && path == "/me/messages":
		var v []message
		switch {
		case strings.HasPrefix(filter, "conversationId eq"):
			conv := unquote(reQuoted.FindStringSubmatch(filter)[1])
			for _, m := range g.msgs {
				if m.ConversationID == conv {
					v = append(v, m.message)
				}
			}
		case strings.HasPrefix(filter, "singleValueExtendedProperties"):
			q := reQuoted.FindAllStringSubmatch(filter, -1)
			for _, m := range g.msgs {
				if unquote(q[0][1]) == IdempotencyProperty && m.stamp == unquote(q[1][1]) {
					v = append(v, m.message)
				}
			}
		}
		reply(w, http.StatusOK, map[string]any{"value": v})
	case r.Method == http.MethodPost && path == "/me/messages":
		d := g.draft(body, "", "")
		reply(w, http.StatusCreated, d.message)
	case reMsgPath.MatchString(path):
		sm := reMsgPath.FindStringSubmatch(path)
		m, ok := g.msgs[sm[1]]
		if !ok {
			notFound()
			return
		}
		switch r.Method + " " + sm[2] {
		case "GET ":
			reply(w, http.StatusOK, m.message)
		case "PATCH ":
			if cats, ok := body["categories"].([]any); ok {
				m.Categories = nil
				for _, c := range cats {
					m.Categories = append(m.Categories, c.(string))
				}
			}
			reply(w, http.StatusOK, m.message)
		case "POST /move":
			m.ParentFolderID = body["destinationId"].(string)
			reply(w, http.StatusCreated, m.message)
		case "POST /createReply":
			msg, _ := body["message"].(map[string]any)
			d := g.draft(msg, m.ConversationID, "Re: "+m.Subject)
			d.Body = &itemBody{ContentType: "Text", Content: fmt.Sprint(body["comment"])}
			reply(w, http.StatusCreated, d.message)
		case "POST /createForward":
			msg, _ := body["message"].(map[string]any)
			msg["toRecipients"] = body["toRecipients"]
			d := g.draft(msg, m.ConversationID, "FW: "+m.Subject)
			reply(w, http.StatusCreated, d.message)
		case "POST /send":
			if !m.IsDraft {
				reply(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"code": "ErrorInvalidOperation", "message": "not a draft"}})
				return
			}
			var to []string
			for _, rc := range m.ToRecipients {
				to = append(to, rc.EmailAddress.Address)
			}
			g.sent = append(g.sent, mailtest.Outgoing{To: to, Subject: m.Subject})
			m.IsDraft, m.SentDateTime, m.ParentFolderID = false, g.clock, "f-sent"
			w.WriteHeader(http.StatusAccepted)
		default:
			http.Error(w, "unexpected "+r.Method+" "+path, http.StatusMethodNotAllowed)
		}
	default:
		http.Error(w, "unexpected "+r.Method+" "+path, http.StatusMethodNotAllowed)
	}
}

// draft stores a draft from a Graph message body.
func (g *graphMailbox) draft(msg map[string]any, conv, subject string) *fakeMsg {
	id := g.newID("AAMkDraft")
	if conv == "" {
		conv = g.newID("conv")
	}
	if s, ok := msg["subject"].(string); ok && s != "" {
		subject = s
	}
	d := &fakeMsg{message: message{ID: id, ConversationID: conv, InternetMessageID: "<" + id + "@example.com>", Subject: subject, IsDraft: true, ParentFolderID: "f-drafts", ReceivedDateTime: g.clock}}
	raw, _ := json.Marshal(msg["toRecipients"])
	_ = json.Unmarshal(raw, &d.ToRecipients)
	raw, _ = json.Marshal(msg["ccRecipients"])
	_ = json.Unmarshal(raw, &d.CcRecipients)
	if b, ok := msg["body"].(map[string]any); ok {
		d.Body = &itemBody{ContentType: "Text", Content: fmt.Sprint(b["content"])}
	}
	if props, ok := msg["singleValueExtendedProperties"].([]any); ok {
		for _, p := range props {
			pm := p.(map[string]any)
			if pm["id"] == IdempotencyProperty {
				d.stamp = fmt.Sprint(pm["value"])
			}
		}
	}
	g.msgs[id] = d
	return d
}

func TestConformance(t *testing.T) {
	g := newGraphMailbox()
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	mailtest.Run(t, mailtest.Harness{
		Provider: connect.Microsoft365,
		Owner:    "me@example.com",
		Open: func(t *testing.T) mail.Mailbox {
			c, err := New(connect.Account{Provider: connect.Microsoft365, Address: "me@example.com", AccessToken: "tok"},
				WithBaseURL(srv.URL+"/v1.0"), WithClock(g.now))
			if err != nil {
				t.Fatal(err)
			}
			return c
		},
		Deliver: func(_ *testing.T, in mailtest.Incoming) { g.deliver(in) },
		Sent:    func(_ *testing.T, subject string) []mailtest.Outgoing { return g.outgoing(subject) },
		Tick:    g.tick,
	})
}
