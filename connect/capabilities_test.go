package connect

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestEveryManifestHasANeed(t *testing.T) {
	files, _ := filepath.Glob("../nodes/*.flowdsl-node.json")
	if len(files) == 0 {
		t.Fatal("no manifests")
	}
	for _, f := range files {
		raw, _ := os.ReadFile(f)
		var m struct {
			ID       string `json:"id"`
			Settings struct {
				Properties struct {
					Account struct {
						Kind string `json:"x-profile-kind"`
					} `json:"account"`
				} `json:"properties"`
			} `json:"settingsSchema"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		n, ok := NodeNeeds[m.ID]
		if !ok {
			t.Errorf("%s: not in NodeNeeds", m.ID)
			continue
		}
		if n.Kind != m.Settings.Properties.Account.Kind {
			t.Errorf("%s: NodeNeeds kind %s, manifest account is %s", m.ID, n.Kind, m.Settings.Properties.Account.Kind)
		}
	}
	if len(NodeNeeds) != len(files) {
		t.Errorf("%d NodeNeeds for %d manifests", len(NodeNeeds), len(files))
	}
}

func TestNeedsForAndCovers(t *testing.T) {
	needs, unknown := NeedsFor("flowdsl/mail-new", "flowdsl/mail-label", "flowdsl/mail-forward", "flowdsl/mail-get-thread", "flowdsl/nope")
	if !reflect.DeepEqual(needs, map[string][]string{KindMail: {CapLabel, CapRead, CapSend}}) || !reflect.DeepEqual(unknown, []string{"flowdsl/nope"}) {
		t.Fatalf("NeedsFor = %v %v", needs, unknown)
	}
	ms := Providers[Microsoft365]
	if m := ms.Covers(KindMail, needs[KindMail]); len(m) != 0 {
		t.Errorf("microsoft-365 misses %v", m)
	}
	p := ProviderInfo{Offers: map[string][]string{KindMail: {CapRead}}}
	if m := p.Covers(KindMail, []string{CapRead, CapSend}); !reflect.DeepEqual(m, []string{CapSend}) {
		t.Errorf("Covers = %v", m)
	}
	if m := p.Covers(KindCalendar, []string{CapWrite}); !reflect.DeepEqual(m, []string{CapWrite}) {
		t.Errorf("a kind the provider doesn't offer: %v", m)
	}
	for name, p := range Providers {
		if p.Name != name || p.Title == "" || len(p.Offers)+len(p.Pending) == 0 {
			t.Errorf("Providers[%s] is incomplete: %+v", name, p)
		}
	}
}

// File stores are offered only when a host turns them on (WithPending), and
// then for every file-store word.
func TestFileStoresArePendingOnly(t *testing.T) {
	all := []string{CapFileRead, CapList, CapSave, CapWrite}
	for _, name := range []string{SFTP, S3} {
		p := Providers[name]
		if m := p.Covers(KindFileStore, all); !reflect.DeepEqual(m, all) {
			t.Errorf("%s offers file-store words before a host turns them on: missing = %v", name, m)
		}
		if m := p.WithPending().Covers(KindFileStore, all); len(m) != 0 {
			t.Errorf("%s with pending misses %v", name, m)
		}
	}
}

func TestGoogleCalendarIsFreeBusyOnly(t *testing.T) {
	g := Providers[Google]
	if m := g.Covers(KindCalendar, []string{CapFreeBusy}); len(m) != 0 {
		t.Errorf("google misses %v on a calendar-account", m)
	}
	if m := g.Covers(KindCalendar, []string{CapWrite, CapSend}); !reflect.DeepEqual(m, []string{CapWrite, CapSend}) {
		t.Errorf("google must not offer calendar write or send until gcal builds them: missing = %v", m)
	}
}

func TestShopsOfferOrdersOnly(t *testing.T) {
	for _, p := range []string{WooCommerce, Shopify, Magento} {
		info := Providers[p]
		if info.OAuth || len(info.Kinds()) != 1 || info.Kinds()[0] != KindShop {
			t.Errorf("%s: %+v", p, info)
		}
		if m := info.Covers(KindShop, []string{CapOrders}); len(m) != 0 {
			t.Errorf("%s misses %v", p, m)
		}
		if m := info.Covers(KindMail, []string{CapRead}); len(m) == 0 {
			t.Errorf("%s offers mail", p)
		}
	}
	needs, unknown := NeedsFor("flowdsl/shop-order-lookup", "flowdsl/mail-new")
	if len(unknown) != 0 || len(needs[KindShop]) != 1 || needs[KindShop][0] != CapOrders {
		t.Errorf("needs %v unknown %v", needs, unknown)
	}
}

func TestPrestaShopOffersOrdersAndReports(t *testing.T) {
	info := Providers[PrestaShop]
	if info.OAuth || len(info.Kinds()) != 1 || info.Kinds()[0] != KindShop {
		t.Fatalf("%+v", info)
	}
	if m := info.Covers(KindShop, []string{CapOrders, CapReports}); len(m) != 0 {
		t.Errorf("misses %v", m)
	}
	for _, p := range []string{WooCommerce, Shopify} {
		if m := Providers[p].Covers(KindShop, []string{CapReports}); len(m) == 0 {
			t.Errorf("%s offers reports it has not built", p)
		}
	}
}

func TestGoogleCalendarWriteIsPendingReview(t *testing.T) {
	g := Providers[Google]
	if m := g.Covers(KindCalendar, []string{CapWrite}); len(m) != 1 {
		t.Fatalf("write offered before Google's review: missing = %v", m)
	}
	on := g.WithPending()
	if m := on.Covers(KindCalendar, []string{CapFreeBusy, CapWrite}); len(m) != 0 {
		t.Errorf("with pending: missing %v", m)
	}
	if m := on.Covers(KindCalendar, []string{CapSend}); len(m) != 1 {
		t.Errorf("answering invitations is not built for Google: missing = %v", m)
	}
	if len(Providers[Google].Offers[KindCalendar]) != 1 {
		t.Error("WithPending changed the shared table")
	}
	if ms := Providers[Telegram]; !reflect.DeepEqual(ms.WithPending(), ms) {
		t.Error("a provider without pending capabilities changed")
	}
}

func TestStripeReadsBillingOnly(t *testing.T) {
	p := Providers[Stripe]
	if p.OAuth || OAuthKind(KindBilling) || len(p.Offers) != 1 || len(p.Pending) != 0 {
		t.Fatalf("%+v", p)
	}
	if got := p.Offers[KindBilling]; len(got) != 1 || got[0] != CapBilling {
		t.Errorf("offers %v", got)
	}
	for id, n := range NodeNeeds {
		if n.Kind == KindBilling && n.Capability != CapBilling {
			t.Errorf("%s needs %s: there is no billing write", id, n.Capability)
		}
	}
}

func TestHubSpotOffersTheCRMWords(t *testing.T) {
	p := Providers[HubSpot]
	if p.OAuth || len(p.Kinds()) != 1 || p.Kinds()[0] != KindCRM {
		t.Fatalf("hubspot = %+v", p)
	}
	needs, unknown := NeedsFor("flowdsl/crm-contact-find", "flowdsl/crm-note-add")
	if len(unknown) != 0 || len(p.Covers(KindCRM, needs[KindCRM])) != 0 {
		t.Errorf("needs %v unknown %v", needs, unknown)
	}
	if OAuthKind(KindCRM) {
		t.Error("a crm-account takes a key, not a sign-in")
	}
}

// Teams waits for the host's publisher verification: Microsoft 365 offers
// chat only with WithPending, and its kinds stay mail and calendar.
func TestTeamsIsPending(t *testing.T) {
	ms := Providers[Microsoft365]
	if m := ms.Covers(KindChat, []string{CapNotify}); len(m) != 1 {
		t.Fatalf("Teams offered before the host turns it on: missing %v", m)
	}
	if !reflect.DeepEqual(ms.Kinds(), []string{KindCalendar, KindMail}) {
		t.Fatalf("kinds %v", ms.Kinds())
	}
	if m := ms.WithPending().Covers(KindChat, []string{CapNotify}); len(m) != 0 {
		t.Fatalf("with pending: missing %v", m)
	}
	if Implements(Microsoft365, "flowdsl/telegram-send") || !Implements(Microsoft365, "flowdsl/teams-send") || !Implements(Slack, "flowdsl/slack-send") || !Implements(Google, "flowdsl/mail-new") {
		t.Fatal("Implements")
	}
}

func TestReadingEventsIsPendingOnGoogleAndOfferedOnOutlook(t *testing.T) {
	if NodeNeeds["flowdsl/calendar-list-events"] != (Need{KindCalendar, CapEvents}) {
		t.Fatalf("need %+v", NodeNeeds["flowdsl/calendar-list-events"])
	}
	g := Providers[Google]
	if m := g.Covers(KindCalendar, []string{CapEvents}); len(m) != 1 {
		t.Errorf("Google offers reading events before its review of calendar.events.readonly: missing = %v", m)
	}
	if m := g.WithPending().Covers(KindCalendar, []string{CapFreeBusy, CapEvents}); len(m) != 0 {
		t.Errorf("Google with pending: missing %v", m)
	}
	if m := Providers[Microsoft365].Covers(KindCalendar, []string{CapEvents}); len(m) != 0 {
		t.Errorf("Outlook: missing %v", m)
	}
	if m := Providers[IMAPSMTP].Covers(KindCalendar, []string{CapEvents}); len(m) != 1 {
		t.Errorf("IMAP has no calendar: %v", m)
	}
}

func TestGoogleSheetsIsPendingAndOnItsOwnAccount(t *testing.T) {
	g := Providers[Google]
	if m := g.Covers(KindSpreadsheet, []string{CapRows}); len(m) != 1 {
		t.Fatalf("Sheets offered before a host turns it on: missing = %v", m)
	}
	if !g.SignsInFor(KindSpreadsheet) || Providers[Microsoft365].SignsInFor(KindSpreadsheet) || Providers[IMAPSMTP].SignsInFor(KindSpreadsheet) {
		t.Error("only Google signs in for a spreadsheet-account")
	}
	if !OAuthKind(KindSpreadsheet) {
		t.Error("a spreadsheet-account is signed in to: it needs scopes")
	}
	// Mail and calendar accounts never carry the Sheets capabilities.
	for _, k := range []string{KindMail, KindCalendar} {
		if m := g.WithPending().Covers(k, []string{CapRows}); len(m) != 1 {
			t.Errorf("%s offers rows", k)
		}
	}
	needs, _ := NeedsFor("flowdsl/sheets-read-rows", "flowdsl/sheets-append-row", "flowdsl/mail-new")
	if !reflect.DeepEqual(needs[KindSpreadsheet], []string{CapRows, CapRowsAppend}) || !reflect.DeepEqual(needs[KindMail], []string{CapRead}) {
		t.Errorf("needs %v", needs)
	}
}

func TestWithPendingForTurnsOnOnlyWhatItNames(t *testing.T) {
	g := Providers[Google]
	read := g.WithPendingFor(KindSpreadsheet, CapRows)
	if m := read.Covers(KindSpreadsheet, []string{CapRows}); len(m) != 0 {
		t.Errorf("rows not offered: %v", m)
	}
	if m := read.Covers(KindSpreadsheet, []string{CapRowsAppend}); len(m) != 1 {
		t.Errorf("rows-append offered without being named")
	}
	if m := read.Covers(KindCalendar, []string{CapWrite}); len(m) != 1 {
		t.Errorf("turning on Sheets turned on adding calendar events")
	}
	if !reflect.DeepEqual(read.Pending[KindCalendar], []string{CapWrite, CapEvents}) || !reflect.DeepEqual(read.Pending[KindSpreadsheet], []string{CapRowsAppend}) {
		t.Errorf("pending left %v", read.Pending)
	}
	both := g.WithPendingFor(KindSpreadsheet, CapRows, CapRowsAppend, CapSend)
	if m := both.Covers(KindSpreadsheet, []string{CapRows, CapRowsAppend}); len(m) != 0 {
		t.Errorf("missing %v", m)
	}
	if _, left := both.Pending[KindSpreadsheet]; left {
		t.Errorf("nothing of Sheets should stay pending: %v", both.Pending)
	}
	if !reflect.DeepEqual(g.WithPendingFor(KindSpreadsheet, CapSend), g) {
		t.Error("a capability that is not pending changed the provider")
	}
	if _, offered := Providers[Google].Offers[KindSpreadsheet]; offered {
		t.Error("WithPendingFor changed the shared table")
	}
}

// Xero offers nothing until a host turns it on, signs in only for an
// accounting-account, and has no write word.
func TestXeroIsPendingReadOnlyAccounting(t *testing.T) {
	x := Providers[Xero]
	if !x.OAuth || len(x.Offers) != 0 {
		t.Fatalf("xero offered before a host turns it on: %+v", x.Offers)
	}
	if !x.SignsInFor(KindAccounting) || x.SignsInFor(KindMail) || x.SignsInFor(KindBilling) {
		t.Error("xero signs in for an accounting-account only")
	}
	if !OAuthKind(KindAccounting) {
		t.Error("an accounting-account is signed in to: it needs scopes")
	}
	on := x.WithPendingFor(KindAccounting, CapInvoices, CapBills, CapContacts, CapPayments)
	if m := on.Covers(KindAccounting, []string{CapInvoices, CapBills, CapContacts, CapPayments}); len(m) != 0 {
		t.Errorf("turned on, still missing %v", m)
	}
	for id, n := range NodeNeeds {
		if n.Kind == KindAccounting && strings.HasSuffix(n.Capability, "-write") {
			t.Errorf("%s writes the books", id)
		}
	}
	needs, _ := NeedsFor("flowdsl/accounting-invoices", "flowdsl/accounting-payments")
	if !reflect.DeepEqual(needs[KindAccounting], []string{CapInvoices, CapPayments}) {
		t.Errorf("needs %v", needs)
	}
}

func TestFindingAndChangingAFlowsEventsNeedsWrite(t *testing.T) {
	for _, id := range []string{"flowdsl/calendar-find-events", "flowdsl/calendar-update-event"} {
		if NodeNeeds[id] != (Need{KindCalendar, CapWrite}) {
			t.Fatalf("%s needs %+v", id, NodeNeeds[id])
		}
	}
	// Like adding events: offered on Outlook, Pending on Google until it
	// reviews calendar.events.
	if m := Providers[Microsoft365].Covers(KindCalendar, []string{CapWrite}); len(m) != 0 {
		t.Errorf("Outlook: missing %v", m)
	}
	if m := Providers[Google].Covers(KindCalendar, []string{CapWrite}); len(m) != 1 {
		t.Errorf("Google offers write before its review: missing = %v", m)
	}
}
