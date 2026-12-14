package xero

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/flowdsl/integrations/accounting"
	"github.com/flowdsl/integrations/packet"
)

// Scopes each read needs (oauth.XeroAccounting).
const (
	ScopeInvoices = "accounting.invoices.read"
	ScopeContacts = "accounting.contacts.read"
	ScopePayments = "accounting.payments.read"
)

// Xero's invoice types and statuses.
const (
	typeSales = "ACCREC" // a sales invoice
	typeBill  = "ACCPAY" // a bill

	statusAuthorised = "AUTHORISED"
	statusPaid       = "PAID"
	statusVoided     = "VOIDED"
)

const day24 = 24 * time.Hour

// invoice is the part of a Xero invoice this package reads.
type invoice struct {
	InvoiceID     string `json:"InvoiceID"`
	InvoiceNumber string `json:"InvoiceNumber"`
	Reference     string `json:"Reference"`
	Type          string `json:"Type"`
	Status        string `json:"Status"`
	Contact       struct {
		ContactID string `json:"ContactID"`
		Name      string `json:"Name"`
	} `json:"Contact"`
	Date           string      `json:"Date"`
	DateString     string      `json:"DateString"`
	DueDate        string      `json:"DueDate"`
	DueDateString  string      `json:"DueDateString"`
	CurrencyCode   string      `json:"CurrencyCode"`
	Total          json.Number `json:"Total"`
	AmountDue      json.Number `json:"AmountDue"`
	AmountPaid     json.Number `json:"AmountPaid"`
	AmountCredited json.Number `json:"AmountCredited"`
}

// contact is the part of a Xero contact this package reads.
type contact struct {
	ContactID     string `json:"ContactID"`
	Name          string `json:"Name"`
	EmailAddress  string `json:"EmailAddress"`
	ContactStatus string `json:"ContactStatus"`
	IsCustomer    bool   `json:"IsCustomer"`
	IsSupplier    bool   `json:"IsSupplier"`
}

// payment is the part of a Xero payment this package reads.
type payment struct {
	PaymentID    string      `json:"PaymentID"`
	Date         string      `json:"Date"`
	Amount       json.Number `json:"Amount"`
	Status       string      `json:"Status"`
	PaymentType  string      `json:"PaymentType"`
	IsReconciled bool        `json:"IsReconciled"`
	Invoice      struct {
		InvoiceID     string `json:"InvoiceID"`
		InvoiceNumber string `json:"InvoiceNumber"`
		CurrencyCode  string `json:"CurrencyCode"`
		Contact       struct {
			ContactID string `json:"ContactID"`
			Name      string `json:"Name"`
		} `json:"Contact"`
	} `json:"Invoice"`
}

// Invoices reads sales invoices, each with its customer's email.
func (c *Client) Invoices(ctx context.Context, q accounting.DocumentQuery) ([]packet.AccountingDocument, bool, error) {
	if q.Status == packet.DocumentsDueSoon {
		return nil, false, fmt.Errorf("xero: due_soon is for bills")
	}
	list, truncated, err := c.documents(ctx, typeSales, q)
	if err != nil || len(list) == 0 {
		return list, truncated, err
	}
	ids := make([]string, 0, len(list))
	seen := map[string]bool{}
	for _, d := range list {
		if d.ContactID != "" && !seen[d.ContactID] {
			seen[d.ContactID] = true
			ids = append(ids, d.ContactID)
		}
	}
	emails, err := c.emails(ctx, ids)
	if err != nil {
		return nil, false, err
	}
	for i := range list {
		list[i].ContactEmail = emails[list[i].ContactID]
	}
	return list, truncated, nil
}

// Bills reads bills to pay.
func (c *Client) Bills(ctx context.Context, q accounting.DocumentQuery) ([]packet.AccountingDocument, bool, error) {
	return c.documents(ctx, typeBill, q)
}

func (c *Client) documents(ctx context.Context, typ string, q accounting.DocumentQuery) ([]packet.AccountingDocument, bool, error) {
	if q.Limit <= 0 || q.Limit > accounting.MaxDocuments {
		q.Limit = accounting.MaxDocuments
	}
	if q.ContactID != "" && !IsID(q.ContactID) {
		return nil, false, fmt.Errorf("xero: contact id %q is not a Xero id", q.ContactID)
	}
	today := dateOnly(q.Today)
	if q.Today.IsZero() {
		today = dateOnly(time.Now().UTC())
	}
	where := []string{`Type=="` + typ + `"`}
	vals := url.Values{"summaryOnly": {"true"}}
	// overdueBefore: an open document due before this date is overdue.
	overdueBefore := today.Add(-q.OverdueAfter)
	var dueBefore time.Time // the last date (exclusive) a kept document may be due
	switch q.Status {
	case packet.DocumentsOpen:
		vals.Set("Statuses", statusAuthorised)
		where = append(where, "AmountDue>0")
		vals.Set("order", "DueDate ASC")
	case packet.DocumentsOverdue:
		vals.Set("Statuses", statusAuthorised)
		where = append(where, "AmountDue>0", "DueDate<"+dateTime(overdueBefore))
		dueBefore = overdueBefore
		vals.Set("order", "DueDate ASC")
	case packet.DocumentsDueSoon:
		if typ != typeBill {
			return nil, false, fmt.Errorf("xero: due_soon is for bills")
		}
		dueBefore = today.Add(q.DueWithin + day24)
		vals.Set("Statuses", statusAuthorised)
		where = append(where, "AmountDue>0", "DueDate<"+dateTime(dueBefore))
		vals.Set("order", "DueDate ASC")
	case packet.DocumentsAny:
		vals.Set("Statuses", strings.Join([]string{statusAuthorised, statusPaid, statusVoided}, ","))
		vals.Set("order", "Date DESC")
	default:
		return nil, false, fmt.Errorf("xero: unknown status %q", q.Status)
	}
	if q.ContactID != "" {
		vals.Set("ContactIDs", q.ContactID)
	}
	vals.Set("where", strings.Join(where, " AND "))
	keep := func(in invoice) bool {
		if in.Type != typ || !IsID(in.InvoiceID) {
			return false
		}
		if q.ContactID != "" && !strings.EqualFold(in.Contact.ContactID, q.ContactID) {
			return false
		}
		switch q.Status {
		case packet.DocumentsAny:
			return in.Status == statusAuthorised || in.Status == statusPaid || in.Status == statusVoided
		default:
			if in.Status != statusAuthorised || !positive(in.AmountDue) {
				return false
			}
			if !dueBefore.IsZero() {
				d, err := time.Parse(time.DateOnly, day(first(in.DueDateString, in.DueDate)))
				return err == nil && d.Before(dueBefore)
			}
			return true
		}
	}
	raw, truncated, err := pages(ctx, c, "/Invoices", vals, ScopeInvoices, "Invoices", q.Limit, keep)
	if err != nil {
		return nil, false, err
	}
	out := make([]packet.AccountingDocument, 0, len(raw))
	for _, in := range raw {
		out = append(out, document(in, today, overdueBefore))
	}
	return out, truncated, nil
}

func document(in invoice, today, overdueBefore time.Time) packet.AccountingDocument {
	d := packet.AccountingDocument{
		ID: in.InvoiceID, Number: in.InvoiceNumber, Reference: in.Reference,
		ContactID: in.Contact.ContactID, ContactName: in.Contact.Name,
		IssuedOn: day(first(in.DateString, in.Date)), DueOn: day(first(in.DueDateString, in.DueDate)),
		Total: amount(in.Total, in.CurrencyCode), AmountDue: amount(in.AmountDue, in.CurrencyCode),
		AmountPaid: amount(in.AmountPaid, in.CurrencyCode), AmountCredited: amount(in.AmountCredited, in.CurrencyCode),
	}
	switch in.Status {
	case statusPaid:
		d.Status = packet.DocumentPaid
	case statusVoided:
		d.Status = packet.DocumentVoided
	default:
		d.Status = packet.DocumentOpen
	}
	if d.Status == packet.DocumentOpen && positive(in.AmountDue) && d.DueOn != "" {
		if due, err := time.Parse(time.DateOnly, d.DueOn); err == nil && due.Before(overdueBefore) {
			d.Overdue = true
			d.DaysOverdue = int(today.Sub(due) / day24)
		}
	}
	return d
}

func first(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// emails reads the email of each contact id, in batches.
func (c *Client) emails(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for len(ids) > 0 {
		n := min(len(ids), contactBatch)
		batch := ids[:n]
		ids = ids[n:]
		for _, id := range batch {
			if !IsID(id) {
				return nil, fmt.Errorf("xero: contact id %q is not a Xero id", id)
			}
		}
		var p struct {
			Contacts []contact `json:"Contacts"`
		}
		q := url.Values{"IDs": {strings.Join(batch, ",")}, "summaryOnly": {"true"}, "includeArchived": {"true"}}
		if err := c.get(ctx, "/Contacts", q, ScopeContacts, &p); err != nil {
			return nil, err
		}
		for _, ct := range p.Contacts {
			out[ct.ContactID] = strings.TrimSpace(ct.EmailAddress)
		}
	}
	return out, nil
}

// ContactsByEmail returns the active contacts whose email is the address,
// letter case aside. The address goes in searchTerm (Xero searches names,
// numbers and emails, letter case aside), never in a where expression.
func (c *Client) ContactsByEmail(ctx context.Context, email string, limit int) ([]packet.AccountingContact, error) {
	email = strings.TrimSpace(email)
	if email == "" || strings.ContainsAny(email, "\"\\\r\n") {
		return nil, fmt.Errorf("xero: not an email address")
	}
	if limit <= 0 || limit > accounting.MaxContacts {
		limit = accounting.MaxContacts
	}
	q := url.Values{"searchTerm": {email}, "summaryOnly": {"true"}}
	keep := func(ct contact) bool {
		return IsID(ct.ContactID) && ct.ContactStatus == "ACTIVE" && strings.EqualFold(strings.TrimSpace(ct.EmailAddress), email)
	}
	raw, _, err := pages(ctx, c, "/Contacts", q, ScopeContacts, "Contacts", limit, keep)
	if err != nil {
		return nil, err
	}
	out := make([]packet.AccountingContact, 0, len(raw))
	for _, ct := range raw {
		out = append(out, packet.AccountingContact{ID: ct.ContactID, Name: ct.Name, Email: strings.TrimSpace(ct.EmailAddress), Customer: ct.IsCustomer, Supplier: ct.IsSupplier})
	}
	return out, nil
}

// Payments returns the payments received (on sales invoices) or made (on
// bills) in [Since, Until), newest first. Deleted payments are left out.
func (c *Client) Payments(ctx context.Context, q accounting.PaymentQuery) ([]packet.AccountingPayment, bool, error) {
	var typ string
	switch q.Direction {
	case packet.PaymentsReceived:
		typ = "ACCRECPAYMENT"
	case packet.PaymentsMade:
		typ = "ACCPAYPAYMENT"
	default:
		return nil, false, fmt.Errorf("xero: unknown direction %q", q.Direction)
	}
	if q.ContactID != "" && !IsID(q.ContactID) {
		return nil, false, fmt.Errorf("xero: contact id %q is not a Xero id", q.ContactID)
	}
	if !q.Since.Before(q.Until) || q.Until.Sub(q.Since) > accounting.MaxPeriod {
		return nil, false, fmt.Errorf("xero: the period is empty or longer than a year")
	}
	if q.Limit <= 0 || q.Limit > accounting.MaxPayments {
		q.Limit = accounting.MaxPayments
	}
	since := dateOnly(q.Since)
	// Payments are dated by day: a period ending during a day includes it.
	until := dateOnly(q.Until)
	if !q.Until.Equal(until) {
		until = until.Add(day24)
	}
	where := []string{`PaymentType=="` + typ + `"`, `Status=="AUTHORISED"`, "Date>=" + dateTime(since), "Date<" + dateTime(until)}
	if q.ContactID != "" {
		where = append(where, `Invoice.Contact.ContactID==guid("`+strings.ToLower(q.ContactID)+`")`)
	}
	vals := url.Values{"where": {strings.Join(where, " AND ")}, "order": {"Date DESC"}}
	keep := func(p payment) bool {
		if !IsID(p.PaymentID) || p.PaymentType != typ || p.Status != "AUTHORISED" {
			return false
		}
		if q.ContactID != "" && !strings.EqualFold(p.Invoice.Contact.ContactID, q.ContactID) {
			return false
		}
		d, err := time.Parse(time.DateOnly, day(p.Date))
		return err == nil && !d.Before(since) && d.Before(until)
	}
	raw, truncated, err := pages(ctx, c, "/Payments", vals, ScopePayments, "Payments", q.Limit, keep)
	if err != nil {
		return nil, false, err
	}
	out := make([]packet.AccountingPayment, 0, len(raw))
	for _, p := range raw {
		out = append(out, packet.AccountingPayment{
			ID: p.PaymentID, PaidOn: day(p.Date), Amount: amount(p.Amount, p.Invoice.CurrencyCode),
			InvoiceID: p.Invoice.InvoiceID, InvoiceNumber: p.Invoice.InvoiceNumber,
			ContactID: p.Invoice.Contact.ContactID, ContactName: p.Invoice.Contact.Name, Reconciled: p.IsReconciled,
		})
	}
	return out, truncated, nil
}
