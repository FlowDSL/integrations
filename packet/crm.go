package packet

import "time"

// CRM packets (crm-account): a contact by email, companies by domain, a
// contact's open deals, and two writes that each carry the owner's Approval
// and an IdempotencyKey. Every text a CRM returns was typed by someone
// else (a web form, an import, a colleague), so flows treat it as
// untrusted and a host screens it before a model sees it.

// ContactLookupRequested is flowdsl/crm-contact-find's input.
type ContactLookupRequested struct {
	Email string `json:"email"`
}

// ContactLookup is flowdsl/crm-contact-find's answer.
type ContactLookup struct {
	Email   string      `json:"email"`
	Found   bool        `json:"found"`
	Contact *CrmContact `json:"contact,omitempty"`
}

// CrmContact is a contact as a flow may see it: names, company and stages.
// Never a phone number, an address, notes, emails or custom fields.
type CrmContact struct {
	ID             string     `json:"id"`
	Email          string     `json:"email"`
	FirstName      string     `json:"firstName,omitempty"`
	LastName       string     `json:"lastName,omitempty"`
	Company        string     `json:"company,omitempty"`
	JobTitle       string     `json:"jobTitle,omitempty"`
	LifecycleStage string     `json:"lifecycleStage,omitempty"`
	LeadStatus     string     `json:"leadStatus,omitempty"`
	CreatedAt      *time.Time `json:"createdAt,omitempty"`
	UpdatedAt      *time.Time `json:"updatedAt,omitempty"`
	URL            string     `json:"url,omitempty"`
}

// CompanyLookupRequested is flowdsl/crm-company-find's input: a domain, or
// an email whose domain is used.
type CompanyLookupRequested struct {
	Domain string `json:"domain,omitempty"`
	Email  string `json:"email,omitempty"`
}

// Company lookup matches (CompanyLookup.Match).
const (
	MatchOne            = "one"
	MatchSeveral        = "several"
	MatchNone           = "none"
	MatchPersonalDomain = "personal_domain"
)

// CompanyLookup is flowdsl/crm-company-find's answer.
type CompanyLookup struct {
	Domain    string       `json:"domain"`
	Match     string       `json:"match"`
	Companies []CrmCompany `json:"companies"`
	Truncated bool         `json:"truncated,omitempty"`
}

// CrmCompany is a company as a flow may see it.
type CrmCompany struct {
	ID             string `json:"id"`
	Name           string `json:"name,omitempty"`
	Domain         string `json:"domain,omitempty"`
	Industry       string `json:"industry,omitempty"`
	LifecycleStage string `json:"lifecycleStage,omitempty"`
	URL            string `json:"url,omitempty"`
}

// OpenDealsRequested is flowdsl/crm-open-deals' input.
type OpenDealsRequested struct {
	ContactID string `json:"contactId"`
}

// OpenDeals is flowdsl/crm-open-deals' answer.
type OpenDeals struct {
	ContactID string    `json:"contactId"`
	Deals     []CrmDeal `json:"deals"`
	Truncated bool      `json:"truncated,omitempty"`
}

// CrmDeal is an open deal as a flow may see it.
type CrmDeal struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Stage         string     `json:"stage,omitempty"`
	StageLabel    string     `json:"stageLabel,omitempty"`
	Pipeline      string     `json:"pipeline,omitempty"`
	PipelineLabel string     `json:"pipelineLabel,omitempty"`
	Amount        string     `json:"amount,omitempty"`
	Currency      string     `json:"currency,omitempty"`
	CloseDate     *time.Time `json:"closeDate,omitempty"`
	URL           string     `json:"url,omitempty"`
}

// ContactFields are the contact fields a flow may write. nil: not given.
// In ContactSaveApproved.Was, "" means the owner saw the field empty.
type ContactFields struct {
	FirstName      *string `json:"firstName,omitempty"`
	LastName       *string `json:"lastName,omitempty"`
	Company        *string `json:"company,omitempty"`
	JobTitle       *string `json:"jobTitle,omitempty"`
	LifecycleStage *string `json:"lifecycleStage,omitempty"`
	LeadStatus     *string `json:"leadStatus,omitempty"`
}

// Contact field names, as in ContactFields' JSON and ContactSaved.Changed.
const (
	ContactFirstName      = "firstName"
	ContactLastName       = "lastName"
	ContactCompany        = "company"
	ContactJobTitle       = "jobTitle"
	ContactLifecycleStage = "lifecycleStage"
	ContactLeadStatus     = "leadStatus"
)

// Map returns the fields that are set, by name.
func (f *ContactFields) Map() map[string]string {
	out := map[string]string{}
	if f == nil {
		return out
	}
	for name, p := range map[string]*string{
		ContactFirstName: f.FirstName, ContactLastName: f.LastName, ContactCompany: f.Company,
		ContactJobTitle: f.JobTitle, ContactLifecycleStage: f.LifecycleStage, ContactLeadStatus: f.LeadStatus,
	} {
		if p != nil {
			out[name] = *p
		}
	}
	return out
}

// ContactSaveApproved is flowdsl/crm-contact-save's input.
type ContactSaveApproved struct {
	Email          string         `json:"email"`
	Fields         ContactFields  `json:"fields"`
	Was            *ContactFields `json:"was,omitempty"`
	Approval       Approval       `json:"approval"`
	IdempotencyKey string         `json:"idempotencyKey"`
}

// Contact save outcomes and conflict reasons (ContactSaved).
const (
	ContactCreated   = "created"
	ContactUpdated   = "updated"
	ContactUnchanged = "unchanged"
	ContactConflict  = "conflict"

	ConflictChangedSinceOK = "changed_since_ok"
	ConflictNotEmpty       = "not_empty"
	ConflictContactGone    = "contact_gone"
	ConflictContactExists  = "contact_exists"
)

// ContactSaved is flowdsl/crm-contact-save's answer.
type ContactSaved struct {
	Email     string   `json:"email"`
	Outcome   string   `json:"outcome"`
	ContactID string   `json:"contactId,omitempty"`
	Changed   []string `json:"changed,omitempty"`
	Conflicts []string `json:"conflicts,omitempty"`
	Reason    string   `json:"reason,omitempty"`
}

// NoteApproved is flowdsl/crm-note-add's input.
type NoteApproved struct {
	ContactID      string     `json:"contactId,omitempty"`
	DealID         string     `json:"dealId,omitempty"`
	Text           string     `json:"text"`
	At             *time.Time `json:"at,omitempty"`
	Approval       Approval   `json:"approval"`
	IdempotencyKey string     `json:"idempotencyKey"`
}

// Note outcomes (NoteAdded.Outcome).
const (
	NoteAddedNow     = "added"
	NoteAlreadyAdded = "already"
)

// NoteAdded is flowdsl/crm-note-add's answer.
type NoteAdded struct {
	Outcome   string `json:"outcome"`
	NoteID    string `json:"noteId"`
	ContactID string `json:"contactId,omitempty"`
	DealID    string `json:"dealId,omitempty"`
	Ref       string `json:"ref,omitempty"`
}
