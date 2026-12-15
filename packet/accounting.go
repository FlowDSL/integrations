package packet

import "time"

// Accounting packets: the reads of an accounting-account (Xero first). Every
// one of them is read-only. What a packet carries is all a flow, and so any
// model in it, can ever see of the books: identifiers, numbers, references,
// dates, amounts, statuses, and a contact's name and email. Never line
// items, account codes, tax lines, attachments, notes, addresses, phone
// numbers, bank or tax details: the providers drop them before a packet is
// built.
//
// Dates of invoices, bills and payments are the organisation's calendar
// dates (YYYY-MM-DD), with no time zone, as the books keep them.

// Which invoices or bills a read returns (AccountingInvoicesRequested.Status,
// AccountingBillsRequested.Status).
const (
	DocumentsOpen    = "open"     // approved, with money still due
	DocumentsOverdue = "overdue"  // open, and the due date plus the grace days has passed
	DocumentsDueSoon = "due_soon" // bills only: open and due within the next days, overdue included
	DocumentsAny     = "any"      // approved, paid or voided; never drafts, never awaiting approval, never deleted
)

// Statuses of one invoice or bill (AccountingDocument.Status).
const (
	DocumentOpen   = "open"   // approved; money may still be due
	DocumentPaid   = "paid"   // paid in full
	DocumentVoided = "voided" // voided after approval
)

// AccountingInvoicesRequested asks accounting-invoices for sales invoices.
// Empty fields use the node's settings.
type AccountingInvoicesRequested struct {
	ContactID string `json:"contactId,omitempty"`
	Status    string `json:"status,omitempty"`
}

// AccountingBillsRequested asks accounting-bills for bills. Empty fields use
// the node's settings.
type AccountingBillsRequested struct {
	ContactID string `json:"contactId,omitempty"`
	Status    string `json:"status,omitempty"`
}

// AccountingDocument is one sales invoice or bill as a flow may see it.
type AccountingDocument struct {
	ID          string `json:"id"`
	Number      string `json:"number,omitempty"`
	Reference   string `json:"reference,omitempty"`
	Status      string `json:"status"`
	ContactID   string `json:"contactId"`
	ContactName string `json:"contactName,omitempty"`
	// ContactEmail is the customer's email, on sales invoices only.
	ContactEmail   string `json:"contactEmail,omitempty"`
	IssuedOn       string `json:"issuedOn,omitempty"`
	DueOn          string `json:"dueOn,omitempty"`
	Total          Money  `json:"total"`
	AmountDue      Money  `json:"amountDue"`
	AmountPaid     Money  `json:"amountPaid"`
	AmountCredited Money  `json:"amountCredited"`
	Overdue        bool   `json:"overdue"`
	DaysOverdue    int    `json:"daysOverdue"`
}

// AccountingInvoices is accounting-invoices' answer.
type AccountingInvoices struct {
	CheckedAt time.Time `json:"checkedAt"`
	// Organisation is the name of the organisation the connection reads.
	Organisation string               `json:"organisation"`
	Status       string               `json:"status"`
	Invoices     []AccountingDocument `json:"invoices"`
	// Due is what is still due on the open invoices listed, per currency;
	// never added across currencies.
	Due       []Money `json:"due"`
	Truncated bool    `json:"truncated"`
}

// AccountingBills is accounting-bills' answer.
type AccountingBills struct {
	CheckedAt    time.Time            `json:"checkedAt"`
	Organisation string               `json:"organisation"`
	Status       string               `json:"status"`
	Bills        []AccountingDocument `json:"bills"`
	// Due is what is still to pay on the open bills listed, per currency.
	Due       []Money `json:"due"`
	Truncated bool    `json:"truncated"`
}

// AccountingContactFindRequested asks accounting-contact-find for the
// contacts with one email address.
type AccountingContactFindRequested struct {
	Email string `json:"email"`
}

// AccountingContact is one contact as a flow may see it.
type AccountingContact struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Email    string `json:"email"`
	Customer bool   `json:"customer"`
	Supplier bool   `json:"supplier"`
}

// AccountingContactsFound is accounting-contact-find's answer. Match is
// CustomerFound, CustomerNotFound or CustomerSeveral.
type AccountingContactsFound struct {
	Match        string              `json:"match"`
	Organisation string              `json:"organisation"`
	Contacts     []AccountingContact `json:"contacts"`
}

// Which payments accounting-payments reads (AccountingPaymentsRequested.Direction).
const (
	PaymentsReceived = "received" // paid to the organisation, on sales invoices
	PaymentsMade     = "made"     // paid by the organisation, on bills
)

// AccountingPaymentsRequested asks accounting-payments for the payments
// made in a period: [since, until). Empty fields use the node's settings
// (until: now; since: until minus the lookback).
type AccountingPaymentsRequested struct {
	Direction string     `json:"direction,omitempty"`
	ContactID string     `json:"contactId,omitempty"`
	Since     *time.Time `json:"since,omitempty"`
	Until     *time.Time `json:"until,omitempty"`
}

// AccountingPayment is one payment as a flow may see it.
type AccountingPayment struct {
	ID            string `json:"id"`
	PaidOn        string `json:"paidOn"`
	Amount        Money  `json:"amount"`
	InvoiceID     string `json:"invoiceId,omitempty"`
	InvoiceNumber string `json:"invoiceNumber,omitempty"`
	ContactID     string `json:"contactId,omitempty"`
	ContactName   string `json:"contactName,omitempty"`
	Reconciled    bool   `json:"reconciled"`
}

// AccountingPayments is accounting-payments' answer.
type AccountingPayments struct {
	CheckedAt    time.Time           `json:"checkedAt"`
	Organisation string              `json:"organisation"`
	Direction    string              `json:"direction"`
	Since        time.Time           `json:"since"`
	Until        time.Time           `json:"until"`
	Payments     []AccountingPayment `json:"payments"`
	// Total is the payments' sum per currency; never added across currencies.
	Total     []Money `json:"total"`
	Truncated bool    `json:"truncated"`
}
