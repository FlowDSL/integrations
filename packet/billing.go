package packet

import "time"

// Billing packets: the reads of a billing-account (Stripe first). Every one
// of them is read-only. What a packet carries is all a flow, and so any
// model in it, can ever see of the billing account: identifiers, numbers,
// amounts, dates, statuses, and a customer's name and email. Never card or
// bank details, addresses, phone numbers, metadata, descriptions, memos or
// dispute evidence: the providers drop them before a packet is built.

// Billing invoice statuses (BillingInvoice.Status). Open and paid are
// InvoiceOpen and InvoicePaid (owner_more.go).
const (
	InvoiceUncollectible = "uncollectible"
	InvoiceVoid          = "void"
)

// Which invoices billing-invoices reads (InvoicesRequested.Status).
const (
	InvoicesOpen    = "open"    // every open invoice
	InvoicesOverdue = "overdue" // open and past due, or an automatic payment failed
	InvoicesAny     = "any"     // open, paid, uncollectible or void; never drafts
)

// Why an invoice is overdue (BillingInvoice.OverdueBecause).
const (
	OverduePastDueDate   = "past_due_date"  // sent to pay by a date, and the date has passed
	OverduePaymentFailed = "payment_failed" // charged automatically, and an attempt failed
)

// Collection methods (BillingInvoice.Collection).
const (
	CollectSendInvoice = "send_invoice"         // the customer pays by a due date
	CollectAutomatic   = "charge_automatically" // the provider charges a saved payment method
)

// InvoicesRequested asks billing-invoices for invoices. Empty fields use the
// node's settings.
type InvoicesRequested struct {
	CustomerID string `json:"customerId,omitempty"`
	Status     string `json:"status,omitempty"`
}

// BillingInvoice is one invoice as a flow may see it.
type BillingInvoice struct {
	ID              string     `json:"id"`
	Number          string     `json:"number,omitempty"`
	Status          string     `json:"status"`
	Collection      string     `json:"collection"`
	CustomerID      string     `json:"customerId"`
	CustomerName    string     `json:"customerName,omitempty"`
	CustomerEmail   string     `json:"customerEmail,omitempty"`
	AmountDue       Money      `json:"amountDue"`
	AmountRemaining Money      `json:"amountRemaining"`
	CreatedAt       time.Time  `json:"createdAt"`
	DueAt           *time.Time `json:"dueAt,omitempty"`
	Overdue         bool       `json:"overdue"`
	OverdueBecause  string     `json:"overdueBecause,omitempty"`
	DaysOverdue     int        `json:"daysOverdue"`
	Attempts        int        `json:"attempts"`
	NextAttemptAt   *time.Time `json:"nextAttemptAt,omitempty"`
	// Link is the provider's page where the customer views and pays the
	// invoice. Anyone with it can open the invoice: a flow puts it only in a
	// message to this invoice's own customer, by template, never through a
	// model's text.
	Link string `json:"link,omitempty"`
}

// Invoices is billing-invoices' answer.
type Invoices struct {
	CheckedAt time.Time        `json:"checkedAt"`
	Livemode  bool             `json:"livemode"`
	Status    string           `json:"status"`
	Invoices  []BillingInvoice `json:"invoices"`
	// Remaining is what is still to pay, per currency; never added across
	// currencies.
	Remaining []Money `json:"remaining"`
	Truncated bool    `json:"truncated"`
}

// CustomerFindRequested asks billing-customer-find for the customers with
// one email address.
type CustomerFindRequested struct {
	Email string `json:"email"`
}

// Customer match results (CustomersFound.Match).
const (
	CustomerFound    = "found"     // exactly one customer has the address
	CustomerNotFound = "not_found" // none has it
	CustomerSeveral  = "several"   // more than one has it; the flow decides
)

// BillingCustomer is one customer as a flow may see it.
type BillingCustomer struct {
	ID         string    `json:"id"`
	Name       string    `json:"name,omitempty"`
	Email      string    `json:"email"`
	CreatedAt  time.Time `json:"createdAt"`
	Currency   string    `json:"currency,omitempty"`
	Delinquent bool      `json:"delinquent"`
}

// CustomersFound is billing-customer-find's answer.
type CustomersFound struct {
	Match     string            `json:"match"`
	Livemode  bool              `json:"livemode"`
	Customers []BillingCustomer `json:"customers"`
}

// PaymentsRequested asks billing-payments-recent for one customer's
// payments. Since empty: the node's lookback.
type PaymentsRequested struct {
	CustomerID string     `json:"customerId"`
	Since      *time.Time `json:"since,omitempty"`
}

// Payment statuses (BillingPayment.Status).
const (
	PaymentSucceeded = "succeeded"
	PaymentPending   = "pending"
	PaymentFailed    = "failed"
)

// BillingPayment is one payment (a charge) as a flow may see it.
type BillingPayment struct {
	ID              string    `json:"id"`
	Amount          Money     `json:"amount"`
	Refunded        Money     `json:"refunded"`
	Status          string    `json:"status"`
	FullyRefunded   bool      `json:"fullyRefunded"`
	Disputed        bool      `json:"disputed"`
	CreatedAt       time.Time `json:"createdAt"`
	PaymentIntentID string    `json:"paymentIntentId,omitempty"`
}

// Payments is billing-payments-recent's answer, newest first.
type Payments struct {
	CheckedAt  time.Time        `json:"checkedAt"`
	Livemode   bool             `json:"livemode"`
	CustomerID string           `json:"customerId"`
	Since      time.Time        `json:"since"`
	Payments   []BillingPayment `json:"payments"`
	Truncated  bool             `json:"truncated"`
}

// BillingPeriodRequested bounds a read of refunds or disputes by when they
// were made. Empty: the node's lookback, until now.
type BillingPeriodRequested struct {
	Since *time.Time `json:"since,omitempty"`
	Until *time.Time `json:"until,omitempty"`
}

// Refund statuses (BillingRefund.Status), as Stripe names them.
const (
	RefundPending        = "pending"
	RefundRequiresAction = "requires_action"
	RefundSucceeded      = "succeeded"
	RefundFailed         = "failed"
	RefundCanceled       = "canceled"
)

// BillingRefund is one refund as a flow may see it.
type BillingRefund struct {
	ID              string    `json:"id"`
	ChargeID        string    `json:"chargeId,omitempty"`
	PaymentIntentID string    `json:"paymentIntentId,omitempty"`
	Amount          Money     `json:"amount"`
	Status          string    `json:"status"`
	Reason          string    `json:"reason,omitempty"`
	FailureReason   string    `json:"failureReason,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
}

// Refunds is billing-refunds-list's answer: the refunds made in the period,
// newest first, those that need the owner (pending too long is the flow's
// call; requires_action and failed always), and the succeeded ones totalled
// per currency.
type Refunds struct {
	CheckedAt      time.Time       `json:"checkedAt"`
	Livemode       bool            `json:"livemode"`
	Since          time.Time       `json:"since"`
	Until          time.Time       `json:"until"`
	Refunds        []BillingRefund `json:"refunds"`
	NeedsAttention int             `json:"needsAttention"`
	Succeeded      []Money         `json:"succeeded"`
	Truncated      bool            `json:"truncated"`
}

// BillingDispute is one open dispute as a flow may see it. No evidence and
// no customer's words: only what it is about and by when to answer.
type BillingDispute struct {
	ID              string     `json:"id"`
	ChargeID        string     `json:"chargeId,omitempty"`
	PaymentIntentID string     `json:"paymentIntentId,omitempty"`
	Amount          Money      `json:"amount"`
	Status          string     `json:"status"`
	Reason          string     `json:"reason,omitempty"`
	NeedsResponse   bool       `json:"needsResponse"`
	RespondBy       *time.Time `json:"respondBy,omitempty"`
	PastDue         bool       `json:"pastDue"`
	HasEvidence     bool       `json:"hasEvidence"`
	CreatedAt       time.Time  `json:"createdAt"`
}

// OpenDisputes is billing-disputes-open's answer, the soonest answer-by
// first.
type OpenDisputes struct {
	CheckedAt time.Time        `json:"checkedAt"`
	Livemode  bool             `json:"livemode"`
	Since     time.Time        `json:"since"`
	Disputes  []BillingDispute `json:"disputes"`
	Truncated bool             `json:"truncated"`
}

// Why a payment failed, in plain categories a flow can word for a customer
// (PaymentFailure.Reason). The provider's own codes are kept beside it
// (Code, DeclineCode); this is what a draft is written from.
const (
	FailInsufficientFunds = "insufficient_funds"      // not enough money on the card or account
	FailExpiredCard       = "expired_card"            // the card has expired
	FailIncorrectDetails  = "incorrect_details"       // a number, date or code was wrong, or the card's details changed
	FailAuthentication    = "authentication_required" // the bank wants the customer to confirm the payment
	FailCardNotSupported  = "card_not_supported"      // this card can't be used for this kind of payment or currency
	FailLimitExceeded     = "limit_exceeded"          // the card's spending or attempt limit was reached
	FailTryAgain          = "try_again"               // a temporary problem at the bank or the network
	FailDeclined          = "declined"                // the bank declined and gave no reason that can be shared
	// FailReview: stopped by fraud checks, reported lost or stolen, or
	// stopped by the customer. Not a case for a "please pay again" email:
	// the owner looks at it.
	FailReview = "review"
)

// PaymentFailuresRequested is BillingPeriodRequested (since, until): the
// period in which a payment's first failed attempt was made.

// PaymentFailure is one payment that failed and has not succeeded since,
// as a flow may see it. Several failed attempts on one payment are one
// PaymentFailure (the latest attempt's reason; Attempts counts them).
type PaymentFailure struct {
	ChargeID        string `json:"chargeId"`
	PaymentIntentID string `json:"paymentIntentId,omitempty"`
	CustomerID      string `json:"customerId,omitempty"`
	CustomerName    string `json:"customerName,omitempty"`
	CustomerEmail   string `json:"customerEmail,omitempty"`
	// Locales are the customer's preferred languages as the provider keeps
	// them (Stripe: preferred_locales, e.g. "de", "fr-CA"), first first.
	Locales  []string  `json:"locales"`
	Amount   Money     `json:"amount"`
	FailedAt time.Time `json:"failedAt"`
	// Attempts is the number of failed attempts on this payment in the
	// period read.
	Attempts int    `json:"attempts"`
	Reason   string `json:"reason"`
	// Code is the provider's failure code (Stripe: failure_code, e.g.
	// card_declined); DeclineCode the bank's reason (Stripe:
	// outcome.reason, e.g. insufficient_funds), never a fraud score.
	Code        string `json:"code,omitempty"`
	DeclineCode string `json:"declineCode,omitempty"`
	// Renewal: the payment was a subscription's regular renewal.
	Renewal       bool       `json:"renewal"`
	InvoiceID     string     `json:"invoiceId,omitempty"`
	InvoiceNumber string     `json:"invoiceNumber,omitempty"`
	NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty"`
	// Link is the invoice's payment page, when the payment was for an
	// invoice. As BillingInvoice.Link: only in a message to this customer,
	// by template, never through a model's text.
	Link string `json:"link,omitempty"`
}

// PaymentFailures is billing-payment-failures' answer: the payments that
// first failed in the period (each reported once) and have not succeeded since,
// newest first. Recovered counts those that failed in the period and then
// succeeded (a retry or the customer paying again): they are not listed.
type PaymentFailures struct {
	CheckedAt time.Time        `json:"checkedAt"`
	Livemode  bool             `json:"livemode"`
	Since     time.Time        `json:"since"`
	Until     time.Time        `json:"until"`
	Failures  []PaymentFailure `json:"failures"`
	Recovered int              `json:"recovered"`
	Truncated bool             `json:"truncated"`
}
