package hubspot

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/crm"
	"github.com/flowdsl/integrations/packet"
)

// HubSpot's property names for the contact fields a flow may read and
// write (packet.Contact*), and the only properties ever asked for.
var contactProps = map[string]string{
	packet.ContactFirstName:      "firstname",
	packet.ContactLastName:       "lastname",
	packet.ContactCompany:        "company",
	packet.ContactJobTitle:       "jobtitle",
	packet.ContactLifecycleStage: "lifecyclestage",
	packet.ContactLeadStatus:     "hs_lead_status",
}

var (
	contactRead = []string{"email", "firstname", "lastname", "company", "jobtitle", "lifecyclestage", "hs_lead_status"}
	companyRead = []string{"name", "domain", "industry", "lifecyclestage"}
	dealRead    = []string{"dealname", "dealstage", "pipeline", "amount", "deal_currency_code", "closedate", "hs_is_closed"}
)

// HUBSPOT_DEFINED association types (crm-associations-v4 guide).
const (
	assocNoteToContact = 202
	assocNoteToDeal    = 214
)

// Batch and page sizes HubSpot allows.
const (
	batchSize  = 100
	assocLimit = 500
)

type object struct {
	ID         string            `json:"id"`
	Properties map[string]string `json:"properties"`
	CreatedAt  *time.Time        `json:"createdAt"`
	UpdatedAt  *time.Time        `json:"updatedAt"`
	Archived   bool              `json:"archived"`
}

type objectPage struct {
	Total   int      `json:"total"`
	Results []object `json:"results"`
	Paging  *struct {
		Next *struct {
			After string `json:"after"`
		} `json:"next"`
	} `json:"paging"`
}

type assocPage struct {
	Results []struct {
		ToObjectID json.Number `json:"toObjectId"`
	} `json:"results"`
	Paging *struct {
		Next *struct {
			After string `json:"after"`
		} `json:"next"`
	} `json:"paging"`
}

func notFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// ---- Reads ----

// Contact reads the contact whose email is email, by the email property:
// a direct read, so a contact created a moment ago is found (a search may
// not find it for a few seconds).
func (c *Client) Contact(ctx context.Context, email string) (*crm.Contact, error) {
	q := url.Values{"idProperty": {"email"}, "properties": {strings.Join(contactRead, ",")}, "archived": {"false"}}
	var o object
	err := c.do(ctx, "contact read", http.MethodGet, "/crm/v3/objects/contacts/"+url.PathEscape(email), q, nil, &o)
	if notFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if o.Archived || !crm.ValidID(o.ID) {
		return nil, nil
	}
	p := o.Properties
	ct := &crm.Contact{ID: o.ID, Fields: map[string]string{}}
	for name, prop := range contactProps {
		ct.Fields[name] = p[prop]
	}
	ct.Out = packet.CrmContact{
		ID: o.ID, Email: strings.ToLower(strings.TrimSpace(p["email"])),
		FirstName: cut(p["firstname"], 100), LastName: cut(p["lastname"], 100), Company: cut(p["company"], 200),
		JobTitle: cut(p["jobtitle"], 200), LifecycleStage: cut(p["lifecyclestage"], 100), LeadStatus: cut(p["hs_lead_status"], 100),
		CreatedAt: o.CreatedAt, UpdatedAt: o.UpdatedAt, URL: c.recordURL("0-1", o.ID),
	}
	return ct, nil
}

type filter struct {
	PropertyName string `json:"propertyName"`
	Operator     string `json:"operator"`
	Value        string `json:"value"`
}

type searchReq struct {
	FilterGroups []struct {
		Filters []filter `json:"filters"`
	} `json:"filterGroups"`
	Properties []string `json:"properties"`
	Limit      int      `json:"limit"`
}

func search(f filter, props []string, limit int) searchReq {
	r := searchReq{Properties: props, Limit: limit}
	r.FilterGroups = append(r.FilterGroups, struct {
		Filters []filter `json:"filters"`
	}{Filters: []filter{f}})
	return r
}

// Companies searches companies whose domain property is domain.
func (c *Client) Companies(ctx context.Context, domain string, limit int) ([]packet.CrmCompany, bool, error) {
	var page objectPage
	if err := c.do(ctx, "company search", http.MethodPost, "/crm/v3/objects/companies/search", nil,
		search(filter{"domain", "EQ", domain}, companyRead, limit+1), &page); err != nil {
		return nil, false, err
	}
	var out []packet.CrmCompany
	for _, o := range page.Results {
		if !crm.ValidID(o.ID) || o.Archived {
			continue
		}
		p := o.Properties
		out = append(out, packet.CrmCompany{
			ID: o.ID, Name: cut(p["name"], 200), Domain: cut(strings.ToLower(p["domain"]), 253), Industry: cut(p["industry"], 100),
			LifecycleStage: cut(p["lifecyclestage"], 100), URL: c.recordURL("0-2", o.ID),
		})
	}
	more := page.Total > limit || len(out) > limit
	if len(out) > limit {
		out = out[:limit]
	}
	return out, more, nil
}

// associated lists the ids of objects of toType associated with the
// record (one page of up to 500), and whether there are more.
func (c *Client) associated(ctx context.Context, op, fromType, id, toType string) ([]string, bool, error) {
	var page assocPage
	err := c.do(ctx, op, http.MethodGet, "/crm/v4/objects/"+fromType+"/"+url.PathEscape(id)+"/associations/"+toType,
		url.Values{"limit": {"500"}}, nil, &page)
	if notFound(err) {
		return nil, false, crm.ErrNotFound
	}
	if err != nil {
		return nil, false, err
	}
	var ids []string
	for _, r := range page.Results {
		if s := r.ToObjectID.String(); crm.ValidID(s) {
			ids = append(ids, s)
		}
	}
	return ids, page.Paging != nil && page.Paging.Next != nil, nil
}

// batchRead reads the objects by id, batchSize at a time.
func (c *Client) batchRead(ctx context.Context, op, objectType string, ids, props []string) ([]object, error) {
	var out []object
	for len(ids) > 0 {
		n := min(len(ids), batchSize)
		body := struct {
			Properties []string            `json:"properties"`
			Inputs     []map[string]string `json:"inputs"`
		}{Properties: props}
		for _, id := range ids[:n] {
			body.Inputs = append(body.Inputs, map[string]string{"id": id})
		}
		var page objectPage
		if err := c.do(ctx, op, http.MethodPost, "/crm/v3/objects/"+objectType+"/batch/read", url.Values{"archived": {"false"}}, body, &page); err != nil {
			return nil, err
		}
		out = append(out, page.Results...)
		ids = ids[n:]
	}
	return out, nil
}

type stageInfo struct {
	label, pipeline, pipelineLabel string
	closed                         bool
	known                          bool // metadata.isClosed was given
}

// stages reads the deal pipelines once per client: stage labels and which
// stages are closed (won or lost).
func (c *Client) stages(ctx context.Context) (map[string]stageInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pipelines != nil {
		return c.pipelines, nil
	}
	var resp struct {
		Results []struct {
			ID     string `json:"id"`
			Label  string `json:"label"`
			Stages []struct {
				ID       string            `json:"id"`
				Label    string            `json:"label"`
				Metadata map[string]string `json:"metadata"`
			} `json:"stages"`
		} `json:"results"`
	}
	if err := c.do(ctx, "deal pipelines", http.MethodGet, "/crm/v3/pipelines/deals", nil, nil, &resp); err != nil {
		return nil, err
	}
	m := map[string]stageInfo{}
	for _, p := range resp.Results {
		for _, s := range p.Stages {
			closed, ok := s.Metadata["isClosed"]
			m[p.ID+"\x00"+s.ID] = stageInfo{label: s.Label, pipeline: p.ID, pipelineLabel: p.Label, closed: closed == "true", known: ok}
		}
	}
	c.pipelines = m
	return m, nil
}

// OpenDeals reads the contact's deals and keeps those not closed. A stage
// is closed when its pipeline says so (metadata.isClosed); for a stage the
// pipelines don't list, the deal's own hs_is_closed decides.
func (c *Client) OpenDeals(ctx context.Context, contactID string, limit int) ([]packet.CrmDeal, bool, error) {
	ids, more, err := c.associated(ctx, "contact deals", "contacts", contactID, "deals")
	if err != nil || len(ids) == 0 {
		return []packet.CrmDeal{}, more, err
	}
	objs, err := c.batchRead(ctx, "deal read", "deals", ids, dealRead)
	if err != nil {
		return nil, false, err
	}
	st, err := c.stages(ctx)
	if err != nil {
		return nil, false, err
	}
	var out []packet.CrmDeal
	for _, o := range objs {
		if o.Archived || !crm.ValidID(o.ID) {
			continue
		}
		p := o.Properties
		s, ok := st[p["pipeline"]+"\x00"+p["dealstage"]]
		closed := s.closed
		if !ok || !s.known {
			closed = p["hs_is_closed"] == "true"
		}
		if closed {
			continue
		}
		d := packet.CrmDeal{
			ID: o.ID, Name: cut(p["dealname"], 300), Stage: cut(p["dealstage"], 100), StageLabel: cut(s.label, 200),
			Pipeline: cut(p["pipeline"], 100), PipelineLabel: cut(s.pipelineLabel, 200), Amount: cut(p["amount"], 40),
			Currency: currency(p["deal_currency_code"]), URL: c.recordURL("0-3", o.ID),
		}
		if t, err := parseDate(p["closedate"]); err == nil {
			d.CloseDate = &t
		}
		out = append(out, d)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].CloseDate, out[j].CloseDate
		switch {
		case a != nil && b != nil && !a.Equal(*b):
			return a.Before(*b)
		case (a == nil) != (b == nil):
			return a != nil
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > limit {
		out, more = out[:limit], true
	}
	return out, more, nil
}

// ---- Writes ----

// CreateContact creates a contact. A 409 is *crm.ExistsError.
func (c *Client) CreateContact(ctx context.Context, email string, fields map[string]string) (string, error) {
	props := map[string]string{"email": email}
	for name, v := range fields {
		prop, ok := contactProps[name]
		if !ok {
			return "", &crm.InvalidError{Reason: "no such contact field: " + name}
		}
		props[prop] = v
	}
	var o object
	err := c.do(ctx, "contact create", http.MethodPost, "/crm/v3/objects/contacts", nil, map[string]any{"properties": props}, &o)
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusConflict {
		return "", &crm.ExistsError{ID: e.ExistingID}
	}
	if err != nil {
		return "", err
	}
	if !crm.ValidID(o.ID) {
		return "", &Error{Op: "contact create", Status: http.StatusOK, Category: "UNREADABLE_ANSWER"}
	}
	return o.ID, nil
}

// UpdateContact sets the fields on the contact (PATCH, only those).
func (c *Client) UpdateContact(ctx context.Context, id string, fields map[string]string) error {
	if !crm.ValidID(id) {
		return &crm.InvalidError{Reason: "contact id is not a record id"}
	}
	props := map[string]string{}
	for name, v := range fields {
		prop, ok := contactProps[name]
		if !ok {
			return &crm.InvalidError{Reason: "no such contact field: " + name}
		}
		props[prop] = v
	}
	err := c.do(ctx, "contact update", http.MethodPatch, "/crm/v3/objects/contacts/"+id, nil, map[string]any{"properties": props}, nil)
	if notFound(err) {
		return crm.ErrNotFound
	}
	return err
}

// FindNote looks for a note carrying ref among the notes attached to the
// target's contact (or deal): the associations are read directly, so a
// note added a moment ago is found. When the record has more notes than
// one page holds, a search for ref covers the rest (a search may miss a
// note added in the last few seconds).
func (c *Client) FindNote(ctx context.Context, t crm.NoteTarget, ref string) (string, error) {
	fromType, id := "contacts", t.ContactID
	if id == "" {
		fromType, id = "deals", t.DealID
	}
	ids, more, err := c.associated(ctx, "note check", fromType, id, "notes")
	if err != nil {
		return "", err
	}
	if len(ids) > 0 {
		objs, err := c.batchRead(ctx, "note check", "notes", ids, []string{"hs_note_body"})
		if err != nil {
			return "", err
		}
		for _, o := range objs {
			if strings.Contains(o.Properties["hs_note_body"], ref) {
				return o.ID, nil
			}
		}
	}
	if !more {
		return "", nil
	}
	var page objectPage
	if err := c.do(ctx, "note search", http.MethodPost, "/crm/v3/objects/notes/search", nil,
		search(filter{"hs_note_body", "CONTAINS_TOKEN", ref}, []string{"hs_note_body"}, 10), &page); err != nil {
		return "", err
	}
	for _, o := range page.Results {
		if strings.Contains(o.Properties["hs_note_body"], ref) {
			return o.ID, nil
		}
	}
	return "", nil
}

// CreateNote adds the note with its associations in one request.
func (c *Client) CreateNote(ctx context.Context, n crm.Note) (string, error) {
	type assocType struct {
		Category string `json:"associationCategory"`
		TypeID   int    `json:"associationTypeId"`
	}
	type assoc struct {
		To    map[string]string `json:"to"`
		Types []assocType       `json:"types"`
	}
	var assocs []assoc
	if n.ContactID != "" {
		assocs = append(assocs, assoc{To: map[string]string{"id": n.ContactID}, Types: []assocType{{"HUBSPOT_DEFINED", assocNoteToContact}}})
	}
	if n.DealID != "" {
		assocs = append(assocs, assoc{To: map[string]string{"id": n.DealID}, Types: []assocType{{"HUBSPOT_DEFINED", assocNoteToDeal}}})
	}
	body := map[string]any{
		"properties":   map[string]string{"hs_note_body": NoteBody(n.Text, n.Ref), "hs_timestamp": n.At.UTC().Format(time.RFC3339)},
		"associations": assocs,
	}
	var o object
	err := c.do(ctx, "note create", http.MethodPost, "/crm/v3/objects/notes", nil, body, &o)
	var e *Error
	if errors.As(err, &e) && (e.Status == http.StatusNotFound || (e.Status == http.StatusBadRequest && strings.Contains(e.Category, "OBJECT_NOT_FOUND"))) {
		return "", crm.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if !crm.ValidID(o.ID) {
		return "", &Error{Op: "note create", Status: http.StatusOK, Category: "UNREADABLE_ANSWER"}
	}
	return o.ID, nil
}

// NoteBody is the note as HubSpot stores it (HTML): the text escaped, so
// nothing in it becomes markup or a link, line breaks kept, and the
// reference on a last line of its own.
func NoteBody(text, ref string) string {
	var b strings.Builder
	for i, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if i > 0 {
			b.WriteString("<br>")
		}
		b.WriteString(html.EscapeString(line))
	}
	b.WriteString("<br><br><small>Added after your OK · ref ")
	b.WriteString(ref)
	b.WriteString("</small>")
	return b.String()
}

// ---- Helpers ----

func cut(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func currency(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if len(s) != 3 {
		return ""
	}
	for _, r := range s {
		if r < 'A' || r > 'Z' {
			return ""
		}
	}
	return s
}

// parseDate reads HubSpot's date values: RFC 3339, or milliseconds.
func parseDate(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.UnixMilli(ms).UTC(), nil
	}
	return time.Time{}, errors.New("not a date")
}
