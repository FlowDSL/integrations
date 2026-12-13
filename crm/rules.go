package crm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/mail"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/flowdsl/integrations/packet"
)

// ---- Reads ----

// FindContact is flowdsl/crm-contact-find.
func FindContact(ctx context.Context, c CRM, req packet.ContactLookupRequested) (packet.ContactLookup, error) {
	email, err := NormalizeEmail(req.Email)
	if err != nil {
		return packet.ContactLookup{}, err
	}
	out := packet.ContactLookup{Email: email}
	ct, err := c.Contact(ctx, email)
	if err != nil || ct == nil {
		return out, err
	}
	// The CRM matched the email; keep the contact only when its own email
	// is the one asked for, so a provider that matches loosely never hands
	// a flow someone else.
	if !strings.EqualFold(strings.TrimSpace(ct.Out.Email), email) {
		return out, nil
	}
	o := ct.Out
	out.Found, out.Contact = true, &o
	return out, nil
}

// FindCompanies is flowdsl/crm-company-find.
func FindCompanies(ctx context.Context, c CRM, req packet.CompanyLookupRequested, limit int) (packet.CompanyLookup, error) {
	var domain string
	var err error
	switch {
	case req.Domain != "" && req.Email != "":
		return packet.CompanyLookup{}, invalid("give domain or email, not both")
	case req.Domain != "":
		domain, err = NormalizeDomain(req.Domain)
	case req.Email != "":
		var email string
		if email, err = NormalizeEmail(req.Email); err == nil {
			domain = email[strings.LastIndexByte(email, '@')+1:]
		}
	default:
		return packet.CompanyLookup{}, invalid("give domain or email")
	}
	if err != nil {
		return packet.CompanyLookup{}, err
	}
	out := packet.CompanyLookup{Domain: domain, Match: packet.MatchNone, Companies: []packet.CrmCompany{}}
	if PersonalDomain(domain) {
		out.Match = packet.MatchPersonalDomain
		return out, nil
	}
	if limit < 1 || limit > MaxCompanies {
		limit = MaxCompanies
	}
	cs, more, err := c.Companies(ctx, domain, limit)
	if err != nil {
		return packet.CompanyLookup{}, err
	}
	for _, co := range cs {
		if strings.EqualFold(stripWWW(co.Domain), domain) && len(out.Companies) < limit {
			out.Companies = append(out.Companies, co)
		}
	}
	out.Truncated = more
	switch {
	case len(out.Companies) == 1 && !more:
		out.Match = packet.MatchOne
	case len(out.Companies) > 0:
		out.Match = packet.MatchSeveral
	}
	return out, nil
}

// ListOpenDeals is flowdsl/crm-open-deals.
func ListOpenDeals(ctx context.Context, c CRM, req packet.OpenDealsRequested, limit int) (packet.OpenDeals, error) {
	if !ValidID(req.ContactID) {
		return packet.OpenDeals{}, invalid("contactId is not a record id")
	}
	if limit < 1 || limit > MaxDeals {
		limit = MaxDeals
	}
	deals, more, err := c.OpenDeals(ctx, req.ContactID, limit)
	if err != nil {
		return packet.OpenDeals{}, err
	}
	if deals == nil {
		deals = []packet.CrmDeal{}
	}
	if len(deals) > limit {
		deals, more = deals[:limit], true
	}
	return packet.OpenDeals{ContactID: req.ContactID, Deals: deals, Truncated: more}, nil
}

// ---- Writes, each after the owner's OK ----

// Field limits, as in the ContactFields schema.
var fieldMax = map[string]int{
	packet.ContactFirstName: 100, packet.ContactLastName: 100, packet.ContactCompany: 200,
	packet.ContactJobTitle: 200, packet.ContactLifecycleStage: 100, packet.ContactLeadStatus: 100,
}

// SaveContact is flowdsl/crm-contact-save: create the contact, or fill in
// or change the approved fields, comparing with what the owner saw first.
func SaveContact(ctx context.Context, c CRM, req packet.ContactSaveApproved) (packet.ContactSaved, error) {
	email, err := NormalizeEmail(req.Email)
	if err != nil {
		return packet.ContactSaved{}, err
	}
	fields := req.Fields.Map()
	for name, v := range fields {
		v = strings.TrimSpace(v)
		if v == "" {
			return packet.ContactSaved{}, invalid("fields.%s is empty: a save never clears a field", name)
		}
		if len([]rune(v)) > fieldMax[name] {
			return packet.ContactSaved{}, invalid("fields.%s is longer than %d characters", name, fieldMax[name])
		}
		fields[name] = v
	}
	var was map[string]string
	if req.Was != nil {
		was = req.Was.Map()
	}
	out := packet.ContactSaved{Email: email}

	cur, err := c.Contact(ctx, email)
	if err != nil {
		return out, err
	}
	if cur == nil {
		if req.Was != nil {
			// The owner approved a change to a contact that is not there any more.
			return conflict(out, packet.ConflictContactGone, nil), nil
		}
		id, err := c.CreateContact(ctx, email, fields)
		var exists *ExistsError
		if !errors.As(err, &exists) {
			if err != nil {
				return out, err
			}
			out.Outcome, out.ContactID, out.Changed = packet.ContactCreated, id, sortedKeys(fields)
			return out, nil
		}
		// Created meanwhile (by a retry of this save, or by someone): read it
		// and save as if the owner had seen nothing (fill in empty fields).
		if cur, err = c.Contact(ctx, email); err != nil {
			return out, err
		}
		if cur == nil {
			return out, &temporary{"the CRM says the contact exists but does not return it yet"}
		}
	}
	out.ContactID = cur.ID

	changes := map[string]string{}
	var conflicts []string
	reason := ""
	for name, v := range fields {
		now := cur.Fields[name]
		if same(name, now, v) {
			continue
		}
		if saw, ok := was[name]; ok {
			if !same(name, now, saw) {
				conflicts, reason = append(conflicts, name), packet.ConflictChangedSinceOK
				continue
			}
		} else if strings.TrimSpace(now) != "" {
			conflicts = append(conflicts, name)
			if reason == "" {
				reason = packet.ConflictNotEmpty
				if req.Was == nil {
					reason = packet.ConflictContactExists
				}
			}
			continue
		}
		changes[name] = v
	}
	if len(conflicts) > 0 {
		return conflict(out, reason, conflicts), nil
	}
	if len(changes) == 0 {
		out.Outcome = packet.ContactUnchanged
		return out, nil
	}
	if err := c.UpdateContact(ctx, cur.ID, changes); err != nil {
		return out, err
	}
	out.Outcome, out.Changed = packet.ContactUpdated, sortedKeys(changes)
	return out, nil
}

func conflict(out packet.ContactSaved, reason string, fields []string) packet.ContactSaved {
	sort.Strings(fields)
	out.Outcome, out.Reason, out.Conflicts = packet.ContactConflict, reason, fields
	return out
}

// same compares two values of a field as the CRM would show them. Stages
// are codes, compared without case.
func same(field, a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if field == packet.ContactLifecycleStage || field == packet.ContactLeadStatus {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// AddNote is flowdsl/crm-note-add.
func AddNote(ctx context.Context, c CRM, req packet.NoteApproved) (packet.NoteAdded, error) {
	if req.ContactID == "" && req.DealID == "" {
		return packet.NoteAdded{}, invalid("give contactId, dealId or both")
	}
	for name, id := range map[string]string{"contactId": req.ContactID, "dealId": req.DealID} {
		if id != "" && !ValidID(id) {
			return packet.NoteAdded{}, invalid("%s is not a record id", name)
		}
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		return packet.NoteAdded{}, invalid("text is empty")
	}
	if len([]rune(text)) > MaxNoteChars {
		return packet.NoteAdded{}, invalid("text is longer than %d characters", MaxNoteChars)
	}
	at := req.Approval.At
	if req.At != nil && !req.At.IsZero() {
		at = *req.At
	}
	target := NoteTarget{ContactID: req.ContactID, DealID: req.DealID}
	ref := NoteRef(req.IdempotencyKey, target)
	out := packet.NoteAdded{ContactID: req.ContactID, DealID: req.DealID, Ref: ref}

	id, err := c.FindNote(ctx, target, ref)
	if err != nil {
		return out, err
	}
	if id != "" {
		out.Outcome, out.NoteID = packet.NoteAlreadyAdded, id
		return out, nil
	}
	id, err = c.CreateNote(ctx, Note{NoteTarget: target, Text: text, At: at.UTC(), Ref: ref})
	if err != nil {
		return out, err
	}
	out.Outcome, out.NoteID = packet.NoteAddedNow, id
	return out, nil
}

// NoteRef is the short reference a note carries at its end, from the
// write's idempotency key and target: one word of letters and digits, so a
// CRM's search finds it as one token.
func NoteRef(idempotencyKey string, t NoteTarget) string {
	sum := sha256.Sum256([]byte(idempotencyKey + "\x00" + t.ContactID + "\x00" + t.DealID))
	return "fdref" + hex.EncodeToString(sum[:8])
}

// ---- Input checks ----

// NormalizeEmail returns the address part, lowercased, or an
// *InvalidError.
func NormalizeEmail(s string) (string, error) {
	s = strings.TrimSpace(s)
	a, err := mail.ParseAddress(s)
	if err != nil || len(a.Address) > 254 || strings.Count(a.Address, "@") != 1 {
		return "", invalid("email is not an email address")
	}
	email := strings.ToLower(a.Address)
	if _, err := NormalizeDomain(email[strings.LastIndexByte(email, '@')+1:]); err != nil {
		return "", invalid("email is not an email address")
	}
	return email, nil
}

var labelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// NormalizeDomain accepts example.com, www.example.com or a web address
// and returns the bare lowercased domain, or an *InvalidError.
func NormalizeDomain(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || u.Hostname() == "" {
			return "", invalid("domain is not a web domain")
		}
		s = u.Hostname()
	}
	s = stripWWW(strings.TrimSuffix(s, "."))
	if len(s) > 253 || !strings.Contains(s, ".") {
		return "", invalid("domain is not a web domain")
	}
	for _, l := range strings.Split(s, ".") {
		if !labelRE.MatchString(l) {
			return "", invalid("domain is not a web domain")
		}
	}
	return s, nil
}

func stripWWW(d string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(d)), "www.")
}

var idRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ValidID reports whether s can be a record id: letters, digits, _ and -.
func ValidID(s string) bool { return idRE.MatchString(s) }

// personal are mail domains people sign up for themselves: they say
// nothing about a company, so a company lookup never uses them.
var personal = map[string]bool{}

func init() {
	for _, d := range strings.Fields(`gmail.com googlemail.com outlook.com hotmail.com hotmail.co.uk live.com msn.com
		yahoo.com yahoo.co.uk yahoo.de yahoo.fr ymail.com icloud.com me.com mac.com aol.com proton.me protonmail.com
		pm.me gmx.de gmx.net gmx.at gmx.com web.de t-online.de freenet.de posteo.de mailbox.org fastmail.com hey.com
		zohomail.com mail.com tutanota.com tuta.io wp.pl o2.pl interia.pl onet.pl libero.it virgilio.it orange.fr
		free.fr laposte.net sfr.fr wanadoo.fr seznam.cz centrum.cz mail.ru yandex.ru yandex.com ukr.net i.ua qq.com
		163.com 126.com naver.com btinternet.com sky.com comcast.net verizon.net att.net`) {
		personal[d] = true
	}
}

// PersonalDomain reports whether domain is a personal mail provider's.
func PersonalDomain(domain string) bool { return personal[strings.ToLower(domain)] }

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// temporary is a failure a retry may fix.
type temporary struct{ msg string }

func (e *temporary) Error() string   { return "crm: " + e.msg }
func (e *temporary) Temporary() bool { return true }
