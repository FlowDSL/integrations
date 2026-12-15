package nodes

import (
	"github.com/flowdsl/flowdsl-go/pkg/component"
	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// Source is this module, as a component set names it.
const Source = "github.com/flowdsl/integrations"

// Set returns this module's nodes as a component set (flowdsl-go
// pkg/component): each node's input packet, what it does outside the run,
// and how to build it from what the host provides. A host provides
// connect.Credentials (required) and connect.Cursors (only MailNew uses it):
//
//	h := component.NewHost()
//	component.Provide[connect.Credentials](h, vault)
//	idx, _ := component.NewIndex(nodes.Set())
//
// MailNew and FileNew are sources, not steps: the host polls them (see
// MailNew.Poll, FileNew.Poll), so they are not in the set.
func Set() component.Set {
	return component.Set{Source: Source, Nodes: []component.Node{
		{ID: "flowdsl/mail-list-recent", Input: component.FieldsOf(packet.RecentMailRequested{}), New: build("flowdsl/mail-list-recent")},
		{ID: "flowdsl/mail-list", Input: component.FieldsOf(packet.MailListRequested{}), New: build("flowdsl/mail-list")},
		{ID: "flowdsl/mail-batch", Input: component.FieldsOf(packet.MailBatchRequested{}), New: build("flowdsl/mail-batch"),
			Effect: component.EffectWrite, DryRunVerb: "change", Change: "changed", Check: CheckBatch},
		{ID: "flowdsl/mail-get-thread", Input: component.FieldsOf(packet.EmailReceived{}), New: build("flowdsl/mail-get-thread")},
		{ID: "flowdsl/mail-label", Input: component.FieldsOf(packet.MailChangeRequested{}), New: build("flowdsl/mail-label"),
			Effect: component.EffectWrite, DryRunVerb: "label", Check: component.RequireFields("flowdsl/mail-label", "label")},
		{ID: "flowdsl/mail-move", Input: component.FieldsOf(packet.MailChangeRequested{}), New: build("flowdsl/mail-move"),
			Effect: component.EffectWrite, DryRunVerb: "move", Check: component.RequireFields("flowdsl/mail-move", "folder")},
		{ID: "flowdsl/mail-draft", Input: component.FieldsOf(packet.DraftRequested{}), New: build("flowdsl/mail-draft"),
			Effect: component.EffectWrite, DryRunVerb: "draft", Change: "drafted", Check: component.RequireFields("flowdsl/mail-draft", "bodyText")},
		{ID: "flowdsl/mail-send", Input: component.FieldsOf(packet.DraftApproved{}), New: build("flowdsl/mail-send"),
			Effect: component.EffectActsAsPerson, DryRunVerb: "send", Change: "sent"},
		{ID: "flowdsl/mail-forward", Input: component.FieldsOf(packet.ForwardApproved{}), New: build("flowdsl/mail-forward"),
			Effect: component.EffectActsAsPerson, DryRunVerb: "forward", Change: "forwarded"},
		{ID: "flowdsl/calendar-freebusy", Input: component.FieldsOf(packet.TimeRange{}), New: build("flowdsl/calendar-freebusy")},
		{ID: "flowdsl/calendar-list-events", Input: component.FieldsOf(packet.TimeRange{}), New: build("flowdsl/calendar-list-events")},
		{ID: "flowdsl/calendar-create-event", Input: component.FieldsOf(packet.EventApproved{}), New: build("flowdsl/calendar-create-event"),
			Effect: component.EffectActsAsPerson, DryRunVerb: "create_event", Change: "event_created"},
		{ID: "flowdsl/calendar-find-events", Input: component.FieldsOf(packet.EventGroupsRequested{}), New: build("flowdsl/calendar-find-events")},
		{ID: "flowdsl/calendar-update-event", Input: component.FieldsOf(packet.EventUpdateApproved{}), New: build("flowdsl/calendar-update-event"),
			Effect: component.EffectActsAsPerson, DryRunVerb: "update_event", Change: "event_updated"},
		{ID: "flowdsl/calendar-respond", Input: component.FieldsOf(packet.EventResponseApproved{}), New: build("flowdsl/calendar-respond"),
			Effect: component.EffectActsAsPerson, DryRunVerb: "respond", Change: "responded"},
		{ID: "flowdsl/shop-order-lookup", Input: component.FieldsOf(packet.OrderLookupRequested{}), New: build("flowdsl/shop-order-lookup")},
		{ID: "flowdsl/shop-orders-review", Input: component.FieldsOf(packet.ShopReportRequested{}), New: build("flowdsl/shop-orders-review")},
		{ID: "flowdsl/shop-stock-low", Input: component.FieldsOf(packet.ShopReportRequested{}), New: build("flowdsl/shop-stock-low")},
		{ID: "flowdsl/shop-sales-summary", Input: component.FieldsOf(packet.ShopReportRequested{}), New: build("flowdsl/shop-sales-summary")},
		{ID: "flowdsl/shop-returns-list", Input: component.FieldsOf(packet.ShopReportRequested{}), New: build("flowdsl/shop-returns-list")},
		{ID: "flowdsl/shop-company-accounts", Input: component.FieldsOf(packet.ShopReportRequested{}), New: build("flowdsl/shop-company-accounts")},
		{ID: "flowdsl/telegram-send", Input: component.FieldsOf(packet.ChatMessageRequested{}), New: build("flowdsl/telegram-send"),
			Effect: component.EffectWrite, DryRunVerb: "notify", Change: "notified", Check: component.RequireFields("flowdsl/telegram-send", "text")},
		{ID: "flowdsl/slack-send", Input: component.FieldsOf(packet.ChatMessageRequested{}), New: build("flowdsl/slack-send"),
			Effect: component.EffectWrite, DryRunVerb: "notify", Change: "notified", Check: component.RequireFields("flowdsl/slack-send", "text")},
		// Graph posts in Teams as the owner, never as a bot.
		{ID: "flowdsl/teams-send", Input: component.FieldsOf(packet.ChatMessageRequested{}), New: build("flowdsl/teams-send"),
			Effect: component.EffectActsAsPerson, DryRunVerb: "notify", Change: "notified", Check: component.RequireFields("flowdsl/teams-send", "text")},
		{ID: "flowdsl/shop-shipping-digest", Input: component.FieldsOf(packet.ShopReportRequested{}), New: build("flowdsl/shop-shipping-digest")},
		{ID: "flowdsl/shop-refunds-list", Input: component.FieldsOf(packet.ShopReportRequested{}), New: build("flowdsl/shop-refunds-list")},
		{ID: "flowdsl/shop-slow-movers", Input: component.FieldsOf(packet.ShopReportRequested{}), New: build("flowdsl/shop-slow-movers")},
		{ID: "flowdsl/shop-catalog-gaps", Input: component.FieldsOf(packet.ShopReportRequested{}), New: build("flowdsl/shop-catalog-gaps")},
		{ID: "flowdsl/shop-coupon-check", Input: component.FieldsOf(packet.ShopReportRequested{}), New: build("flowdsl/shop-coupon-check")},
		{ID: "flowdsl/shop-carts-left", Input: component.FieldsOf(packet.ShopReportRequested{}), New: build("flowdsl/shop-carts-left")},
		{ID: "flowdsl/shop-order-pace", Input: component.FieldsOf(packet.ShopReportRequested{}), New: build("flowdsl/shop-order-pace")},
		{ID: "flowdsl/shop-invoice-lookup", Input: component.FieldsOf(packet.OrderLookupRequested{}), New: build("flowdsl/shop-invoice-lookup")},
		{ID: "flowdsl/shop-risky-orders", Input: component.FieldsOf(packet.ShopReportRequested{}), New: build("flowdsl/shop-risky-orders")},
		{ID: "flowdsl/shop-product-texts", Input: component.FieldsOf(packet.ProductsRequested{}), New: build("flowdsl/shop-product-texts")},
		{ID: "flowdsl/shop-product-images", Input: component.FieldsOf(packet.ProductsRequested{}), New: build("flowdsl/shop-product-images")},
		{ID: "flowdsl/shop-prices-read", Input: component.FieldsOf(packet.PricesRequested{}), New: build("flowdsl/shop-prices-read")},
		// Store writes: each changes what the shop's customers see or get, so
		// the runner's gate requires Your OK before them (EffectActsAsPerson).
		{ID: "flowdsl/shop-order-cancel", Input: component.FieldsOf(packet.OrderCancelApproved{}), New: build("flowdsl/shop-order-cancel"),
			Effect: component.EffectActsAsPerson, DryRunVerb: "cancel_order", Change: "order_cancelled"},
		{ID: "flowdsl/shop-order-hold", Input: component.FieldsOf(packet.OrderHoldApproved{}), New: build("flowdsl/shop-order-hold"),
			Effect: component.EffectActsAsPerson, DryRunVerb: "hold_order", Change: "order_held"},
		{ID: "flowdsl/shop-product-texts-update", Input: component.FieldsOf(packet.ProductTextsApproved{}), New: build("flowdsl/shop-product-texts-update"),
			Effect: component.EffectActsAsPerson, DryRunVerb: "update_product_texts", Change: "product_texts_saved"},
		{ID: "flowdsl/shop-image-alt-update", Input: component.FieldsOf(packet.ImageAltApproved{}), New: build("flowdsl/shop-image-alt-update"),
			Effect: component.EffectActsAsPerson, DryRunVerb: "update_image_alt", Change: "image_alt_saved"},
		{ID: "flowdsl/shop-prices-update", Input: component.FieldsOf(packet.PriceChangesApproved{}), New: build("flowdsl/shop-prices-update"),
			Effect: component.EffectActsAsPerson, DryRunVerb: "update_prices", Change: "prices_updated"},
		// Billing reads (Stripe): read-only, no billing write exists.
		{ID: "flowdsl/billing-invoices", Input: component.FieldsOf(packet.InvoicesRequested{}), New: build("flowdsl/billing-invoices")},
		{ID: "flowdsl/billing-customer-find", Input: component.FieldsOf(packet.CustomerFindRequested{}), New: build("flowdsl/billing-customer-find")},
		{ID: "flowdsl/billing-payments-recent", Input: component.FieldsOf(packet.PaymentsRequested{}), New: build("flowdsl/billing-payments-recent")},
		{ID: "flowdsl/billing-refunds-list", Input: component.FieldsOf(packet.BillingPeriodRequested{}), New: build("flowdsl/billing-refunds-list")},
		{ID: "flowdsl/billing-disputes-open", Input: component.FieldsOf(packet.BillingPeriodRequested{}), New: build("flowdsl/billing-disputes-open")},
		{ID: "flowdsl/billing-payment-failures", Input: component.FieldsOf(packet.BillingPeriodRequested{}), New: build("flowdsl/billing-payment-failures")},
		// CRM: three reads, and two writes that change the owner's CRM, so the
		// runner's gate requires Your OK before them too.
		{ID: "flowdsl/crm-contact-find", Input: component.FieldsOf(packet.ContactLookupRequested{}), New: build("flowdsl/crm-contact-find")},
		{ID: "flowdsl/crm-company-find", Input: component.FieldsOf(packet.CompanyLookupRequested{}), New: build("flowdsl/crm-company-find")},
		{ID: "flowdsl/crm-open-deals", Input: component.FieldsOf(packet.OpenDealsRequested{}), New: build("flowdsl/crm-open-deals")},
		{ID: "flowdsl/crm-contact-save", Input: component.FieldsOf(packet.ContactSaveApproved{}), New: build("flowdsl/crm-contact-save"),
			Effect: component.EffectActsAsPerson, DryRunVerb: "save_contact", Change: "contact_saved"},
		{ID: "flowdsl/crm-note-add", Input: component.FieldsOf(packet.NoteApproved{}), New: build("flowdsl/crm-note-add"),
			Effect: component.EffectActsAsPerson, DryRunVerb: "add_note", Change: "note_added"},
		// Google Sheets, on a spreadsheet the owner picked. Adding a row
		// writes to the owner's own spreadsheet (U2 in UseCoded/coded's
		// usage classes): reversible by the owner, shown in a dry run first,
		// never the same key twice with a key column.
		{ID: "flowdsl/sheets-read-rows", Input: component.FieldsOf(packet.SheetRowsRequested{}), New: build("flowdsl/sheets-read-rows")},
		{ID: "flowdsl/sheets-append-row", Input: component.FieldsOf(packet.SheetRowRequested{}), New: build("flowdsl/sheets-append-row"),
			Effect: component.EffectWrite, DryRunVerb: "add_row", Change: "row_added", Check: CheckAppendRow},
		// Accounting reads (Xero): read-only, no accounting write exists.
		{ID: "flowdsl/accounting-invoices", Input: component.FieldsOf(packet.AccountingInvoicesRequested{}), New: build("flowdsl/accounting-invoices")},
		{ID: "flowdsl/accounting-bills", Input: component.FieldsOf(packet.AccountingBillsRequested{}), New: build("flowdsl/accounting-bills")},
		{ID: "flowdsl/accounting-contact-find", Input: component.FieldsOf(packet.AccountingContactFindRequested{}), New: build("flowdsl/accounting-contact-find")},
		{ID: "flowdsl/accounting-payments", Input: component.FieldsOf(packet.AccountingPaymentsRequested{}), New: build("flowdsl/accounting-payments")},
		{ID: "flowdsl/file-read", Input: component.FieldsOf(packet.FileReadRequested{}), New: build("flowdsl/file-read")},
		// file-save adds a new file the flow made to the folder its settings
		// name and never replaces one: the flow's own output, like adding a
		// row. file-write writes where the run says, and may replace a file:
		// it acts in the owner's name, behind their OK.
		{ID: "flowdsl/file-save", Input: component.FieldsOf(packet.FileSaveRequested{}), New: build("flowdsl/file-save"),
			Effect: component.EffectWrite, DryRunVerb: "save_file", Change: "file_saved", Check: component.RequireFields("flowdsl/file-save", "name", "content")},
		{ID: "flowdsl/file-write", Input: component.FieldsOf(packet.FileWriteApproved{}), New: build("flowdsl/file-write"),
			Effect: component.EffectActsAsPerson, DryRunVerb: "write_file", Change: "file_written"},
	}}
}

// build makes one fresh handler for id from the host's credentials.
func build(id string) func(*component.Host) (node.NodeHandler, error) {
	return func(h *component.Host) (node.NodeHandler, error) {
		creds, err := component.Need[connect.Credentials](h)
		if err != nil {
			return nil, err
		}
		cursors, _ := component.Lookup[connect.Cursors](h)
		return New(Deps{Credentials: creds, Cursors: cursors})[id], nil
	}
}
