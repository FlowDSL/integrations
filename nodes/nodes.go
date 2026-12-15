// Package nodes holds the FlowDSL node handlers for the manifests in
// ../nodes/*.flowdsl-node.json. Each manifest's runtime.handler names a type
// here (e.g. github.com/flowdsl/integrations/nodes.MailDraft).
//
// Every handler except MailNew is a flowdsl-go node.NodeHandler: the runtime
// calls Init once with the node's settings, then Handle once per input
// packet. A handler resolves its "account" setting through the host's
// connect.Credentials on every call, opens the account's provider, does one
// operation and emits one packet.
//
// MailNew is a source. The host calls MailNew.Poll on its own schedule and
// starts one flow run per email it returns, then commits the cursor once
// those runs are done (see Poll).
//
// Build all of them for a host with New:
//
//	handlers := nodes.New(nodes.Deps{Credentials: vault, Cursors: state})
//	h := handlers["flowdsl/mail-draft"]
package nodes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/calendar"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"

	// Providers register themselves for their account provider name.
	_ "github.com/flowdsl/integrations/gcal"
	_ "github.com/flowdsl/integrations/gmail"
	_ "github.com/flowdsl/integrations/hubspot"
	_ "github.com/flowdsl/integrations/imapsmtp"
	_ "github.com/flowdsl/integrations/magento"
	_ "github.com/flowdsl/integrations/msgraph"
	_ "github.com/flowdsl/integrations/prestashop"
	_ "github.com/flowdsl/integrations/shopify"
	_ "github.com/flowdsl/integrations/woocommerce"
)

// Deps are what the host gives every handler.
type Deps struct {
	// Credentials resolves an account profile id to a usable account.
	Credentials connect.Credentials
	// Cursors holds MailNew's position per account and folder. Only MailNew uses it.
	Cursors connect.Cursors
}

// Handler is a node handler built by New.
type Handler interface {
	node.NodeHandler
	// NodeID is the manifest id, e.g. "flowdsl/mail-draft".
	NodeID() string
}

// New returns every handler in this package, keyed by manifest id.
func New(d Deps) map[string]Handler {
	hs := []Handler{
		&MailNew{deps: d}, &MailListRecent{deps: d}, &MailList{deps: d}, &MailBatch{deps: d}, &MailGetThread{deps: d}, &MailLabel{mailChange{deps: d}}, &MailMove{mailChange{deps: d}},
		&MailDraft{deps: d}, &MailSend{deps: d}, &MailForward{deps: d},
		&CalendarFreeBusy{deps: d}, &CalendarCreateEvent{deps: d}, &CalendarRespond{deps: d}, &CalendarListEvents{deps: d},
		&CalendarFindEvents{deps: d}, &CalendarUpdateEvent{deps: d},
		&ShopOrderLookup{deps: d},
		&ShopOrdersReview{reportNode: reportNode{deps: d}}, &ShopStockLow{reportNode: reportNode{deps: d}},
		&ShopSalesSummary{reportNode{deps: d}}, &ShopReturnsList{reportNode{deps: d}}, &ShopCompanyAccounts{reportNode{deps: d}},
		&TelegramSend{deps: d}, &SlackSend{deps: d}, &TeamsSend{deps: d},
		&ShopShippingDigest{reportNode: reportNode{deps: d}}, &ShopRefundsList{reportNode: reportNode{deps: d}}, &ShopInvoiceLookup{deps: d},
		&ShopSlowMovers{reportNode: reportNode{deps: d}}, &ShopCatalogGaps{reportNode: reportNode{deps: d}}, &ShopCouponCheck{reportNode: reportNode{deps: d}},
		&ShopCartsLeft{reportNode: reportNode{deps: d}}, &ShopOrderPace{reportNode: reportNode{deps: d}},
		&ShopRiskyOrders{shopNode: shopNode{deps: d}}, &ShopProductTexts{shopNode{deps: d}}, &ShopProductImages{shopNode{deps: d}},
		&ShopPricesRead{shopNode{deps: d}}, &ShopOrderCancel{shopNode{deps: d}}, &ShopOrderHold{shopNode{deps: d}},
		&ShopProductTextsUpdate{shopNode{deps: d}}, &ShopImageAltUpdate{shopNode{deps: d}}, &ShopPricesUpdate{shopNode{deps: d}},
		&BillingInvoices{billingNode: billingNode{deps: d}}, &BillingCustomerFind{billingNode: billingNode{deps: d}},
		&BillingPaymentsRecent{billingNode: billingNode{deps: d}}, &BillingRefundsList{billingNode: billingNode{deps: d}}, &BillingDisputesOpen{billingNode: billingNode{deps: d}},
		&BillingPaymentFailures{billingNode: billingNode{deps: d}},
		&CrmContactFind{crmNode{deps: d}}, &CrmCompanyFind{crmNode: crmNode{deps: d}}, &CrmOpenDeals{crmNode: crmNode{deps: d}},
		&CrmContactSave{crmNode{deps: d}}, &CrmNoteAdd{crmNode{deps: d}},
		&SheetsReadRows{deps: d}, &SheetsAppendRow{deps: d},
		&AccountingInvoices{accountingNode: accountingNode{deps: d}}, &AccountingBills{accountingNode: accountingNode{deps: d}},
		&AccountingContactFind{accountingNode: accountingNode{deps: d}}, &AccountingPayments{accountingNode: accountingNode{deps: d}},
		&FileNew{deps: d}, &FileRead{deps: d}, &FileSave{deps: d}, &FileWrite{deps: d},
	}
	out := make(map[string]Handler, len(hs))
	for _, h := range hs {
		out[h.NodeID()] = h
	}
	return out
}

// account reads the required "account" setting: the id of the profile the
// host keeps for the connected mailbox or calendar.
func account(s node.Settings) (string, error) {
	id, ok := s.GetString("account")
	if !ok || id == "" {
		return "", node.NewNodeError(node.ErrCodeValidation, `setting "account" is required: pick a connected account`, nil)
	}
	return id, nil
}

func intSetting(s node.Settings, key string, def, min, max int) (int, error) {
	v, ok := s.GetInt(key)
	if !ok {
		if s.Has(key) {
			return 0, node.NewNodeError(node.ErrCodeValidation, fmt.Sprintf("setting %q must be a whole number", key), nil)
		}
		return def, nil
	}
	if int(v) < min || int(v) > max {
		return 0, node.NewNodeError(node.ErrCodeValidation, fmt.Sprintf("setting %q must be between %d and %d", key, min, max), nil)
	}
	return int(v), nil
}

func boolSetting(s node.Settings, key string, def bool) bool {
	if v, ok := s.GetBool(key); ok {
		return v
	}
	return def
}

// decode reads the packet on port into a typed packet. Unknown fields are
// rejected: the packet schemas don't allow them, and a typo would otherwise
// silently drop a value.
func decode[T any](in node.NodeInput, port string) (T, error) {
	var v T
	p, err := in.Packet(port)
	if err != nil || p == nil {
		return v, node.NewNodeError(node.ErrCodeInputMissing, "no packet on input "+port, err)
	}
	raw, err := json.Marshal(p.Data())
	if err != nil {
		return v, node.NewNodeError(node.ErrCodeValidation, "input "+port+" is not JSON", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, node.NewNodeError(node.ErrCodeValidation, "input "+port+" does not match the "+port+" packet: "+err.Error(), err)
	}
	return v, nil
}

// emit turns a typed packet into the output on port.
func emit(port string, v any) (node.NodeOutput, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodePermanent, "encode "+port, err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodePermanent, "encode "+port, err)
	}
	return node.NodeOutput{}.SendMap(port, m), nil
}

func required(port string, fields map[string]string) error {
	for name, v := range fields {
		if v == "" {
			return node.NewNodeError(node.ErrCodeValidation, fmt.Sprintf("input %s: %s is required", port, name), nil)
		}
	}
	return nil
}

// resolve gets the account and tells the host when it can't be used.
func resolve(ctx context.Context, d Deps, profileID string) (connect.Account, error) {
	if d.Credentials == nil {
		return connect.Account{}, node.NewNodeError(node.ErrCodePermanent, "host has no credentials store", nil)
	}
	a, err := d.Credentials.Account(ctx, profileID)
	if err != nil {
		return connect.Account{}, classify(ctx, d, profileID, err)
	}
	return a, nil
}

// classify turns a provider or host error into a FlowDSL node error, so the
// runtime knows whether to retry. Unknown errors are permanent: retrying a
// bug forever helps nobody.
func classify(ctx context.Context, d Deps, profileID string, err error) error {
	var ne *node.NodeError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &ne):
		return ne
	case errors.Is(err, connect.ErrNeedsReconnect):
		if d.Credentials != nil {
			_ = d.Credentials.Invalid(ctx, profileID, err)
		}
		return node.NewNodeError(node.ErrCodePermanent, "the account needs connecting again", err)
	case errors.Is(err, connect.ErrNotApproved):
		return node.NewNodeError(node.ErrCodePermanent, "refused: the owner has not approved this", err)
	case errors.As(err, new(*calendar.InvalidError)), errors.As(err, new(*calendar.NotOwnedError)):
		return node.NewNodeError(node.ErrCodeValidation, err.Error(), err)
	case errors.Is(err, mail.ErrNoReplyRecipient):
		return node.NewNodeError(node.ErrCodeValidation, "input DraftRequested: no to, and the original has no Reply-To or sender", err)
	case errors.Is(err, context.DeadlineExceeded):
		return node.NewNodeError(node.ErrCodeTimeout, "timed out", err)
	case errors.Is(err, context.Canceled):
		return node.NewNodeError(node.ErrCodeTemporary, "cancelled", err)
	}
	var rl interface{ RateLimited() bool }
	if errors.As(err, &rl) && rl.RateLimited() {
		return node.NewNodeError(node.ErrCodeRateLimited, "the provider is throttling requests", err)
	}
	// Network errors first: net.Error also has Temporary(), which is false
	// for e.g. a refused connection that will work a minute later.
	var netErr net.Error
	if errors.As(err, &netErr) {
		return node.NewNodeError(node.ErrCodeTemporary, "network error", err)
	}
	var tmp interface{ Temporary() bool }
	if errors.As(err, &tmp) {
		if tmp.Temporary() {
			return node.NewNodeError(node.ErrCodeTemporary, "the provider failed; try again", err)
		}
		return node.NewNodeError(node.ErrCodePermanent, err.Error(), err)
	}
	return node.NewNodeError(node.ErrCodePermanent, err.Error(), err)
}

// errNotAPacketNode is what MailNew.Handle returns: sources are driven by the host.
var errNotAPacketNode = node.NewNodeError(node.ErrCodePermanent, "flowdsl/mail-new is a source: the host calls Poll and starts one run per email", nil)
