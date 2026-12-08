package imapsmtp

import (
	"bytes"
	"errors"
	"html"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/emersion/go-message"
	gomail "github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"

	"github.com/flowdsl/integrations/packet"
)

// parsedMessage is what the provider reads from a message's header and text.
type parsedMessage struct {
	messageID  string // without <>
	inReplyTo  []string
	references []string
	subject    string
	from       packet.Address
	to, cc     []packet.Address
	replyTo    []packet.Address
	date       time.Time
	importance string
	text       string
}

// threadRoot is the conversation id: the first message the References
// header names, else the one replied to, else this message.
func (p parsedMessage) threadRoot() string {
	switch {
	case len(p.references) > 0:
		return p.references[0]
	case len(p.inReplyTo) > 0:
		return p.inReplyTo[0]
	}
	return p.messageID
}

// parseMessage reads the header and, with body, the text of a message. raw
// may be cut short (bodies are read up to maxFetch); whatever parses is kept.
func parseMessage(raw []byte, body bool) parsedMessage {
	var p parsedMessage
	r, err := gomail.CreateReader(bytes.NewReader(raw))
	if r == nil {
		// Unknown charset or encoding: the header may still be readable.
		if e, err2 := message.Read(bytes.NewReader(raw)); err2 == nil || message.IsUnknownCharset(err2) || message.IsUnknownEncoding(err2) {
			readHeader(&p, gomail.Header{Header: e.Header})
		}
		return p
	}
	_ = err
	readHeader(&p, r.Header)
	if !body {
		return p
	}
	var plain, htmlText string
	for {
		part, err := r.NextPart()
		if err != nil {
			break
		}
		h, ok := part.Header.(*gomail.InlineHeader)
		if !ok {
			continue
		}
		ct, _, _ := h.ContentType()
		b, _ := io.ReadAll(io.LimitReader(part.Body, maxFetch))
		switch {
		case ct == "text/plain" && plain == "":
			plain = string(b)
		case ct == "text/html" && htmlText == "":
			htmlText = htmlToText(string(b))
		}
	}
	p.text = plain
	if strings.TrimSpace(p.text) == "" {
		p.text = htmlText
	}
	p.text = strings.TrimSpace(strings.ReplaceAll(p.text, "\r\n", "\n"))
	return p
}

func readHeader(p *parsedMessage, h gomail.Header) {
	p.messageID, _ = h.MessageID()
	p.inReplyTo, _ = h.MsgIDList("In-Reply-To")
	p.references, _ = h.MsgIDList("References")
	p.subject, _ = h.Subject()
	p.date, _ = h.Date()
	if l, _ := h.AddressList("From"); len(l) > 0 {
		p.from = packet.Address{Name: l[0].Name, Address: l[0].Address}
	}
	p.to = addrs(h, "To")
	p.cc = addrs(h, "Cc")
	p.replyTo = addrs(h, "Reply-To")
	imp := strings.ToLower(strings.TrimSpace(h.Get("Importance")))
	switch {
	case imp == "high" || imp == "low" || imp == "normal":
		p.importance = imp
	case strings.HasPrefix(h.Get("X-Priority"), "1"), strings.HasPrefix(h.Get("X-Priority"), "2"):
		p.importance = "high"
	case strings.HasPrefix(h.Get("X-Priority"), "4"), strings.HasPrefix(h.Get("X-Priority"), "5"):
		p.importance = "low"
	}
}

func addrs(h gomail.Header, key string) []packet.Address {
	l, _ := h.AddressList(key)
	if len(l) == 0 {
		return nil
	}
	out := make([]packet.Address, 0, len(l))
	for _, a := range l {
		out = append(out, packet.Address{Name: a.Name, Address: a.Address})
	}
	return out
}

var (
	reDrop  = regexp.MustCompile(`(?is)<(script|style|head)[^>]*>.*?</(script|style|head)>`)
	reBreak = regexp.MustCompile(`(?i)<(br|/p|/div|/li|/tr|/h[1-6])[^>]*>`)
	reTag   = regexp.MustCompile(`<[^>]*>`)
	reBlank = regexp.MustCompile(`\n{3,}`)
)

func htmlToText(s string) string {
	s = reDrop.ReplaceAllString(s, "")
	s = reBreak.ReplaceAllString(s, "\n")
	s = reTag.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(l)
	}
	return reBlank.ReplaceAllString(strings.Join(lines, "\n"), "\n\n")
}

func mailAddrs(as []packet.Address) []*gomail.Address {
	out := make([]*gomail.Address, 0, len(as))
	for _, a := range as {
		out = append(out, &gomail.Address{Name: a.Name, Address: a.Address})
	}
	return out
}

// decodePart undoes a part's transfer encoding and charset.
func decodePart(b []byte, encoding, charset string) string {
	var h message.Header
	ct := "text/plain"
	if charset != "" {
		ct += "; charset=" + mimeQuote(charset)
	}
	h.Set("Content-Type", ct)
	if encoding != "" {
		h.Set("Content-Transfer-Encoding", encoding)
	}
	e, err := message.New(h, bytes.NewReader(b))
	if err != nil && e == nil {
		return string(b)
	}
	out, _ := io.ReadAll(io.LimitReader(e.Body, maxFetch))
	return string(out)
}

func mimeQuote(s string) string {
	if strings.ContainsAny(s, " ()<>@,;:\\\"/[]?=") {
		return `"` + strings.ReplaceAll(s, `"`, "") + `"`
	}
	return s
}

// buildDraft writes a plain-text message. A reply gets the original's
// thread headers (In-Reply-To, References) so mail apps thread it.
func buildDraft(from, id string, now time.Time, req packet.DraftRequested, orig *parsedMessage) (raw []byte, thread string, err error) {
	if len(req.To) == 0 {
		return nil, "", &Error{Op: "draft", Err: errors.New("draft has no recipients")}
	}
	var h gomail.Header
	h.SetDate(now)
	h.SetAddressList("From", []*gomail.Address{{Address: from}})
	h.SetAddressList("To", mailAddrs(req.To))
	if len(req.Cc) > 0 {
		h.SetAddressList("Cc", mailAddrs(req.Cc))
	}
	h.SetSubject(req.Subject)
	h.SetMessageID(id)
	thread = id
	if orig != nil && orig.messageID != "" {
		refs := append(append([]string{}, orig.references...), orig.messageID)
		if len(refs) == 1 && len(orig.inReplyTo) > 0 {
			refs = append([]string{orig.inReplyTo[0]}, refs...)
		}
		h.SetMsgIDList("In-Reply-To", []string{orig.messageID})
		h.SetMsgIDList("References", refs)
		thread = refs[0]
	}
	if req.Language != "" {
		h.Set("Content-Language", req.Language)
	}
	h.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	h.Set("Content-Transfer-Encoding", "quoted-printable")
	var buf bytes.Buffer
	w, err := gomail.CreateSingleInlineWriter(&buf, h)
	if err != nil {
		return nil, "", err
	}
	if _, err := io.WriteString(w, req.BodyText); err != nil {
		return nil, "", err
	}
	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), thread, nil
}

// buildForward writes the forward: the comment as text, and the original
// message attached whole (message/rfc822).
func buildForward(from, id string, now time.Time, req packet.ForwardApproved, orig []byte) ([]byte, error) {
	op := parseMessage(orig, false)
	subject := op.subject
	if !strings.HasPrefix(strings.ToLower(subject), "fwd:") && !strings.HasPrefix(strings.ToLower(subject), "fw:") {
		subject = "Fwd: " + subject
	}
	var h gomail.Header
	h.SetDate(now)
	h.SetAddressList("From", []*gomail.Address{{Address: from}})
	h.SetAddressList("To", mailAddrs(req.To))
	h.SetSubject(subject)
	h.SetMessageID(id)
	var buf bytes.Buffer
	mw, err := gomail.CreateWriter(&buf, h)
	if err != nil {
		return nil, err
	}
	var th gomail.InlineHeader
	th.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	th.Set("Content-Transfer-Encoding", "quoted-printable")
	tw, err := mw.CreateSingleInline(th)
	if err != nil {
		return nil, err
	}
	comment := req.Comment
	if comment == "" {
		comment = "Forwarded message attached."
	}
	if _, err := io.WriteString(tw, comment); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	var ah gomail.AttachmentHeader
	ah.SetContentType("message/rfc822", nil)
	ah.SetFilename(safeFilename(op.subject) + ".eml")
	aw, err := mw.CreateAttachment(ah)
	if err != nil {
		return nil, err
	}
	if _, err := aw.Write(orig); err != nil {
		return nil, err
	}
	if err := aw.Close(); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func safeFilename(s string) string {
	s = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`/\:*?"<>|`, r) || r < 32 {
			return '_'
		}
		return r
	}, strings.TrimSpace(s))
	if s == "" {
		s = "message"
	}
	if r := []rune(s); len(r) > 60 {
		s = string(r[:60])
	}
	return s
}

// envelopeOf reads a saved draft's recipients (To, Cc, Bcc) and returns the
// message to transmit, without the Bcc header.
func envelopeOf(raw []byte, from string) (string, []string, []byte, error) {
	e, err := message.Read(bytes.NewReader(raw))
	if err != nil && !message.IsUnknownCharset(err) && !message.IsUnknownEncoding(err) {
		return "", nil, nil, &Error{Op: "read draft", Err: err}
	}
	h := gomail.Header{Header: e.Header}
	var rcpts []string
	for _, k := range []string{"To", "Cc", "Bcc"} {
		l, _ := h.AddressList(k)
		for _, a := range l {
			rcpts = append(rcpts, a.Address)
		}
	}
	if len(rcpts) == 0 {
		return "", nil, nil, &Error{Op: "send", Err: errors.New("the draft has no recipients")}
	}
	if h.Get("Bcc") == "" {
		return from, rcpts, raw, nil
	}
	h.Del("Bcc")
	var buf bytes.Buffer
	if err := textproto.WriteHeader(&buf, h.Header.Header); err != nil {
		return "", nil, nil, err
	}
	// Copy the body as it is stored: no re-encoding.
	body := raw
	if i := bytes.Index(raw, []byte("\r\n\r\n")); i >= 0 {
		body = raw[i+4:]
	} else if i := bytes.Index(raw, []byte("\n\n")); i >= 0 {
		body = raw[i+2:]
	}
	return from, rcpts, append(buf.Bytes(), body...), nil
}
