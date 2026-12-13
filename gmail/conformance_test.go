package gmail

import (
	"bytes"
	"encoding/base64"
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

	gomsg "github.com/emersion/go-message"
	gomail "github.com/emersion/go-message/mail"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/mail/mailtest"
)

// fakeGmail is a stateful fake of the Gmail API routes the provider uses.
// It keeps raw MIME per message and builds payloads from it, keeps a
// history log for history.list, and records what drafts.send sent.
type fakeGmail struct {
	mu        sync.Mutex
	t         *testing.T
	clock     time.Time
	seq       int
	history   int
	minHist   int // history ids below this have expired (404)
	msgs      map[string]*fakeMessage
	drafts    map[string]string // draft id → message id
	labels    map[string]label
	events    []histEvent
	sent      []mailtest.Outgoing
	sendCalls int
}

type fakeMessage struct {
	id, thread string
	labels     map[string]bool
	raw        []byte
	at         time.Time
}

type histEvent struct {
	id     int
	msg    string
	labels []string
}

func newFakeGmail(t *testing.T) *fakeGmail {
	f := &fakeGmail{t: t, clock: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC), history: 1000, msgs: map[string]*fakeMessage{}, drafts: map[string]string{}, labels: map[string]label{}}
	for _, l := range []string{"INBOX", "SENT", "DRAFT", "SPAM", "TRASH", "UNREAD", "STARRED", "IMPORTANT"} {
		f.labels[l] = label{ID: l, Name: l, Type: "system"}
	}
	return f
}

func (f *fakeGmail) tick() {
	f.mu.Lock()
	f.clock = f.clock.Add(time.Second)
	f.mu.Unlock()
}

func (f *fakeGmail) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clock
}

func (f *fakeGmail) newID(p string) string {
	f.seq++
	return fmt.Sprintf("%s%x", p, 0x18c0000+f.seq)
}

// add stores a message and logs it in the history.
func (f *fakeGmail) add(raw []byte, thread string, labels ...string) *fakeMessage {
	m := &fakeMessage{id: f.newID("m"), thread: thread, labels: map[string]bool{}, raw: raw, at: f.clock}
	if m.thread == "" {
		if irt := headerOf(raw, "In-Reply-To"); irt != "" {
			for _, o := range f.msgs {
				if headerOf(o.raw, "Message-ID") == irt {
					m.thread = o.thread
				}
			}
		}
	}
	if m.thread == "" {
		m.thread = f.newID("t")
	}
	for _, l := range labels {
		m.labels[l] = true
	}
	f.msgs[m.id] = m
	f.history++
	f.events = append(f.events, histEvent{id: f.history, msg: m.id, labels: labels})
	return m
}

func headerOf(raw []byte, key string) string {
	e, err := gomsg.Read(bytes.NewReader(raw))
	if err != nil && e == nil {
		return ""
	}
	return strings.TrimSpace(e.Header.Get(key))
}

func (f *fakeGmail) deliver(in mailtest.Incoming) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var h gomail.Header
	h.SetDate(f.clock)
	h.SetAddressList("From", []*gomail.Address{{Name: in.From.Name, Address: in.From.Address}})
	if len(in.ReplyTo) > 0 {
		var rt []*gomail.Address
		for _, a := range in.ReplyTo {
			rt = append(rt, &gomail.Address{Name: a.Name, Address: a.Address})
		}
		h.SetAddressList("Reply-To", rt)
	}
	h.SetAddressList("To", []*gomail.Address{{Address: "me@gmail.example"}})
	h.SetSubject(in.Subject)
	f.seq++
	h.SetMessageID(fmt.Sprintf("in%d@client.example", f.seq))
	if in.InReplyTo != "" {
		id := strings.Trim(in.InReplyTo, "<>")
		h.SetMsgIDList("In-Reply-To", []string{id})
		h.SetMsgIDList("References", []string{id})
	}
	h.SetContentType("multipart/alternative", nil)
	var buf bytes.Buffer
	w, _ := gomail.CreateWriter(&buf, h)
	iw, _ := w.CreateInline()
	var ph gomail.InlineHeader
	ph.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	pw, _ := iw.CreatePart(ph)
	io.WriteString(pw, in.Body)
	pw.Close()
	var hh gomail.InlineHeader
	hh.SetContentType("text/html", map[string]string{"charset": "utf-8"})
	hw, _ := iw.CreatePart(hh)
	io.WriteString(hw, "<p>"+in.Body+"</p>")
	hw.Close()
	iw.Close()
	w.Close()
	f.add(buf.Bytes(), "", "INBOX", "UNREAD")
}

func (f *fakeGmail) outgoing(subject string) []mailtest.Outgoing {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []mailtest.Outgoing
	for _, o := range f.sent {
		if strings.Contains(o.Subject, subject) {
			out = append(out, o)
		}
	}
	return out
}

func b64(b []byte) string { return base64.URLEncoding.EncodeToString(b) }

// payload builds the Gmail payload tree from raw MIME.
func payload(raw []byte, withBody bool) *part {
	e, err := gomsg.Read(bytes.NewReader(raw))
	if err != nil && e == nil {
		return &part{}
	}
	return entityPart(e, withBody)
}

func entityPart(e *gomsg.Entity, withBody bool) *part {
	p := &part{}
	fields := e.Header.Fields()
	for fields.Next() {
		p.Headers = append(p.Headers, header{Name: fields.Key(), Value: fields.Value()})
	}
	mt, params, _ := e.Header.ContentType()
	p.MimeType = mt
	if mr := e.MultipartReader(); mr != nil {
		for {
			c, err := mr.NextPart()
			if err != nil {
				break
			}
			p.Parts = append(p.Parts, *entityPart(c, withBody))
		}
		return p
	}
	_, dp, _ := e.Header.ContentDisposition()
	p.Filename = dp["filename"]
	if p.Filename == "" {
		p.Filename = params["name"]
	}
	b, _ := io.ReadAll(e.Body)
	p.Body.Size = len(b)
	if p.Filename != "" {
		p.Body.AttachmentID = "att1"
	} else if withBody {
		p.Body.Data = b64(b)
	}
	return p
}

func (f *fakeGmail) view(m *fakeMessage, format string) map[string]any {
	ls := make([]string, 0, len(m.labels))
	for l := range m.labels {
		ls = append(ls, l)
	}
	sort.Strings(ls)
	v := map[string]any{"id": m.id, "threadId": m.thread, "labelIds": ls, "internalDate": strconv.FormatInt(m.at.UnixMilli(), 10), "snippet": "snip &amp; more"}
	switch format {
	case "full":
		v["payload"] = payload(m.raw, true)
	case "metadata":
		v["payload"] = payload(m.raw, false)
	case "raw":
		v["raw"] = b64(m.raw)
	}
	return v
}

var (
	reMsg    = regexp.MustCompile(`^/messages/([^/]+)(/[a-z]+)?$`)
	reThread = regexp.MustCompile(`^/threads/([^/]+)$`)
	reDraft  = regexp.MustCompile(`^/drafts/([^/]+)$`)
)

func (f *fakeGmail) matches(m *fakeMessage, q string) bool {
	for _, term := range strings.Fields(q) {
		switch {
		case strings.HasPrefix(term, "rfc822msgid:"):
			want := strings.Trim(strings.TrimPrefix(term, "rfc822msgid:"), "<>")
			if strings.Trim(headerOf(m.raw, "Message-ID"), "<>") != want {
				return false
			}
		case strings.HasPrefix(term, "after:"):
			n, _ := strconv.ParseInt(strings.TrimPrefix(term, "after:"), 10, 64)
			if !m.at.After(time.Unix(n, 0)) {
				return false
			}
		case strings.HasPrefix(term, "before:"):
			n, _ := strconv.ParseInt(strings.TrimPrefix(term, "before:"), 10, 64)
			if !m.at.Before(time.Unix(n, 0)) {
				return false
			}
		case strings.HasPrefix(term, "-label:"):
			want := strings.Trim(strings.TrimPrefix(term, "-label:"), `"`)
			for id := range m.labels {
				if l, ok := f.labels[id]; ok && strings.NewReplacer(" ", "-", "/", "-").Replace(strings.ToLower(l.Name)) == want {
					return false
				}
			}
		}
	}
	return true
}

func (f *fakeGmail) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	notFound := func() {
		reply(404, map[string]any{"error": map[string]any{"code": 404, "message": "Requested entity was not found.", "errors": []map[string]string{{"reason": "notFound"}}}})
	}
	if r.Header.Get("Authorization") != "Bearer tok" {
		reply(401, map[string]any{"error": map[string]any{"code": 401, "message": "Invalid Credentials", "errors": []map[string]string{{"reason": "authError"}}}})
		return
	}
	var in map[string]any
	if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
		_ = json.Unmarshal(raw, &in)
	}
	q := r.URL.Query()
	path := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me")
	switch {
	case r.Method == "GET" && path == "/profile":
		reply(200, map[string]any{"emailAddress": "me@gmail.example", "historyId": strconv.Itoa(f.history)})
	case r.Method == "GET" && path == "/history":
		start, _ := strconv.Atoi(q.Get("startHistoryId"))
		if start < f.minHist {
			notFound()
			return
		}
		var hist []map[string]any
		for _, e := range f.events {
			if e.id <= start {
				continue
			}
			rec := map[string]any{"id": strconv.Itoa(e.id)}
			if has(e.labels, q.Get("labelId")) {
				rec["messagesAdded"] = []map[string]any{{"message": map[string]any{"id": e.msg, "labelIds": e.labels}}}
			}
			hist = append(hist, rec)
		}
		reply(200, map[string]any{"history": hist, "historyId": strconv.Itoa(f.history)})
	case r.Method == "GET" && path == "/labels":
		var ls []label
		for _, l := range f.labels {
			ls = append(ls, l)
		}
		reply(200, map[string]any{"labels": ls})
	case r.Method == "POST" && path == "/labels":
		name := in["name"].(string)
		for _, l := range f.labels {
			if strings.EqualFold(l.Name, name) {
				reply(409, map[string]any{"error": map[string]any{"code": 409, "message": "Label name exists or conflicts"}})
				return
			}
		}
		l := label{ID: f.newID("Label_"), Name: name, Type: "user"}
		f.labels[l.ID] = l
		reply(200, l)
	case r.Method == "GET" && path == "/messages":
		var list []*fakeMessage
		for _, m := range f.msgs {
			if lid := q.Get("labelIds"); lid != "" && !m.labels[lid] {
				continue
			}
			if f.matches(m, q.Get("q")) {
				list = append(list, m)
			}
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].at.Equal(list[j].at) {
				return list[i].id > list[j].id
			}
			return list[i].at.After(list[j].at)
		})
		if n, _ := strconv.Atoi(q.Get("maxResults")); n > 0 && len(list) > n {
			list = list[:n]
		}
		out := []map[string]string{}
		for _, m := range list {
			out = append(out, map[string]string{"id": m.id, "threadId": m.thread})
		}
		reply(200, map[string]any{"messages": out})
	case reMsg.MatchString(path):
		sm := reMsg.FindStringSubmatch(path)
		m, ok := f.msgs[sm[1]]
		if !ok {
			notFound()
			return
		}
		switch r.Method + " " + sm[2] {
		case "GET ":
			reply(200, f.view(m, q.Get("format")))
		case "POST /modify":
			changed := false
			for _, l := range strs(in["addLabelIds"]) {
				if _, ok := f.labels[l]; !ok {
					reply(400, map[string]any{"error": map[string]any{"code": 400, "message": "Invalid label"}})
					return
				}
				changed = changed || !m.labels[l]
				m.labels[l] = true
			}
			for _, l := range strs(in["removeLabelIds"]) {
				changed = changed || m.labels[l]
				delete(m.labels, l)
			}
			if changed {
				f.history++
				f.events = append(f.events, histEvent{id: f.history})
			}
			reply(200, f.view(m, "minimal"))
		case "POST /trash":
			m.labels["TRASH"] = true
			delete(m.labels, "INBOX")
			reply(200, f.view(m, "minimal"))
		default:
			http.Error(w, "unexpected", 405)
		}
	case r.Method == "GET" && reThread.MatchString(path):
		tid := reThread.FindStringSubmatch(path)[1]
		var ms []map[string]any
		for _, m := range f.msgs {
			if m.thread == tid {
				ms = append(ms, f.view(m, "full"))
			}
		}
		if len(ms) == 0 {
			notFound()
			return
		}
		reply(200, map[string]any{"id": tid, "messages": ms})
	case r.Method == "GET" && path == "/drafts":
		out := []map[string]any{}
		for did, mid := range f.drafts {
			if m := f.msgs[mid]; m != nil && f.matches(m, q.Get("q")) {
				out = append(out, map[string]any{"id": did, "message": map[string]string{"id": m.id, "threadId": m.thread}})
			}
		}
		reply(200, map[string]any{"drafts": out})
	case r.Method == "POST" && path == "/drafts":
		msg := in["message"].(map[string]any)
		raw, err := base64.URLEncoding.DecodeString(msg["raw"].(string))
		if err != nil {
			reply(400, map[string]any{"error": map[string]any{"code": 400, "message": "bad raw"}})
			return
		}
		thread, _ := msg["threadId"].(string)
		m := f.add(raw, thread, "DRAFT")
		did := f.newID("r-")
		f.drafts[did] = m.id
		reply(200, map[string]any{"id": did, "message": map[string]any{"id": m.id, "threadId": m.thread, "labelIds": []string{"DRAFT"}}})
	case r.Method == "GET" && reDraft.MatchString(path):
		did := reDraft.FindStringSubmatch(path)[1]
		mid, ok := f.drafts[did]
		if !ok {
			notFound()
			return
		}
		if format := q.Get("format"); format != "" && format != "minimal" {
			reply(200, map[string]any{"id": did, "message": f.view(f.msgs[mid], format)})
			return
		}
		reply(200, map[string]any{"id": did, "message": map[string]any{"id": mid}})
	case r.Method == "POST" && path == "/drafts/send":
		did, _ := in["id"].(string)
		mid, ok := f.drafts[did]
		if !ok {
			notFound()
			return
		}
		f.sendCalls++
		d := f.msgs[mid]
		delete(f.drafts, did)
		delete(f.msgs, mid)
		// Gmail sends the draft as a new message with SENT, keeping its
		// Message-ID header.
		s := f.add(d.raw, d.thread, "SENT")
		e, _ := gomsg.Read(bytes.NewReader(d.raw))
		h := gomail.Header{Header: e.Header}
		to, _ := h.AddressList("To")
		subj, _ := h.Subject()
		o := mailtest.Outgoing{Subject: subj}
		for _, a := range to {
			o.To = append(o.To, a.Address)
		}
		f.sent = append(f.sent, o)
		reply(200, map[string]any{"id": s.id, "threadId": s.thread, "labelIds": []string{"SENT"}})
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, path)
		http.Error(w, "unexpected", 405)
	}
}

func has(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func strs(v any) []string {
	var out []string
	if l, ok := v.([]any); ok {
		for _, x := range l {
			out = append(out, fmt.Sprint(x))
		}
	}
	return out
}

func fakeClient(t *testing.T, f *fakeGmail, srv *httptest.Server) *Client {
	t.Helper()
	c, err := New(connect.Account{Provider: connect.Google, Address: "me@gmail.example", AccessToken: "tok"},
		WithBaseURL(srv.URL+"/gmail/v1/users/me"), WithClock(f.now), WithRetry(1, time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestConformance(t *testing.T) {
	f := newFakeGmail(t)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	mailtest.Run(t, mailtest.Harness{
		Provider: connect.Google,
		Owner:    "me@gmail.example",
		Open:     func(t *testing.T) mail.Mailbox { return fakeClient(t, f, srv) },
		Deliver:  func(_ *testing.T, in mailtest.Incoming) { f.deliver(in) },
		Sent:     func(_ *testing.T, s string) []mailtest.Outgoing { return f.outgoing(s) },
		Tick:     f.tick,
	})
}
