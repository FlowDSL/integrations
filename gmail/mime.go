package gmail

import (
	"bytes"
	"errors"
	"html"
	"io"
	"regexp"
	"strings"
	"time"

	gomail "github.com/emersion/go-message/mail"

	"github.com/flowdsl/integrations/packet"
)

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

// htmlUnescape undoes the entities Gmail puts in snippets.
func htmlUnescape(s string) string { return html.UnescapeString(s) }

func mailAddrs(as []packet.Address) []*gomail.Address {
	out := make([]*gomail.Address, 0, len(as))
	for _, a := range as {
		out = append(out, &gomail.Address{Name: a.Name, Address: a.Address})
	}
	return out
}

func msgIDs(s string) []string {
	var out []string
	for _, f := range strings.Fields(s) {
		if f = strings.Trim(f, "<>,"); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// buildDraft writes a plain-text message. A reply gets the original's
// thread headers so Gmail and other mail apps thread it.
func buildDraft(from, stamp string, now time.Time, req packet.DraftRequested, orig *message) ([]byte, error) {
	if len(req.To) == 0 {
		return nil, errors.New("gmail: draft has no recipients")
	}
	var h gomail.Header
	h.SetDate(now)
	h.SetAddressList("From", []*gomail.Address{{Address: from}})
	h.SetAddressList("To", mailAddrs(req.To))
	if len(req.Cc) > 0 {
		h.SetAddressList("Cc", mailAddrs(req.Cc))
	}
	h.SetSubject(req.Subject)
	h.SetMessageID(strings.Trim(stamp, "<>"))
	if orig != nil {
		if id := strings.Trim(orig.Payload.header("Message-ID"), "<> "); id != "" {
			refs := append(msgIDs(orig.Payload.header("References")), id)
			h.SetMsgIDList("In-Reply-To", []string{id})
			h.SetMsgIDList("References", refs)
		}
	}
	if req.Language != "" {
		h.Set("Content-Language", req.Language)
	}
	h.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	h.Set("Content-Transfer-Encoding", "quoted-printable")
	var buf bytes.Buffer
	w, err := gomail.CreateSingleInlineWriter(&buf, h)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(w, req.BodyText); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// buildForward writes the forward: the comment as text and the original
// attached whole, so its attachments and formatting go along.
func buildForward(from, stamp string, now time.Time, req packet.ForwardApproved, orig []byte) ([]byte, error) {
	subject := ""
	if r, err := gomail.CreateReader(bytes.NewReader(orig)); r != nil {
		subject, _ = r.Header.Subject()
		_ = err
	}
	fwd := subject
	if l := strings.ToLower(fwd); !strings.HasPrefix(l, "fwd:") && !strings.HasPrefix(l, "fw:") {
		fwd = "Fwd: " + fwd
	}
	var h gomail.Header
	h.SetDate(now)
	h.SetAddressList("From", []*gomail.Address{{Address: from}})
	h.SetAddressList("To", mailAddrs(req.To))
	h.SetSubject(fwd)
	h.SetMessageID(strings.Trim(stamp, "<>"))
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
	name := strings.Map(func(r rune) rune {
		if strings.ContainsRune(`/\:*?"<>|`, r) || r < 32 {
			return '_'
		}
		return r
	}, strings.TrimSpace(subject))
	if name == "" {
		name = "message"
	}
	if r := []rune(name); len(r) > 60 {
		name = string(r[:60])
	}
	ah.SetFilename(name + ".eml")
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
