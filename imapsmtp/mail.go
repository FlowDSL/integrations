package imapsmtp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/packet"
)

// maxPerPoll bounds how many messages one New returns. The rest come on the
// next poll: the cursor stops at the last message returned.
const maxPerPoll = 100

// maxFetch is how much of a message is read for its text body.
const maxFetch = 512 << 10

// cursor is the mail-new position: the folder's UIDVALIDITY and the last
// UID handled. Since is the poll time, used to find new mail if the server
// ever renumbers the folder (a new UIDVALIDITY).
type cursor struct {
	V     int    `json:"v"`
	UV    uint32 `json:"uv"`
	UID   uint32 `json:"uid"`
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
	if err != nil || c.V != 1 || c.UV == 0 {
		return cursor{}, &Error{Op: "mail cursor", Err: errors.New("unreadable mail cursor")}
	}
	return c, nil
}

func folderOr(f string) string {
	if f == "" {
		return "Inbox"
	}
	return f
}

// New returns messages that arrived in the folder after the cursor, oldest
// first, and the cursor to commit once they are handled. An empty cursor
// starts from now and reads nothing. The folder is opened read-only, so
// nothing is marked read.
func (c *Client) New(ctx context.Context, cur string, opt mail.NewOptions) ([]packet.EmailReceived, string, error) {
	var pos cursor
	if cur != "" {
		var err error
		if pos, err = decodeCursor(cur); err != nil {
			return nil, "", err
		}
	}
	folder := folderOr(opt.Folder)
	var out []packet.EmailReceived
	var next cursor
	err := c.session(ctx, func(s *session) error {
		box, err := s.resolve(folder, false)
		if err != nil {
			return err
		}
		d, err := s.selectBox(box, false)
		if err != nil {
			return err
		}
		now := c.now()
		if cur == "" {
			last, err := s.lastUID(d)
			if err != nil {
				return err
			}
			next = cursor{UV: d.UIDValidity, UID: uint32(last), Since: now.Unix()}
			return nil
		}
		var uids []imap.UID
		if d.UIDValidity == pos.UV {
			uids, err = s.search(&imap.SearchCriteria{UID: []imap.UIDSet{{{Start: imap.UID(pos.UID + 1), Stop: 0}}}})
			if err != nil {
				return err
			}
			kept := uids[:0]
			for _, u := range uids {
				if uint32(u) > pos.UID { // "n:*" includes the last message even when it is older
					kept = append(kept, u)
				}
			}
			uids = kept
		} else {
			// The folder was renumbered: take what arrived since the last
			// poll by date instead.
			since := time.Unix(pos.Since, 0).UTC()
			if uids, err = s.search(&imap.SearchCriteria{Since: since.Add(-24 * time.Hour)}); err != nil {
				return err
			}
		}
		if len(uids) > maxPerPoll {
			uids = uids[:maxPerPoll]
		}
		msgs, err := s.fetchMessages(box, d.UIDValidity, uids, opt.IncludeBody, opt.MaxBodyChars)
		if err != nil {
			return err
		}
		next = cursor{UV: d.UIDValidity, UID: pos.UID, Since: now.Unix()}
		if d.UIDValidity != pos.UV {
			next.UID = 0
		}
		for _, m := range msgs {
			if d.UIDValidity != pos.UV && !m.at.After(time.Unix(pos.Since, 0)) {
				continue
			}
			out = append(out, m.toPacket(folder))
			if uint32(m.uid) > next.UID {
				next.UID = uint32(m.uid)
			}
		}
		if d.UIDValidity != pos.UV && next.UID == 0 {
			last, err := s.lastUID(d)
			if err != nil {
				return err
			}
			next.UID = uint32(last)
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return out, encodeCursor(next), nil
}

// lastUID is the highest UID in the selected folder (UIDNEXT-1 when the
// server reports it).
func (s *session) lastUID(d *imap.SelectData) (imap.UID, error) {
	if d.UIDNext > 0 {
		return d.UIDNext - 1, nil
	}
	if d.NumMessages == 0 {
		return 0, nil
	}
	msgs, err := s.ic.Fetch(imap.SeqSetNum(d.NumMessages), &imap.FetchOptions{UID: true}).Collect()
	if err != nil || len(msgs) == 0 {
		return 0, s.wrap("fetch last UID", err)
	}
	return msgs[0].UID, nil
}

// Recent returns the newest messages in the folder, newest first. The
// folder is opened read-only and bodies are fetched with BODY.PEEK, so
// nothing is marked read and no cursor moves.
func (c *Client) Recent(ctx context.Context, opt mail.RecentOptions) ([]packet.EmailReceived, error) {
	folder := folderOr(opt.Folder)
	limit := opt.Limit
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	var out []packet.EmailReceived
	err := c.session(ctx, func(s *session) error {
		box, err := s.resolve(folder, false)
		if err != nil {
			return err
		}
		d, err := s.selectBox(box, false)
		if err != nil {
			return err
		}
		if d.NumMessages == 0 {
			return nil
		}
		from := uint32(1)
		if d.NumMessages > uint32(limit) {
			from = d.NumMessages - uint32(limit) + 1
		}
		var seq imap.SeqSet
		seq.AddRange(from, d.NumMessages)
		got, err := s.ic.Fetch(seq, &imap.FetchOptions{UID: true}).Collect()
		if err != nil {
			return s.wrap("fetch", err)
		}
		uids := make([]imap.UID, 0, len(got))
		for _, m := range got {
			uids = append(uids, m.UID)
		}
		msgs, err := s.fetchMessages(box, d.UIDValidity, uids, opt.IncludeBody, opt.MaxBodyChars)
		if err != nil {
			return err
		}
		sort.SliceStable(msgs, func(i, j int) bool {
			if msgs[i].at.Equal(msgs[j].at) {
				return msgs[i].uid > msgs[j].uid
			}
			return msgs[i].at.After(msgs[j].at)
		})
		for _, m := range msgs {
			if len(out) == limit {
				break
			}
			out = append(out, m.toPacket(folder))
		}
		return nil
	})
	return out, err
}

// List returns the folder's emails received in [After, Before), oldest
// first unless NewestFirst, leaving out those that carry any of
// ExcludeLabels as a keyword (a server without keywords keeps labels as
// folder copies, which this can't see). The folder is opened read-only and
// bodies are fetched with BODY.PEEK. IMAP searches by day, so the exact
// bounds are checked on each message.
func (c *Client) List(ctx context.Context, opt mail.ListOptions) ([]packet.EmailReceived, bool, error) {
	folder := folderOr(opt.Folder)
	limit := opt.Limit
	if limit <= 0 || limit > mail.MaxList {
		limit = mail.MaxList
	}
	crit := &imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagDeleted}}
	if !opt.After.IsZero() {
		crit.Since = opt.After.UTC().Add(-24 * time.Hour)
	}
	if !opt.Before.IsZero() {
		crit.Before = opt.Before.UTC().Add(24 * time.Hour)
	}
	for _, l := range opt.ExcludeLabels {
		if strings.TrimSpace(l) != "" {
			crit.NotFlag = append(crit.NotFlag, keyword(l))
		}
	}
	var out []packet.EmailReceived
	more := false
	err := c.session(ctx, func(s *session) error {
		box, err := s.resolve(folder, false)
		if err != nil {
			return err
		}
		d, err := s.selectBox(box, false)
		if err != nil {
			return err
		}
		if d.NumMessages == 0 {
			return nil
		}
		uids, err := s.search(crit)
		if err != nil {
			return err
		}
		sort.Slice(uids, func(i, j int) bool { return (uids[i] < uids[j]) != opt.NewestFirst })
		for start := 0; start < len(uids); start += mail.MaxList {
			chunk := uids[start:min(start+mail.MaxList, len(uids))]
			msgs, err := s.fetchMessages(box, d.UIDValidity, chunk, opt.IncludeBody, opt.MaxBodyChars)
			if err != nil {
				return err
			}
			sort.SliceStable(msgs, func(i, j int) bool {
				if msgs[i].at.Equal(msgs[j].at) {
					return (msgs[i].uid < msgs[j].uid) != opt.NewestFirst
				}
				return msgs[i].at.Before(msgs[j].at) != opt.NewestFirst
			})
			for _, m := range msgs {
				if (!opt.After.IsZero() && m.at.Before(opt.After)) || (!opt.Before.IsZero() && !m.at.Before(opt.Before)) {
					continue
				}
				if len(out) == limit {
					more = true
					return nil
				}
				out = append(out, m.toPacket(folder))
			}
		}
		return nil
	})
	return out, more, err
}

var _ mail.Lister = (*Client)(nil)

// fetched is one message read from the server.
type fetched struct {
	ref     ref
	uid     imap.UID
	at      time.Time
	flags   []imap.Flag
	attach  bool
	parsed  parsedMessage
	include bool
	max     int
	owner   string
}

func (m fetched) toPacket(folder string) packet.EmailReceived {
	p := m.parsed
	e := packet.EmailReceived{
		MessageID:         m.ref.String(),
		ThreadID:          p.threadRoot(),
		InternetMessageID: angle(p.messageID),
		From:              p.from,
		To:                p.to,
		Cc:                p.cc,
		ReplyTo:           p.replyTo,
		Subject:           p.subject,
		ReceivedAt:        m.at.UTC(),
		HasAttachments:    m.attach,
		Importance:        p.importance,
		Folder:            folder,
	}
	for _, f := range m.flags {
		switch {
		case f == imap.FlagSeen:
			e.IsRead = true
		case !strings.HasPrefix(string(f), `\`):
			e.Labels = append(e.Labels, string(f))
		}
	}
	if m.include {
		e.BodyText = cut(p.text, m.max)
		e.Snippet = cut(strings.Join(strings.Fields(p.text), " "), 200)
	}
	return e
}

func angle(id string) string {
	if id == "" {
		return ""
	}
	return "<" + trimID(id) + ">"
}

// fetchMessages reads messages by UID, in UID order: header, flags and
// structure first, then (with includeBody) only the text part, so
// attachments are never downloaded. Every body read is BODY.PEEK, which
// never sets \Seen.
func (s *session) fetchMessages(box string, uv uint32, uids []imap.UID, includeBody bool, maxBody int) ([]fetched, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	header := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, Peek: true}
	got, err := s.ic.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{
		UID: true, Flags: true, InternalDate: true, Envelope: true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		BodySection:   []*imap.FetchItemBodySection{header},
	}).Collect()
	if err != nil {
		return nil, s.wrap("fetch", err)
	}
	sort.Slice(got, func(i, j int) bool { return got[i].UID < got[j].UID })
	out := make([]fetched, 0, len(got))
	for _, m := range got {
		p := parseMessage(m.FindBodySection(header), false)
		if p.messageID == "" && m.Envelope != nil {
			p.messageID = trimID(m.Envelope.MessageID)
		}
		if p.subject == "" && m.Envelope != nil {
			p.subject = m.Envelope.Subject
		}
		at := m.InternalDate
		if at.IsZero() {
			at = p.date
		}
		f := fetched{
			ref: ref{F: box, V: uv, U: uint32(m.UID), M: p.messageID}, uid: m.UID, at: at, flags: m.Flags,
			attach: hasAttachments(m.BodyStructure), parsed: p, include: includeBody, max: maxBody, owner: s.c.acct.Address,
		}
		if includeBody {
			if f.parsed.text, err = s.textOf(m.UID, m.BodyStructure); err != nil {
				return nil, err
			}
		}
		out = append(out, f)
	}
	return out, nil
}

// textOf reads the message's text: its first text/plain part, else its
// first text/html part turned into text. Parts over maxFetch are skipped.
func (s *session) textOf(uid imap.UID, bs imap.BodyStructure) (string, error) {
	var plain, htmlPart *imap.BodyStructureSinglePart
	var plainPath, htmlPath []int
	if bs == nil {
		return "", nil
	}
	bs.Walk(func(path []int, part imap.BodyStructure) bool {
		sp, ok := part.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		if d := sp.Disposition(); d != nil && strings.EqualFold(d.Value, "attachment") {
			return true
		}
		if !strings.EqualFold(sp.Type, "text") || sp.Size > maxFetch {
			return true
		}
		switch strings.ToLower(sp.Subtype) {
		case "plain":
			if plain == nil {
				plain, plainPath = sp, append([]int(nil), path...)
			}
		case "html":
			if htmlPart == nil {
				htmlPart, htmlPath = sp, append([]int(nil), path...)
			}
		}
		return true
	})
	part, path := plain, plainPath
	if part == nil {
		part, path = htmlPart, htmlPath
	}
	if part == nil {
		return "", nil
	}
	// A single-part message's body is section 1 in BODYSTRUCTURE terms but
	// BODY[TEXT] on the wire.
	sec := &imap.FetchItemBodySection{Peek: true, Part: path}
	if _, single := bs.(*imap.BodyStructureSinglePart); single {
		sec = &imap.FetchItemBodySection{Peek: true, Specifier: imap.PartSpecifierText}
	}
	got, err := s.ic.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{sec}}).Collect()
	if err != nil {
		return "", s.wrap("fetch text", err)
	}
	if len(got) == 0 {
		return "", nil
	}
	text := decodePart(got[0].FindBodySection(sec), part.Encoding, part.Params["charset"])
	if strings.EqualFold(part.Subtype, "html") {
		text = htmlToText(text)
	}
	return strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n")), nil
}

func bodyBytes(m *imapclient.FetchMessageBuffer) []byte {
	for _, b := range m.BodySection {
		return b.Bytes
	}
	return nil
}

func hasAttachments(bs imap.BodyStructure) bool {
	if bs == nil {
		return false
	}
	found := false
	bs.Walk(func(_ []int, part imap.BodyStructure) bool {
		if sp, ok := part.(*imap.BodyStructureSinglePart); ok {
			d := sp.Disposition()
			if (d != nil && strings.EqualFold(d.Value, "attachment")) || (sp.Filename() != "" && !strings.EqualFold(sp.Type, "text")) {
				found = true
			}
		}
		return !found
	})
	return found
}

// Thread returns the message's conversation, oldest first. IMAP has no
// conversation id every server supports, so the thread is rebuilt from the
// References and In-Reply-To headers, searched in the message's folder, the
// Sent folder and the Inbox: an email the owner sent is in Sent, and the
// answers to it arrive in the Inbox.
func (c *Client) Thread(ctx context.Context, messageID string, opt mail.ThreadOptions) (packet.MailThread, error) {
	r, err := parseRef(messageID)
	if err != nil {
		return packet.MailThread{}, err
	}
	var t packet.MailThread
	err = c.session(ctx, func(s *session) error {
		loc, err := s.locate(r, false)
		if err != nil {
			return err
		}
		msgs, err := s.fetchMessages(loc.folder, loc.v, []imap.UID{loc.uid}, false, 0)
		if err != nil || len(msgs) == 0 {
			return errors.Join(err, errNotFound)
		}
		root := msgs[0].parsed.threadRoot()
		t.ThreadID = root
		folders := []string{loc.folder}
		if sent, err := s.resolve("sent", false); err == nil && sent != loc.folder {
			folders = append(folders, sent)
		}
		if !slices.Contains(folders, "INBOX") {
			folders = append(folders, "INBOX")
		}
		seen := map[string]bool{}
		var all []fetched
		for _, f := range folders {
			d, err := s.selectBox(f, false)
			if err != nil {
				continue
			}
			uids, err := s.search(&imap.SearchCriteria{
				Or:      [][2]imap.SearchCriteria{{{Header: []imap.SearchCriteriaHeaderField{{Key: "References", Value: root}}}, {Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: root}}}}},
				NotFlag: []imap.Flag{imap.FlagDeleted},
			})
			if err != nil {
				return err
			}
			if f == loc.folder && !containsUID(uids, loc.uid) {
				uids = append(uids, loc.uid)
			}
			got, err := s.fetchMessages(f, d.UIDValidity, uids, true, opt.MaxBodyChars)
			if err != nil {
				return err
			}
			for _, m := range got {
				if m.parsed.threadRoot() != root && trimID(m.parsed.messageID) != root {
					continue // a References substring match from another thread
				}
				k := m.parsed.messageID
				if k == "" {
					k = m.ref.String()
				}
				if !seen[k] {
					seen[k] = true
					all = append(all, m)
				}
			}
		}
		when := func(m fetched) time.Time {
			if !m.parsed.date.IsZero() {
				return m.parsed.date
			}
			return m.at
		}
		sort.SliceStable(all, func(i, j int) bool { return when(all[i]).Before(when(all[j])) })
		if opt.MaxMessages > 0 && len(all) > opt.MaxMessages {
			all = all[len(all)-opt.MaxMessages:]
		}
		t.Messages = make([]packet.ThreadMessage, 0, len(all))
		for _, m := range all {
			t.Messages = append(t.Messages, packet.ThreadMessage{
				MessageID: m.ref.String(), From: m.parsed.from, To: m.parsed.to, Cc: m.parsed.cc,
				SentAt: when(m).UTC(), BodyText: cut(m.parsed.text, opt.MaxBodyChars),
				FromOwner: strings.EqualFold(m.parsed.from.Address, c.acct.Address),
			})
		}
		return nil
	})
	return t, err
}

func containsUID(us []imap.UID, u imap.UID) bool {
	for _, x := range us {
		if x == u {
			return true
		}
	}
	return false
}

// keyword turns a label into an IMAP keyword: an atom, so characters IMAP
// doesn't allow become "_".
func keyword(label string) imap.Flag {
	var b strings.Builder
	for _, r := range label {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune("-_.:/+&$", r):
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return imap.Flag(b.String())
}

// Label sets an IMAP keyword on the message, which Thunderbird, Apple Mail
// and most webmails show as a tag. On a server that doesn't allow keywords
// in the folder, the message is copied into a folder named after the label
// instead (what Gmail does with labels over IMAP).
func (c *Client) Label(ctx context.Context, req packet.MailChangeRequested, createIfMissing bool) (packet.MailChanged, error) {
	if strings.TrimSpace(req.Label) == "" {
		return packet.MailChanged{}, &Error{Op: "label", Err: errors.New("label is empty")}
	}
	r, err := parseRef(req.MessageID)
	if err != nil {
		return packet.MailChanged{}, err
	}
	change := "labelled"
	err = c.session(ctx, func(s *session) error {
		loc, err := s.locate(r, true)
		if err != nil {
			return err
		}
		d, err := s.selectBox(loc.folder, true)
		if err != nil {
			return err
		}
		kw := keyword(req.Label)
		if allowsKeyword(d.PermanentFlags, kw) {
			got, err := s.ic.Fetch(imap.UIDSetNum(loc.uid), &imap.FetchOptions{UID: true, Flags: true}).Collect()
			if err != nil {
				return s.wrap("fetch flags", err)
			}
			for _, m := range got {
				for _, f := range m.Flags {
					if strings.EqualFold(string(f), string(kw)) {
						change = "unchanged"
						return nil
					}
				}
			}
			return s.wrap("store keyword", s.ic.Store(imap.UIDSetNum(loc.uid), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{kw}}, nil).Close())
		}
		dest, err := s.resolve(req.Label, createIfMissing)
		if err != nil {
			return err
		}
		if r.M != "" {
			if uid, _, err := s.findByMessageID(dest, r.M, false); err != nil {
				return err
			} else if uid != 0 {
				change = "unchanged"
				return nil
			}
		}
		if _, err := s.selectBox(loc.folder, true); err != nil {
			return err
		}
		_, err = s.ic.Copy(imap.UIDSetNum(loc.uid), dest).Wait()
		return s.wrap("copy to label folder", err)
	})
	if err != nil {
		return packet.MailChanged{}, err
	}
	return packet.MailChanged{MessageID: req.MessageID, Change: change, Label: req.Label}, nil
}

func allowsKeyword(perm []imap.Flag, kw imap.Flag) bool {
	for _, f := range perm {
		if f == imap.FlagWildcard || strings.EqualFold(string(f), string(kw)) {
			return true
		}
	}
	return false
}

// Move moves the message to the folder, with MOVE or, on servers without
// it, COPY + delete. A retry with the id from before the move finds the
// message in the destination and changes nothing.
func (c *Client) Move(ctx context.Context, req packet.MailChangeRequested, createIfMissing bool) (packet.MailChanged, error) {
	if strings.TrimSpace(req.Folder) == "" {
		return packet.MailChanged{}, &Error{Op: "move", Err: errors.New("folder is empty")}
	}
	r, err := parseRef(req.MessageID)
	if err != nil {
		return packet.MailChanged{}, err
	}
	change := "moved"
	err = c.session(ctx, func(s *session) error {
		dest, err := s.resolve(req.Folder, createIfMissing)
		if err != nil {
			return err
		}
		loc, err := s.locate(r, true)
		if err != nil {
			return err
		}
		if loc.folder == dest {
			change = "unchanged"
			return nil
		}
		if _, err := s.selectBox(loc.folder, true); err != nil {
			return err
		}
		_, err = s.ic.Move(imap.UIDSetNum(loc.uid), dest).Wait()
		return s.wrap("move", err)
	})
	if err != nil {
		return packet.MailChanged{}, err
	}
	return packet.MailChanged{MessageID: req.MessageID, Change: change, Folder: req.Folder}, nil
}

// stampID is the Message-ID a draft or forward made for an idempotency key
// gets, so a retry finds it instead of making another.
func (c *Client) stampID(kind, key string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + c.acct.Address + "\x00" + key))
	domain := "flowdsl.invalid"
	if i := strings.LastIndexByte(c.acct.Address, '@'); i >= 0 && i < len(c.acct.Address)-1 {
		domain = c.acct.Address[i+1:]
	}
	return "flowdsl." + hex.EncodeToString(sum[:16]) + "@" + domain
}

// Draft saves a draft in the Drafts folder (created if missing): a reply
// in the thread when InReplyTo is set, otherwise a new message. Unlike
// Outlook, the reply does not quote the original. It never sends.
func (c *Client) Draft(ctx context.Context, req packet.DraftRequested) (packet.DraftSaved, error) {
	if req.IdempotencyKey == "" {
		return packet.DraftSaved{}, &Error{Op: "draft", Err: errors.New("idempotencyKey is required")}
	}
	id := c.stampID("draft", req.IdempotencyKey)
	var out packet.DraftSaved
	err := c.session(ctx, func(s *session) error {
		drafts, err := s.resolve("drafts", true)
		if err != nil {
			return err
		}
		if uid, v, err := s.findByMessageID(drafts, id, false); err != nil {
			return err
		} else if uid != 0 {
			out = packet.DraftSaved{DraftID: ref{F: drafts, V: v, U: uint32(uid), M: id}.String(), ThreadID: id}
			// The thread id of a reply comes from the original; read it back.
			if msgs, err := s.fetchMessages(drafts, v, []imap.UID{uid}, false, 0); err == nil && len(msgs) == 1 {
				out.ThreadID = msgs[0].parsed.threadRoot()
			}
			return nil
		}
		var orig *parsedMessage
		if req.InReplyTo != "" {
			r, err := parseRef(req.InReplyTo)
			if err != nil {
				return err
			}
			loc, err := s.locate(r, false)
			if err != nil {
				return err
			}
			msgs, err := s.fetchMessages(loc.folder, loc.v, []imap.UID{loc.uid}, false, 0)
			if err != nil || len(msgs) == 0 {
				return errors.Join(err, errNotFound)
			}
			orig = &msgs[0].parsed
			if len(req.To) == 0 {
				if req.To, err = mail.ReplyRecipients(orig.from, orig.replyTo); err != nil {
					return &Error{Op: "draft", Err: err}
				}
			}
			if req.Subject == "" {
				req.Subject = mail.ReplySubject(orig.subject)
			}
		}
		raw, thread, err := buildDraft(c.acct.Address, id, c.now(), req, orig)
		if err != nil {
			return err
		}
		uid, v, err := s.appendMessage(drafts, raw, []imap.Flag{imap.FlagDraft, imap.FlagSeen}, id)
		if err != nil {
			return err
		}
		out = packet.DraftSaved{DraftID: ref{F: drafts, V: v, U: uint32(uid), M: id}.String(), ThreadID: thread}
		return nil
	})
	return out, err
}

// appendMessage stores a message and returns its UID: from APPENDUID when
// the server has UIDPLUS, else by searching for its Message-ID.
func (s *session) appendMessage(box string, raw []byte, flags []imap.Flag, msgID string) (imap.UID, uint32, error) {
	cmd := s.ic.Append(box, int64(len(raw)), &imap.AppendOptions{Flags: flags, Time: s.c.now()})
	if _, err := cmd.Write(raw); err != nil {
		cmd.Close()
		return 0, 0, s.wrap("append", err)
	}
	if err := cmd.Close(); err != nil {
		return 0, 0, s.wrap("append", err)
	}
	data, err := cmd.Wait()
	if err != nil {
		return 0, 0, s.wrap("append", err)
	}
	s.selected, s.data = "", nil // counts changed
	if data != nil && data.UID != 0 {
		return data.UID, data.UIDValidity, nil
	}
	uid, v, err := s.findByMessageID(box, msgID, false)
	if err == nil && uid == 0 {
		err = &Error{Op: "append", Err: errors.New("the saved message can't be found")}
	}
	return uid, v, err
}

func approved(a packet.Approval) bool { return a.By != "" && !a.At.IsZero() }

// Send sends a saved draft over SMTP, refusing without an approval. It
// copies the message to Sent (unless the server already did) and removes
// the draft. A retry that finds the message in Sent reports that send
// instead of sending again.
//
// One window remains that Graph and Gmail don't have: if the process dies
// after the SMTP server accepted the message and before the copy reaches
// Sent, a retry sends it again.
func (c *Client) Send(ctx context.Context, req packet.DraftApproved) (packet.MailSent, error) {
	if !approved(req.Approval) {
		return packet.MailSent{}, connect.ErrNotApproved
	}
	if c.smtp.host == "" {
		return packet.MailSent{}, ErrNoSMTP
	}
	r, err := parseRef(req.DraftID)
	if err != nil {
		return packet.MailSent{}, err
	}
	var out packet.MailSent
	err = c.session(ctx, func(s *session) error {
		sent, err := s.resolve("sent", true)
		if err != nil {
			return err
		}
		if r.M != "" {
			if uid, _, err := s.findByMessageID(sent, r.M, false); err != nil {
				return err
			} else if uid != 0 {
				out = packet.MailSent{MessageID: req.DraftID, SentAt: s.internalDate(uid)}
				return s.deleteDraft(r)
			}
		}
		d, err := s.selectBox(r.F, true)
		if err != nil {
			return err
		}
		uid := imap.UID(0)
		if d.UIDValidity == r.V {
			if us, err := s.search(&imap.SearchCriteria{UID: []imap.UIDSet{imap.UIDSetNum(imap.UID(r.U))}, NotFlag: []imap.Flag{imap.FlagDeleted}}); err != nil {
				return err
			} else if len(us) == 1 {
				uid = us[0]
			}
		}
		if uid == 0 && r.M != "" {
			if uid, _, err = s.findByMessageID(r.F, r.M, true); err != nil {
				return err
			}
		}
		if uid == 0 {
			return &Error{Op: "send", Err: errors.New("the draft is gone and was not sent from here")}
		}
		raw, err := s.fullMessage(uid)
		if err != nil {
			return err
		}
		from, rcpts, wire, err := envelopeOf(raw, c.acct.Address)
		if err != nil {
			return err
		}
		if err := c.sendMail(ctx, from, rcpts, wire); err != nil {
			return err
		}
		out = packet.MailSent{MessageID: req.DraftID, SentAt: c.now()}
		if err := s.keepSent(sent, raw, r.M); err != nil {
			return err
		}
		return s.deleteDraft(r)
	})
	return out, err
}

func (s *session) internalDate(uid imap.UID) time.Time {
	got, err := s.ic.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, InternalDate: true}).Collect()
	if err != nil || len(got) == 0 || got[0].InternalDate.IsZero() {
		return s.c.now()
	}
	return got[0].InternalDate.UTC()
}

func (s *session) fullMessage(uid imap.UID) ([]byte, error) {
	sec := &imap.FetchItemBodySection{Peek: true}
	got, err := s.ic.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{sec}}).Collect()
	if err != nil {
		return nil, s.wrap("fetch message", err)
	}
	if len(got) == 0 || len(bodyBytes(got[0])) == 0 {
		return nil, errNotFound
	}
	return bodyBytes(got[0]), nil
}

// keepSent copies the sent message to Sent unless the server's SMTP
// already put it there (Gmail, iCloud and others do).
func (s *session) keepSent(sent string, raw []byte, msgID string) error {
	if msgID != "" {
		if uid, _, err := s.findByMessageID(sent, msgID, false); err == nil && uid != 0 {
			return nil
		}
	}
	_, _, err := s.appendMessage(sent, raw, []imap.Flag{imap.FlagSeen}, msgID)
	return err
}

// deleteDraft removes the draft after its send. Failing to remove it is
// not an error: the send happened, and a retry finds the message in Sent.
//
// It removes every copy in the draft's folder that carries the draft's
// Message-ID, and the UID the draft was saved at if it is still there. A
// mail client that saves an edit appends it as a new message with the same
// Message-ID (Roundcube, Thunderbird), so the saved UID may be gone and the
// sent copy may sit at another UID.
func (s *session) deleteDraft(r ref) error {
	d, err := s.selectBox(r.F, true)
	if err != nil {
		return nil
	}
	var uids []imap.UID
	if d.UIDValidity == r.V {
		uids = append(uids, imap.UID(r.U))
	}
	if r.M != "" {
		if more, err := s.withMessageID(r.M); err == nil {
			uids = append(uids, more...)
		}
	}
	if len(uids) == 0 {
		return nil
	}
	set := imap.UIDSetNum(uids...)
	if err := s.ic.Store(set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		return nil
	}
	if s.ic.Caps().Has(imap.CapUIDPlus) {
		_ = s.ic.UIDExpunge(set).Close()
	}
	// Without UIDPLUS the draft stays marked \Deleted rather than expunging
	// other messages someone else marked.
	return nil
}

// Forward forwards a message with the original attached as a message/rfc822
// part (so its attachments and formatting go along), refusing without an
// approval. The forward carries a Message-ID made from the idempotency key:
// a retry that finds it in Sent does not forward again. The same window as
// Send applies between the SMTP send and the copy to Sent.
func (c *Client) Forward(ctx context.Context, req packet.ForwardApproved) (packet.MailSent, error) {
	if !approved(req.Approval) {
		return packet.MailSent{}, connect.ErrNotApproved
	}
	if req.IdempotencyKey == "" {
		return packet.MailSent{}, &Error{Op: "forward", Err: errors.New("idempotencyKey is required")}
	}
	if len(req.To) == 0 {
		return packet.MailSent{}, &Error{Op: "forward", Err: errors.New("forward has no recipients")}
	}
	if c.smtp.host == "" {
		return packet.MailSent{}, ErrNoSMTP
	}
	r, err := parseRef(req.MessageID)
	if err != nil {
		return packet.MailSent{}, err
	}
	id := c.stampID("forward", req.IdempotencyKey)
	var out packet.MailSent
	err = c.session(ctx, func(s *session) error {
		sent, err := s.resolve("sent", true)
		if err != nil {
			return err
		}
		if uid, v, err := s.findByMessageID(sent, id, false); err != nil {
			return err
		} else if uid != 0 {
			out = packet.MailSent{MessageID: ref{F: sent, V: v, U: uint32(uid), M: id}.String(), SentAt: s.internalDate(uid)}
			return nil
		}
		loc, err := s.locate(r, false)
		if err != nil {
			return err
		}
		if _, err := s.selectBox(loc.folder, false); err != nil {
			return err
		}
		orig, err := s.fullMessage(loc.uid)
		if err != nil {
			return err
		}
		raw, err := buildForward(c.acct.Address, id, c.now(), req, orig)
		if err != nil {
			return err
		}
		var rcpts []string
		for _, a := range req.To {
			rcpts = append(rcpts, a.Address)
		}
		if err := c.sendMail(ctx, c.acct.Address, rcpts, raw); err != nil {
			return err
		}
		out = packet.MailSent{MessageID: ref{F: sent, M: id, U: 1}.String(), SentAt: c.now()}
		if err := s.keepSent(sent, raw, id); err != nil {
			return err
		}
		if uid, v, err := s.findByMessageID(sent, id, false); err == nil && uid != 0 {
			out.MessageID = ref{F: sent, V: v, U: uint32(uid), M: id}.String()
		}
		return nil
	})
	return out, err
}

func cut(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
