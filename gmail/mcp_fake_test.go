package gmail

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail/mailtest"
	"github.com/flowdsl/integrations/packet"
)

// fakeMCP is a stateful fake of the Gmail MCP server at the level of
// JSON-RPC: the response shapes follow the 2026-12-11 spike (structuredContent
// with threads / labels / drafts, isError for tool failures, -32020 for
// missing headers, -32021 for tools that need a person's confirmation). No
// live Google call is made anywhere.
type fakeMCP struct {
	mu     sync.Mutex
	t      *testing.T
	clock  time.Time
	seq    int
	msgs   map[string]*mcpFakeMsg
	drafts map[string]string // draft id → message id
	labels map[string]mcpFakeLabel
	sent   []mailtest.Outgoing

	requests   []mcpRequest // every request, in order
	created    []map[string]any
	rawFails   bool // get_message RAW fails (a message with attachments)
	throttle   int  // answer this many requests with 429 first
	httpStatus int  // when set, answer every request with this status
	sseReply   bool
}

type mcpRequest struct {
	Method, Name string
	Args         map[string]any
}

type mcpFakeMsg struct {
	id, thread string
	labels     map[string]bool
	at         time.Time
	from       packet.Address
	replyTo    []packet.Address
	to         []string
	subject    string
	body       string
}

type mcpFakeLabel struct{ id, name, typ string }

func newFakeMCP(t *testing.T) *fakeMCP {
	f := &fakeMCP{t: t, clock: time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC), msgs: map[string]*mcpFakeMsg{}, drafts: map[string]string{}, labels: map[string]mcpFakeLabel{}}
	for _, l := range []string{"INBOX", "SENT", "DRAFT", "SPAM", "TRASH", "UNREAD", "STARRED", "IMPORTANT"} {
		f.labels[l] = mcpFakeLabel{l, l, "system"}
	}
	return f
}

func (f *fakeMCP) tick() { f.mu.Lock(); f.clock = f.clock.Add(time.Second); f.mu.Unlock() }
func (f *fakeMCP) advance(d time.Duration) {
	f.mu.Lock()
	f.clock = f.clock.Add(d)
	f.mu.Unlock()
}
func (f *fakeMCP) now() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.clock }
func (f *fakeMCP) id(p string) string {
	f.seq++
	return fmt.Sprintf("%s%x", p, 0x19a0000+f.seq)
}

func baseSubject(s string) string {
	s = strings.TrimSpace(s)
	for strings.HasPrefix(strings.ToLower(s), "re:") || strings.HasPrefix(strings.ToLower(s), "fwd:") {
		s = strings.TrimSpace(s[strings.IndexByte(s, ':')+1:])
	}
	return s
}

// add stores a message; Gmail threads by subject, so a "Re:" joins the thread
// of a message with the same base subject.
func (f *fakeMCP) add(m *mcpFakeMsg, thread string, labels ...string) *mcpFakeMsg {
	m.id, m.labels, m.at = f.id("m"), map[string]bool{}, f.clock
	if thread == "" {
		for _, o := range f.msgs {
			if baseSubject(o.subject) == baseSubject(m.subject) && !o.labels["DRAFT"] {
				thread = o.thread
			}
		}
	}
	if thread == "" {
		thread = f.id("t")
	}
	m.thread = thread
	for _, l := range labels {
		m.labels[l] = true
	}
	f.msgs[m.id] = m
	return m
}

func (f *fakeMCP) deliver(in mailtest.Incoming) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.add(&mcpFakeMsg{from: in.From, replyTo: in.ReplyTo, to: []string{"me@gmail.example"}, subject: in.Subject, body: in.Body}, "", "INBOX", "UNREAD")
}

func (f *fakeMCP) outgoing(subject string) []mailtest.Outgoing {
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

func (f *fakeMCP) count(tool string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if r.Name == tool {
			n++
		}
	}
	return n
}

func (f *fakeMCP) labelIDs(m *mcpFakeMsg) []string {
	var ls []string
	for l := range m.labels {
		ls = append(ls, l)
	}
	sort.Strings(ls)
	return ls
}

func addrString(a packet.Address) string {
	if a.Name != "" {
		return a.Name + " <" + a.Address + ">"
	}
	return a.Address
}

func (f *fakeMCP) view(m *mcpFakeMsg, format string) map[string]any {
	v := map[string]any{
		"id": m.id, "threadId": m.thread, "labelIds": f.labelIDs(m),
		"internalDate": strconv.FormatInt(m.at.UnixMilli(), 10), "date": m.at.Format(time.RFC1123Z),
		"historyId": "12345", "sender": addrString(m.from), "toRecipients": m.to,
		"subject": m.subject, "snippet": "snip &amp; more", "sizeEstimate": 1234,
	}
	// the spike: FULL_CONTENT has no Message-ID, In-Reply-To or Reply-To
	if format == "FULL_CONTENT" {
		v["plaintextBody"] = m.body
	}
	return v
}

func (f *fakeMCP) rawOf(m *mcpFakeMsg) string {
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", addrString(m.from))
	if len(m.replyTo) > 0 {
		var rt []string
		for _, a := range m.replyTo {
			rt = append(rt, addrString(a))
		}
		fmt.Fprintf(&b, "Reply-To: %s\r\n", strings.Join(rt, ", "))
	}
	fmt.Fprintf(&b, "To: %s\r\nSubject: %s\r\nMessage-ID: <%s@mail.example>\r\n\r\n%s\r\n", strings.Join(m.to, ", "), m.subject, m.id, m.body)
	return base64.URLEncoding.EncodeToString([]byte(b.String()))
}

type searchTerm struct {
	neg      bool
	key, val string
}

func parseQuery(q string) []searchTerm {
	var out []searchTerm
	for len(strings.TrimSpace(q)) > 0 {
		q = strings.TrimSpace(q)
		neg := false
		if strings.HasPrefix(q, "-") {
			neg, q = true, q[1:]
		}
		i := strings.IndexByte(q, ':')
		if i < 0 {
			break
		}
		key := q[:i]
		rest := q[i+1:]
		var val string
		if strings.HasPrefix(rest, `"`) {
			j := strings.IndexByte(rest[1:], '"')
			val, q = rest[1:1+j], rest[j+2:]
		} else {
			j := strings.IndexByte(rest, ' ')
			if j < 0 {
				j = len(rest)
			}
			val, q = rest[:j], rest[j:]
		}
		out = append(out, searchTerm{neg, key, val})
	}
	return out
}

func (f *fakeMCP) matches(m *mcpFakeMsg, terms []searchTerm) bool {
	inDrafts := false
	for _, t := range terms {
		if t.key == "in" && t.val == "drafts" && !t.neg {
			inDrafts = true
		}
	}
	if m.labels["DRAFT"] != inDrafts {
		return false
	}
	for _, t := range terms {
		var ok bool
		switch t.key {
		case "in":
			ok = m.labels[map[string]string{"inbox": "INBOX", "sent": "SENT", "drafts": "DRAFT", "spam": "SPAM", "trash": "TRASH"}[t.val]]
		case "is":
			ok = m.labels[strings.ToUpper(strings.TrimSuffix(t.val, "d"))] || m.labels[strings.ToUpper(t.val)]
		case "label":
			for _, l := range f.labels {
				if l.name == t.val && m.labels[l.id] {
					ok = true
				}
			}
		case "after": // exact to the second: internalDate >= N
			n, _ := strconv.ParseInt(t.val, 10, 64)
			ok = m.at.Unix() >= n
		case "subject":
			ok = strings.Contains(strings.ToLower(m.subject), strings.ToLower(t.val))
		case "to":
			for _, a := range m.to {
				ok = ok || strings.EqualFold(a, t.val)
			}
		default:
			f.t.Errorf("fake MCP: unsupported query term %s:%s", t.key, t.val)
		}
		if ok == t.neg {
			return false
		}
	}
	return true
}

type rpcFault struct {
	code    int
	message string
	data    any
}

func (f *fakeMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	writeJSON := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	if f.httpStatus != 0 {
		writeJSON(f.httpStatus, map[string]any{"error": map[string]any{"code": f.httpStatus, "message": "forced"}})
		return
	}
	if f.throttle > 0 {
		f.throttle--
		w.Header().Set("Retry-After", "0")
		writeJSON(429, map[string]any{"error": map[string]any{"code": 429, "message": "slow down"}})
		return
	}
	if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer tok" {
		writeJSON(401, map[string]any{"error": map[string]any{"code": 401, "message": "Invalid token"}})
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	_ = json.Unmarshal(raw, &req)
	fail := func(status, code int, msg string, data any) {
		writeJSON(status, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": code, "message": msg, "data": data}})
	}
	// Google's rule: every request needs Mcp-Method; tools/call also Mcp-Name.
	if r.Header.Get("Mcp-Method") != req.Method || (req.Method == "tools/call" && r.Header.Get("Mcp-Name") != req.Params.Name) {
		fail(400, -32020, "Header mismatch", nil)
		return
	}
	f.requests = append(f.requests, mcpRequest{Method: req.Method, Name: req.Params.Name, Args: req.Params.Arguments})
	if req.Method != "tools/call" {
		fail(404, -32601, "method not found", nil)
		return
	}
	out, fault, toolErr := f.call(req.Params.Name, req.Params.Arguments)
	if fault != nil {
		fail(200, fault.code, fault.message, fault.data)
		return
	}
	res := map[string]any{}
	if toolErr != "" {
		res["isError"] = true
		res["content"] = []map[string]string{{"type": "text", "text": toolErr}}
	} else {
		b, _ := json.Marshal(out)
		res["content"] = []map[string]string{{"type": "text", "text": string(b)}}
		res["structuredContent"] = out
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
	if f.sseReply {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", body)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func strList(v any) []string {
	var out []string
	if l, ok := v.([]any); ok {
		for _, x := range l {
			out = append(out, fmt.Sprint(x))
		}
	}
	return out
}

func (f *fakeMCP) confirm(tool string) *rpcFault {
	return &rpcFault{-32021, "This action requires user confirmation (" + tool + ")", map[string]any{"requiredCapabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}}
}

// call runs one tool. It returns a result, a JSON-RPC fault, or a tool error text.
func (f *fakeMCP) call(tool string, a map[string]any) (any, *rpcFault, string) {
	str := func(k string) string { s, _ := a[k].(string); return s }
	msg := func() (*mcpFakeMsg, string) {
		m, ok := f.msgs[str("messageId")]
		if !ok {
			return nil, "Message not found."
		}
		return m, ""
	}
	switch tool {
	case "list_labels":
		var out []map[string]any
		for _, l := range f.labels {
			e := map[string]any{"labelId": l.id, "displayName": l.name, "type": l.typ}
			if l.id == "INBOX" {
				var mt, mu int
				threads, unreadThreads := map[string]bool{}, map[string]bool{}
				for _, m := range f.msgs {
					if m.labels["INBOX"] {
						mt++
						threads[m.thread] = true
						if m.labels["UNREAD"] {
							mu++
							unreadThreads[m.thread] = true
						}
					}
				}
				e["messagesTotal"], e["messagesUnread"], e["threadsTotal"], e["threadsUnread"] = strconv.Itoa(mt), strconv.Itoa(mu), len(threads), len(unreadThreads)
			}
			out = append(out, e)
		}
		return map[string]any{"labels": out}, nil, ""
	case "create_label":
		for _, l := range f.labels {
			if strings.EqualFold(l.name, str("displayName")) {
				return nil, nil, "Label name exists or conflicts."
			}
		}
		l := mcpFakeLabel{f.id("Label_"), str("displayName"), "user"}
		f.labels[l.id] = l
		return map[string]any{"labelId": l.id, "displayName": l.name}, nil, ""
	case "search_threads":
		terms := parseQuery(str("query"))
		byThread := map[string][]*mcpFakeMsg{}
		for _, m := range f.msgs {
			if f.matches(m, terms) {
				byThread[m.thread] = append(byThread[m.thread], m)
			}
		}
		type th struct {
			id   string
			msgs []*mcpFakeMsg
			last time.Time
		}
		var ts []th
		for id, ms := range byThread {
			t := th{id: id, msgs: ms}
			for _, m := range ms {
				if m.at.After(t.last) {
					t.last = m.at
				}
			}
			ts = append(ts, t)
		}
		sort.Slice(ts, func(i, j int) bool {
			if ts[i].last.Equal(ts[j].last) {
				return ts[i].id > ts[j].id
			}
			return ts[i].last.After(ts[j].last)
		})
		size, _ := a["pageSize"].(float64)
		if size <= 0 {
			size = 20
		}
		off := 0
		if tok := str("pageToken"); tok != "" {
			off, _ = strconv.Atoi(strings.TrimPrefix(tok, "tok"))
		}
		end := off + int(size)
		next := ""
		if end < len(ts) {
			next = "tok" + strconv.Itoa(end)
		} else {
			end = len(ts)
		}
		out := []map[string]any{}
		for _, t := range ts[min(off, end):end] {
			ms := []map[string]any{}
			for _, m := range t.msgs {
				ms = append(ms, map[string]any{"id": m.id, "date": m.at.Format(time.RFC1123Z)})
			}
			out = append(out, map[string]any{"id": t.id, "messages": ms})
		}
		res := map[string]any{"threads": out, "resultCountEstimate": len(ts)}
		if next != "" {
			res["nextPageToken"] = next
		}
		return res, nil, ""
	case "get_message":
		m, e := msg()
		if e != "" {
			return nil, nil, e
		}
		switch str("messageFormat") {
		case "RAW":
			if f.rawFails {
				return nil, nil, "RAW format is not supported for messages with attachments."
			}
			return map[string]any{"id": m.id, "threadId": m.thread, "raw": f.rawOf(m)}, nil, ""
		case "METADATA_ONLY", "FULL_CONTENT":
			return f.view(m, str("messageFormat")), nil, ""
		}
		return nil, nil, "bad messageFormat"
	case "get_thread":
		var ms []map[string]any
		var list []*mcpFakeMsg
		for _, m := range f.msgs {
			if m.thread == str("threadId") {
				list = append(list, m)
			}
		}
		sort.Slice(list, func(i, j int) bool { return list[i].at.Before(list[j].at) })
		for _, m := range list {
			ms = append(ms, f.view(m, str("messageFormat")))
		}
		if len(ms) == 0 {
			return nil, nil, "Thread not found."
		}
		return map[string]any{"id": str("threadId"), "messageCount": len(ms), "messages": ms}, nil, ""
	case "label_message", "update_message_labels", "unlabel_message":
		m, e := msg()
		if e != "" {
			return nil, nil, e
		}
		add, rem := strList(a["addLabelIds"]), strList(a["removeLabelIds"])
		if tool == "label_message" {
			add = strList(a["labelIds"])
		}
		if tool == "unlabel_message" {
			rem = strList(a["labelIds"])
		}
		for _, l := range rem {
			if l == "INBOX" {
				return nil, f.confirm(tool), "" // nothing changes
			}
		}
		for _, l := range add {
			if _, ok := f.labels[l]; !ok {
				return nil, nil, "Invalid label " + l
			}
		}
		for _, l := range add {
			m.labels[l] = true
		}
		for _, l := range rem {
			delete(m.labels, l)
		}
		return f.view(m, "METADATA_ONLY"), nil, ""
	case "trash_message":
		if _, e := msg(); e != "" {
			return nil, nil, e
		}
		return nil, f.confirm(tool), ""
	case "create_draft":
		f.created = append(f.created, a)
		m := &mcpFakeMsg{from: packet.Address{Address: "me@gmail.example"}, to: strList(a["to"]), subject: str("subject"), body: str("body")}
		thread := ""
		if rid := str("replyToMessageId"); rid != "" {
			o, ok := f.msgs[rid]
			if !ok {
				return nil, nil, "Message not found."
			}
			thread = o.thread
		}
		if thread == "" {
			thread = f.id("t")
		}
		f.add(m, thread, "DRAFT")
		did := f.id("r-")
		f.drafts[did] = m.id
		return map[string]any{"id": did, "threadId": m.thread, "message": map[string]any{"id": m.id, "threadId": m.thread}}, nil, ""
	case "list_drafts":
		var out []map[string]any
		for did, mid := range f.drafts {
			out = append(out, map[string]any{"id": did, "message": map[string]any{"id": mid, "threadId": f.msgs[mid].thread}})
		}
		sort.Slice(out, func(i, j int) bool { return out[i]["id"].(string) > out[j]["id"].(string) })
		return map[string]any{"drafts": out}, nil, ""
	case "get_draft":
		mid, ok := f.drafts[str("draftId")]
		if !ok {
			return nil, nil, "The requested draft could not be found."
		}
		v := f.view(f.msgs[mid], str("messageFormat"))
		v["id"], v["messageId"] = str("draftId"), mid
		return v, nil, ""
	case "send_message":
		mid, ok := f.drafts[str("draftId")]
		if !ok {
			return nil, nil, "The requested draft could not be found."
		}
		d := f.msgs[mid]
		delete(f.drafts, str("draftId"))
		delete(f.msgs, mid)
		s := f.add(&mcpFakeMsg{from: d.from, to: d.to, subject: d.subject, body: d.body}, d.thread, "SENT")
		f.sent = append(f.sent, mailtest.Outgoing{To: d.to, Subject: d.subject})
		return map[string]any{"id": s.id, "threadId": s.thread}, nil, ""
	case "forward":
		o, e := msg()
		if e != "" {
			return nil, nil, e
		}
		to := strList(a["to"])
		s := f.add(&mcpFakeMsg{from: packet.Address{Address: "me@gmail.example"}, to: to, subject: "Fwd: " + o.subject, body: str("forwardText") + "\n---------- Forwarded message ---------\n" + o.body}, "", "SENT")
		f.sent = append(f.sent, mailtest.Outgoing{To: to, Subject: s.subject})
		return map[string]any{"id": s.id, "threadId": s.thread}, nil, ""
	}
	f.t.Errorf("fake MCP: unexpected tool %s", tool)
	return nil, nil, "unknown tool"
}

func newMCPClient(t *testing.T, f *fakeMCP, srv *httptest.Server, opts ...MCPOption) *MCPClient {
	t.Helper()
	opts = append([]MCPOption{WithMCPURL(srv.URL + "/mcp/v1"), WithMCPClock(f.now), WithMCPRetry(2, time.Second)}, opts...)
	c, err := NewMCP(connect.Account{Provider: connect.Google, Address: "me@gmail.example", AccessToken: "tok"}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
