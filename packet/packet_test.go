package packet

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// Every packet schema has a Go type with exactly the same top-level fields,
// and the same required fields (required = json tag without omitempty).
var types = map[string]any{
	"EmailReceived": EmailReceived{}, "MailThread": MailThread{},
	"RecentMailRequested": RecentMailRequested{}, "RecentMail": RecentMail{},
	"MailListRequested": MailListRequested{}, "MailList": MailList{}, "MailBatchRequested": MailBatchRequested{}, "MailBatchDone": MailBatchDone{},
	"MailChangeRequested": MailChangeRequested{}, "MailChanged": MailChanged{},
	"DraftRequested": DraftRequested{}, "DraftSaved": DraftSaved{},
	"DraftApproved": DraftApproved{}, "ForwardApproved": ForwardApproved{},
	"MailSent": MailSent{}, "TimeRange": TimeRange{}, "BusySlots": BusySlots{}, "CalendarEvents": CalendarEvents{},
	"EventRequested": EventRequested{}, "EventApproved": EventApproved{}, "EventCreated": EventCreated{},
	"EventResponseApproved": EventResponseApproved{}, "EventResponded": EventResponded{},
	"EventGroupsRequested": EventGroupsRequested{}, "EventsFound": EventsFound{}, "EventUpdateApproved": EventUpdateApproved{}, "EventUpdated": EventUpdated{},
	"OrderLookupRequested": OrderLookupRequested{}, "OrderLookup": OrderLookup{},
	"ShopReportRequested": ShopReportRequested{}, "OrdersToReview": OrdersToReview{}, "LowStock": LowStock{},
	"SalesSummary": SalesSummary{}, "ReturnsToReview": ReturnsToReview{}, "CompanyAccounts": CompanyAccounts{},
	"ChatMessageRequested": ChatMessageRequested{}, "ChatMessageSent": ChatMessageSent{},
	"ShippingDigest": ShippingDigest{}, "RefundsToMake": RefundsToMake{}, "InvoiceLookup": InvoiceLookup{}, "SlowMovers": SlowMovers{},
	"CatalogGaps": CatalogGaps{}, "CouponReport": CouponReport{}, "CartsLeft": CartsLeft{}, "OrderPace": OrderPace{},
	"RiskyOrders": RiskyOrders{}, "ProductsRequested": ProductsRequested{}, "ProductTexts": ProductTexts{}, "ProductImages": ProductImages{},
	"PricesRequested": PricesRequested{}, "Prices": Prices{}, "OrderCancelApproved": OrderCancelApproved{}, "OrderCancelResult": OrderCancelResult{},
	"OrderHoldApproved": OrderHoldApproved{}, "OrderHoldResult": OrderHoldResult{}, "ProductTextsApproved": ProductTextsApproved{}, "ProductTextsSaved": ProductTextsSaved{},
	"ImageAltApproved": ImageAltApproved{}, "ImageAltSaved": ImageAltSaved{}, "PriceChangesApproved": PriceChangesApproved{}, "PricesUpdated": PricesUpdated{},
	// Accounting reads (accounting.go).
	"AccountingInvoicesRequested": AccountingInvoicesRequested{}, "AccountingInvoices": AccountingInvoices{}, "AccountingBillsRequested": AccountingBillsRequested{},
	"AccountingBills": AccountingBills{}, "AccountingContactFindRequested": AccountingContactFindRequested{}, "AccountingContactsFound": AccountingContactsFound{},
	"AccountingPaymentsRequested": AccountingPaymentsRequested{}, "AccountingPayments": AccountingPayments{},
	// Billing reads (billing.go).
	"InvoicesRequested": InvoicesRequested{}, "Invoices": Invoices{}, "CustomerFindRequested": CustomerFindRequested{}, "CustomersFound": CustomersFound{},
	"PaymentsRequested": PaymentsRequested{}, "Payments": Payments{}, "BillingPeriodRequested": BillingPeriodRequested{}, "Refunds": Refunds{}, "OpenDisputes": OpenDisputes{}, "PaymentFailures": PaymentFailures{},
	"ContactLookupRequested": ContactLookupRequested{}, "ContactLookup": ContactLookup{}, "CompanyLookupRequested": CompanyLookupRequested{},
	"CompanyLookup": CompanyLookup{}, "OpenDealsRequested": OpenDealsRequested{}, "OpenDeals": OpenDeals{},
	"ContactSaveApproved": ContactSaveApproved{}, "ContactSaved": ContactSaved{}, "NoteApproved": NoteApproved{}, "NoteAdded": NoteAdded{},
	"SheetRowsRequested": SheetRowsRequested{}, "SheetRows": SheetRows{}, "SheetRowRequested": SheetRowRequested{}, "SheetRowAdded": SheetRowAdded{},
	"FileAdded": FileAdded{}, "FileReadRequested": FileReadRequested{}, "FileRead": FileRead{}, "FileSaveRequested": FileSaveRequested{},
	"FileSaved": FileSaved{}, "FileWriteApproved": FileWriteApproved{}, "FileWritten": FileWritten{},
}

func TestPacketsMatchSchemas(t *testing.T) {
	files, err := filepath.Glob("../packets/*.schema.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no packet schemas found: %v", err)
	}
	seen := map[string]bool{}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".schema.json")
		seen[name] = true
		typ, ok := types[name]
		if !ok {
			t.Errorf("%s: no Go type", name)
			continue
		}
		var s struct {
			Required   []string                   `json:"required"`
			Properties map[string]json.RawMessage `json:"properties"`
		}
		raw, _ := os.ReadFile(f)
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		fields, required := tags(reflect.TypeOf(typ))
		if got, want := keys(fields), keys(s.Properties); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: Go fields %v, schema properties %v", name, got, want)
		}
		sort.Strings(s.Required)
		if !reflect.DeepEqual(required, s.Required) {
			t.Errorf("%s: Go required %v, schema required %v", name, required, s.Required)
		}
	}
	for name := range types {
		if !seen[name] {
			t.Errorf("%s: Go type without a schema", name)
		}
	}
}

func tags(t reflect.Type) (map[string]bool, []string) {
	fields := map[string]bool{}
	var required []string
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("json")
		name, opts, _ := strings.Cut(tag, ",")
		fields[name] = true
		if !strings.Contains(opts, "omitempty") {
			required = append(required, name)
		}
	}
	sort.Strings(required)
	return fields, required
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
