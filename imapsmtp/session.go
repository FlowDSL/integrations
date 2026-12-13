package imapsmtp

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// session is one logged-in IMAP connection.
type session struct {
	c        *Client
	ic       *imapclient.Client
	boxes    []*imap.ListData
	selected string
	readOnly bool
	data     *imap.SelectData
}

func (s *session) wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	var ie *imap.Error
	if errors.As(err, &ie) {
		return &Error{Op: op, Err: err}
	}
	return fmt.Errorf("imapsmtp: %s: %w", op, err)
}

// selectBox selects a mailbox, read-only (EXAMINE) unless write is set, so
// reading never changes \Recent or other state.
func (s *session) selectBox(name string, write bool) (*imap.SelectData, error) {
	if s.selected == name && (s.readOnly == !write || !s.readOnly) && s.data != nil {
		return s.data, nil
	}
	d, err := s.ic.Select(name, &imap.SelectOptions{ReadOnly: !write}).Wait()
	if err != nil {
		return nil, s.wrap("select "+name, err)
	}
	s.selected, s.readOnly, s.data = name, !write, d
	return d, nil
}

func (s *session) list() ([]*imap.ListData, error) {
	if s.boxes != nil {
		return s.boxes, nil
	}
	opt := &imap.ListOptions{}
	if s.ic.Caps().Has(imap.CapSpecialUse) {
		opt.ReturnSpecialUse = true
	}
	boxes, err := s.ic.List("", "*", opt).Collect()
	if err != nil {
		return nil, s.wrap("list folders", err)
	}
	s.boxes = boxes
	return boxes, nil
}

// special folders: the names people type, their RFC 6154 attribute and
// the names servers commonly use when they don't advertise the attribute.
var special = map[string]struct {
	attr  imap.MailboxAttr
	names []string
}{
	"drafts":  {imap.MailboxAttrDrafts, []string{"Drafts", "Draft"}},
	"sent":    {imap.MailboxAttrSent, []string{"Sent", "Sent Items", "Sent Messages", "Sent Mail"}},
	"archive": {imap.MailboxAttrArchive, []string{"Archive", "Archives"}},
	"trash":   {imap.MailboxAttrTrash, []string{"Trash", "Deleted Items", "Deleted Messages", "Deleted"}},
	"junk":    {imap.MailboxAttrJunk, []string{"Junk", "Spam", "Junk Email", "Junk E-mail", "Bulk Mail"}},
}

var specialAlias = map[string]string{
	"draft": "drafts", "drafts": "drafts",
	"sent": "sent", "sent items": "sent", "sentitems": "sent", "sent messages": "sent", "sent mail": "sent",
	"archive": "archive", "archives": "archive",
	"trash": "trash", "deleted": "trash", "deleted items": "trash", "deleteditems": "trash",
	"junk": "junk", "spam": "junk", "junk email": "junk", "junkemail": "junk",
}

// resolve finds the mailbox for a folder name people type: INBOX, a
// special-use folder, or a folder of that name (also under an "INBOX."
// personal namespace). With create it makes a missing one.
func (s *session) resolve(name string, create bool) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.EqualFold(name, "inbox") {
		return "INBOX", nil
	}
	boxes, err := s.list()
	if err != nil {
		return "", err
	}
	usable := func(b *imap.ListData) bool {
		for _, a := range b.Attrs {
			if a == imap.MailboxAttrNoSelect || a == imap.MailboxAttrNonExistent {
				return false
			}
		}
		return true
	}
	byName := func(n string) string {
		for _, b := range boxes {
			if !usable(b) {
				continue
			}
			if strings.EqualFold(b.Mailbox, n) {
				return b.Mailbox
			}
			if b.Delim != 0 && strings.EqualFold(b.Mailbox, "INBOX"+string(b.Delim)+n) {
				return b.Mailbox
			}
		}
		return ""
	}
	if found := byName(name); found != "" {
		return found, nil
	}
	kind, isSpecial := specialAlias[strings.ToLower(name)]
	if isSpecial {
		sp := special[kind]
		for _, b := range boxes {
			for _, a := range b.Attrs {
				if a == sp.attr && usable(b) {
					return b.Mailbox, nil
				}
			}
		}
		for _, n := range sp.names {
			if found := byName(n); found != "" {
				return found, nil
			}
		}
		name = sp.names[0]
	}
	if !create {
		return "", &Error{Op: "find folder", Err: fmt.Errorf("no folder named %q", name)}
	}
	full := name
	if prefix := personalPrefix(boxes); prefix != "" {
		full = prefix + name
	}
	if err := s.ic.Create(full, nil).Wait(); err != nil {
		var ie *imap.Error
		// Someone made it between our LIST and CREATE.
		if !(errors.As(err, &ie) && ie.Code == imap.ResponseCodeAlreadyExists) {
			return "", s.wrap("create folder", err)
		}
	}
	s.boxes = nil
	return full, nil
}

// personalPrefix is "INBOX." on servers (Courier, some Dovecot setups)
// where every folder lives under INBOX.
func personalPrefix(boxes []*imap.ListData) string {
	var under, other int
	var delim rune
	for _, b := range boxes {
		if strings.EqualFold(b.Mailbox, "INBOX") {
			continue
		}
		if b.Delim != 0 && strings.HasPrefix(strings.ToUpper(b.Mailbox), "INBOX"+string(b.Delim)) {
			under++
			delim = b.Delim
		} else {
			other++
		}
	}
	if under > 0 && other == 0 {
		return "INBOX" + string(delim)
	}
	return ""
}

// ref is a message id: where the message was (folder, UIDVALIDITY, UID)
// and its Message-ID header, to find it again after it moved.
type ref struct {
	F string `json:"f"`
	V uint32 `json:"v"`
	U uint32 `json:"u"`
	M string `json:"m,omitempty"`
}

func (r ref) String() string {
	b, _ := json.Marshal(r)
	return base64.RawURLEncoding.EncodeToString(b)
}

func parseRef(s string) (ref, error) {
	var r ref
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	if err != nil || r.F == "" || r.U == 0 {
		return ref{}, &Error{Op: "message id", Err: errors.New("not a message id from this provider")}
	}
	return r, nil
}

// located is where a message is now.
type located struct {
	folder string
	uid    imap.UID
	v      uint32
}

// locate finds a message: by UID where it was, else by its Message-ID in
// that folder, else in every other folder (it was moved).
func (s *session) locate(r ref, write bool) (located, error) {
	d, err := s.selectBox(r.F, write)
	if err == nil && d.UIDValidity == r.V {
		uids, err := s.search(&imap.SearchCriteria{UID: []imap.UIDSet{imap.UIDSetNum(imap.UID(r.U))}, NotFlag: []imap.Flag{imap.FlagDeleted}})
		if err != nil {
			return located{}, err
		}
		if len(uids) == 1 {
			return located{folder: r.F, uid: uids[0], v: d.UIDValidity}, nil
		}
	}
	if r.M == "" {
		return located{}, errNotFound
	}
	folders := []string{r.F}
	boxes, err := s.list()
	if err != nil {
		return located{}, err
	}
	for _, b := range boxes {
		if b.Mailbox != r.F && selectable(b) {
			folders = append(folders, b.Mailbox)
		}
	}
	for _, f := range folders {
		uid, v, err := s.findByMessageID(f, r.M, write)
		if err != nil {
			continue // a folder we can't open isn't where it went
		}
		if uid != 0 {
			return located{folder: f, uid: uid, v: v}, nil
		}
	}
	return located{}, errNotFound
}

var errNotFound = &Error{Op: "find message", Err: errors.New("no such message")}

func selectable(b *imap.ListData) bool {
	for _, a := range b.Attrs {
		if a == imap.MailboxAttrNoSelect || a == imap.MailboxAttrNonExistent {
			return false
		}
	}
	return true
}

// findByMessageID returns the UID of the message with that Message-ID in the
// folder, or 0.
func (s *session) findByMessageID(folder, msgID string, write bool) (imap.UID, uint32, error) {
	d, err := s.selectBox(folder, write)
	if err != nil {
		return 0, 0, err
	}
	uids, err := s.withMessageID(msgID)
	if err != nil || len(uids) == 0 {
		return 0, d.UIDValidity, err
	}
	return uids[0], d.UIDValidity, nil
}

// withMessageID lists the UIDs in the selected folder, not marked
// \Deleted, whose Message-ID is exactly msgID.
func (s *session) withMessageID(msgID string) ([]imap.UID, error) {
	uids, err := s.search(&imap.SearchCriteria{
		Header:  []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: msgID}},
		NotFlag: []imap.Flag{imap.FlagDeleted},
	})
	if err != nil || len(uids) == 0 {
		return nil, err
	}
	// SEARCH HEADER matches substrings: confirm the exact id.
	msgs, err := s.ic.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{UID: true, Envelope: true}).Collect()
	if err != nil {
		return nil, s.wrap("fetch", err)
	}
	var out []imap.UID
	for _, m := range msgs {
		if m.Envelope != nil && trimID(m.Envelope.MessageID) == trimID(msgID) {
			out = append(out, m.UID)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

func (s *session) search(c *imap.SearchCriteria) ([]imap.UID, error) {
	data, err := s.ic.UIDSearch(c, nil).Wait()
	if err != nil {
		return nil, s.wrap("search", err)
	}
	uids := data.AllUIDs()
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	return uids, nil
}

func trimID(id string) string { return strings.Trim(strings.TrimSpace(id), "<>") }
