package hubspot

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/crm"
	"github.com/flowdsl/integrations/packet"
)

var ctx = context.Background()

func str(s string) *string { return &s }

func TestNewRefusesOtherProvidersAndBadAddresses(t *testing.T) {
	if _, err := New(connect.Account{Provider: connect.Shopify, AccessToken: "x"}); err == nil {
		t.Error("shopify account accepted")
	}
	if _, err := New(connect.Account{Provider: connect.HubSpot}); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("no key: %v", err)
	}
	if _, err := New(connect.Account{Provider: connect.HubSpot, AccessToken: "k", APIURL: "http://api.hubapi.com"}); err == nil {
		t.Error("http API address accepted")
	}
	c, err := New(connect.Account{Provider: connect.HubSpot, AccessToken: testToken})
	if err != nil || c.base != DefaultAPIURL || c.region != "eu1" {
		t.Errorf("defaults: %v %+v", err, c)
	}
}

func TestRegionAndRecordLinks(t *testing.T) {
	for tok, want := range map[string]string{"pat-na1-abc": "na1", "pat-eu1-abc": "eu1", "pat-na2-x": "na2", "abc": "", "pat-": ""} {
		if got := RegionOf(tok); got != want {
			t.Errorf("RegionOf(%q) = %q, want %q", tok, got, want)
		}
	}
	for r, want := range map[string]string{"": "app.hubspot.com", "na1": "app.hubspot.com", "eu1": "app-eu1.hubspot.com", "evil.com/": "app.hubspot.com"} {
		if got := AppHost(r); got != want {
			t.Errorf("AppHost(%q) = %q", r, got)
		}
	}
	c := &Client{accountID: "4242", region: "eu1"}
	if got := c.recordURL("0-1", "101"); got != "https://app-eu1.hubspot.com/contacts/4242/record/0-1/101" {
		t.Errorf("recordURL = %s", got)
	}
	if (&Client{}).recordURL("0-1", "101") != "" {
		t.Error("link without an account id")
	}
}

func TestContactReadsOnlyTheNamedFields(t *testing.T) {
	f := newFakeHub()
	c := client(t, f)
	out, err := crm.FindContact(ctx, c, packet.ContactLookupRequested{Email: " Ada@Mail.Example "})
	if err != nil || !out.Found {
		t.Fatalf("find: %+v %v", out, err)
	}
	ct := out.Contact
	if ct.ID != "101" || ct.FirstName != "Ada" || ct.Company != "Analytical Ltd" || ct.LeadStatus != "NEW" || ct.URL == "" {
		t.Errorf("contact = %+v", ct)
	}
	// Asked by the email property, with the fixed list: never phone or address.
	if want := "GET /crm/v3/objects/contacts/ada@mail.example"; f.requests[0] != want {
		t.Errorf("request %s, want %s", f.requests[0], want)
	}
	if strings.Contains(f.bodies[0], "phone") {
		t.Error("phone asked for")
	}
	missing, err := crm.FindContact(ctx, c, packet.ContactLookupRequested{Email: "nobody@mail.example"})
	if err != nil || missing.Found || missing.Contact != nil {
		t.Errorf("unknown email: %+v %v", missing, err)
	}
	if _, err := crm.FindContact(ctx, c, packet.ContactLookupRequested{Email: "not an email"}); !isInvalid(err) {
		t.Errorf("bad email: %v", err)
	}
}

func TestContactPropertiesAskedForAreTheFixedList(t *testing.T) {
	for _, p := range contactRead {
		if strings.Contains(p, "phone") || strings.Contains(p, "address") || strings.Contains(p, "note") {
			t.Errorf("contact read asks for %s", p)
		}
	}
}

func TestCompaniesByDomain(t *testing.T) {
	f := newFakeHub()
	c := client(t, f)
	one, err := crm.FindCompanies(ctx, c, packet.CompanyLookupRequested{Email: "ada@analytical.example"}, 3)
	if err != nil || one.Match != packet.MatchOne || one.Companies[0].Name != "Analytical Ltd" || one.Domain != "analytical.example" {
		t.Fatalf("one: %+v %v", one, err)
	}
	if strings.Contains(f.bodies[0], "annualrevenue") {
		t.Error("asked for more than name, domain, industry, stage")
	}
	two, _ := crm.FindCompanies(ctx, c, packet.CompanyLookupRequested{Domain: "https://www.twins.example/about"}, 3)
	if two.Match != packet.MatchSeveral || len(two.Companies) != 2 {
		t.Errorf("several: %+v", two)
	}
	capped, _ := crm.FindCompanies(ctx, c, packet.CompanyLookupRequested{Domain: "twins.example"}, 1)
	if capped.Match != packet.MatchSeveral || len(capped.Companies) != 1 || !capped.Truncated {
		t.Errorf("capped: %+v", capped)
	}
	none, _ := crm.FindCompanies(ctx, c, packet.CompanyLookupRequested{Domain: "nothing.example"}, 3)
	if none.Match != packet.MatchNone || none.Companies == nil {
		t.Errorf("none: %+v", none)
	}
	n := len(f.requests)
	personal, err := crm.FindCompanies(ctx, c, packet.CompanyLookupRequested{Email: "someone@gmail.com"}, 3)
	if err != nil || personal.Match != packet.MatchPersonalDomain || len(f.requests) != n {
		t.Errorf("personal domain looked up: %+v %v", personal, err)
	}
}

func TestOpenDealsKeepsOpenOnesSoonestFirst(t *testing.T) {
	f := newFakeHub()
	c := client(t, f)
	out, err := crm.ListOpenDeals(ctx, c, packet.OpenDealsRequested{ContactID: "101"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range out.Deals {
		names = append(names, d.Name)
	}
	// 302 (closed won) and 304 (closed lost) dropped by the pipeline's
	// isClosed; 303 sits in a pipeline the API did not list, so its own
	// hs_is_closed decides. 301 closes first.
	if !slices.Equal(names, []string{"Ada: 20 licences", "Ada: pilot"}) {
		t.Fatalf("deals = %v", names)
	}
	d := out.Deals[0]
	if d.StageLabel != "Appointment scheduled" || d.PipelineLabel != "Sales Pipeline" || d.Amount != "1200.50" || d.Currency != "EUR" || d.CloseDate == nil || d.URL == "" {
		t.Errorf("deal = %+v", d)
	}
	if out.Deals[1].CloseDate == nil || out.Deals[1].CloseDate.Year() != 2027 {
		t.Errorf("millisecond close date: %+v", out.Deals[1].CloseDate)
	}
	for _, b := range f.bodies {
		if strings.Contains(b, "description") {
			t.Error("deal description asked for")
		}
	}
	capped, _ := crm.ListOpenDeals(ctx, c, packet.OpenDealsRequested{ContactID: "101"}, 1)
	if len(capped.Deals) != 1 || !capped.Truncated {
		t.Errorf("capped = %+v", capped)
	}
	// Pipelines are read once per client.
	if n := count(f.requests, "GET /crm/v3/pipelines/deals"); n != 1 {
		t.Errorf("pipelines read %d times", n)
	}
	empty, err := crm.ListOpenDeals(ctx, c, packet.OpenDealsRequested{ContactID: "102"}, 10)
	if err != nil || len(empty.Deals) != 0 || empty.Deals == nil {
		t.Errorf("no deals: %+v %v", empty, err)
	}
	if _, err := crm.ListOpenDeals(ctx, c, packet.OpenDealsRequested{ContactID: "999"}, 10); !errors.Is(err, crm.ErrNotFound) {
		t.Errorf("unknown contact: %v", err)
	}
	if _, err := crm.ListOpenDeals(ctx, c, packet.OpenDealsRequested{ContactID: "../x"}, 10); !isInvalid(err) {
		t.Errorf("bad id: %v", err)
	}
}

func approval() packet.Approval {
	return packet.Approval{By: "owner-1", At: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}
}

func TestSaveContactCreatesThenIsUnchanged(t *testing.T) {
	f := newFakeHub()
	c := client(t, f)
	req := packet.ContactSaveApproved{Email: "new@mail.example", Fields: packet.ContactFields{FirstName: str("Nia"), Company: str("Example Co")}, Approval: approval(), IdempotencyKey: "run-1:new"}
	out, err := crm.SaveContact(ctx, c, req)
	if err != nil || out.Outcome != packet.ContactCreated || out.ContactID == "" || !slices.Equal(out.Changed, []string{"company", "firstName"}) {
		t.Fatalf("create: %+v %v", out, err)
	}
	created := f.contacts[out.ContactID]
	if created["email"] != "new@mail.example" || created["firstname"] != "Nia" || created["company"] != "Example Co" || len(created) != 3 {
		t.Errorf("created with %v", created)
	}
	again, err := crm.SaveContact(ctx, c, req)
	if err != nil || again.Outcome != packet.ContactUnchanged || again.ContactID != out.ContactID {
		t.Errorf("retry: %+v %v", again, err)
	}
	if count(f.requests, "POST /crm/v3/objects/contacts") != 1 {
		t.Error("created twice")
	}
}

func TestSaveContactAfterACreateTheReadMissed(t *testing.T) {
	f := newFakeHub()
	c := client(t, f)
	// The direct read misses once (as if the first try's create had not
	// shown yet); the create answers 409 with the existing id.
	f.failOnce("GET /crm/v3/objects/contacts/", 404, `{"status":"error","category":"OBJECT_NOT_FOUND"}`, nil)
	out, err := crm.SaveContact(ctx, c, packet.ContactSaveApproved{Email: "grace@mail.example", Fields: packet.ContactFields{LastName: str("Hopper")}, Approval: approval(), IdempotencyKey: "run-2:grace"})
	if err != nil || out.Outcome != packet.ContactUpdated || out.ContactID != "102" || f.contacts["102"]["lastname"] != "Hopper" {
		t.Fatalf("409 path: %+v %v", out, err)
	}
}

func TestSaveContactComparesWithWhatTheOwnerSaw(t *testing.T) {
	f := newFakeHub()
	c := client(t, f)
	// The owner saw "Engineer" and approved "Lead engineer".
	ok, err := crm.SaveContact(ctx, c, packet.ContactSaveApproved{Email: "ada@mail.example",
		Fields: packet.ContactFields{JobTitle: str("Lead engineer"), LifecycleStage: str("OPPORTUNITY")},
		Was:    &packet.ContactFields{JobTitle: str("Engineer"), LifecycleStage: str("lead")}, Approval: approval(), IdempotencyKey: "run-3:ada"})
	if err != nil || ok.Outcome != packet.ContactUpdated || !slices.Equal(ok.Changed, []string{"jobTitle", "lifecycleStage"}) {
		t.Fatalf("update: %+v %v", ok, err)
	}
	if f.contacts["101"]["jobtitle"] != "Lead engineer" || f.contacts["101"]["phone"] == "" {
		t.Errorf("after update: %v", f.contacts["101"])
	}
	// Someone changed it since: nothing saved.
	f.contacts["101"]["jobtitle"] = "CTO"
	n := count(f.requests, "PATCH /crm/v3/objects/contacts/101")
	cf, err := crm.SaveContact(ctx, c, packet.ContactSaveApproved{Email: "ada@mail.example",
		Fields: packet.ContactFields{JobTitle: str("Head of engineering"), FirstName: str("Augusta")},
		Was:    &packet.ContactFields{JobTitle: str("Lead engineer"), FirstName: str("Ada")}, Approval: approval(), IdempotencyKey: "run-4:ada"})
	if err != nil || cf.Outcome != packet.ContactConflict || cf.Reason != packet.ConflictChangedSinceOK || !slices.Equal(cf.Conflicts, []string{"jobTitle"}) {
		t.Errorf("conflict: %+v %v", cf, err)
	}
	if count(f.requests, "PATCH /crm/v3/objects/contacts/101") != n || f.contacts["101"]["firstname"] != "Ada" {
		t.Error("a conflict saved something")
	}
	// A field the owner did not see is only filled in when empty.
	ne, _ := crm.SaveContact(ctx, c, packet.ContactSaveApproved{Email: "ada@mail.example",
		Fields: packet.ContactFields{Company: str("Other Ltd")}, Was: &packet.ContactFields{}, Approval: approval(), IdempotencyKey: "run-5:ada"})
	if ne.Outcome != packet.ContactConflict || ne.Reason != packet.ConflictNotEmpty {
		t.Errorf("not empty: %+v", ne)
	}
	fill, _ := crm.SaveContact(ctx, c, packet.ContactSaveApproved{Email: "grace@mail.example",
		Fields: packet.ContactFields{JobTitle: str("Admiral")}, Approval: approval(), IdempotencyKey: "run-6:grace"})
	if fill.Outcome != packet.ContactUpdated || f.contacts["102"]["jobtitle"] != "Admiral" {
		t.Errorf("fill empty: %+v", fill)
	}
	// Without was, a contact that exists with another value is not overwritten.
	ex, _ := crm.SaveContact(ctx, c, packet.ContactSaveApproved{Email: "grace@mail.example",
		Fields: packet.ContactFields{FirstName: str("G.")}, Approval: approval(), IdempotencyKey: "run-7:grace"})
	if ex.Outcome != packet.ContactConflict || ex.Reason != packet.ConflictContactExists {
		t.Errorf("exists: %+v", ex)
	}
	// The owner saw a contact that is gone: nothing is created.
	gone, _ := crm.SaveContact(ctx, c, packet.ContactSaveApproved{Email: "gone@mail.example",
		Fields: packet.ContactFields{FirstName: str("X")}, Was: &packet.ContactFields{FirstName: str("Y")}, Approval: approval(), IdempotencyKey: "run-8:gone"})
	if gone.Outcome != packet.ContactConflict || gone.Reason != packet.ConflictContactGone || count(f.requests, "POST /crm/v3/objects/contacts") != 0 {
		t.Errorf("gone: %+v", gone)
	}
	if _, err := crm.SaveContact(ctx, c, packet.ContactSaveApproved{Email: "ada@mail.example", Fields: packet.ContactFields{Company: str("  ")}}); !isInvalid(err) {
		t.Errorf("clearing a field: %v", err)
	}
}

func TestNoteIsEscapedAttachedAndAddedOnce(t *testing.T) {
	f := newFakeHub()
	c := client(t, f)
	at := time.Date(2026, 12, 12, 15, 30, 0, 0, time.UTC)
	req := packet.NoteApproved{ContactID: "101", DealID: "301", Text: "Call went well.\n<script>x</script> <a href=\"https://evil.example\">link</a>", At: &at, Approval: approval(), IdempotencyKey: "run-9:log"}
	out, err := crm.AddNote(ctx, c, req)
	if err != nil || out.Outcome != packet.NoteAddedNow || out.NoteID == "" || !strings.HasPrefix(out.Ref, "fdref") {
		t.Fatalf("add: %+v %v", out, err)
	}
	body := f.notes[out.NoteID]["hs_note_body"]
	if strings.Contains(body, "<script>") || strings.Contains(body, "<a ") || !strings.Contains(body, "&lt;script&gt;") || !strings.Contains(body, "Call went well.<br>") || !strings.HasSuffix(body, out.Ref+"</small>") {
		t.Errorf("body = %s", body)
	}
	if f.notes[out.NoteID]["hs_timestamp"] != "2026-12-12T15:30:00Z" {
		t.Errorf("timestamp = %s", f.notes[out.NoteID]["hs_timestamp"])
	}
	if !slices.Contains(f.assoc["contacts/101/notes"], out.NoteID) || !slices.Contains(f.assoc["deals/301/notes"], out.NoteID) {
		t.Error("note not attached to both")
	}
	again, err := crm.AddNote(ctx, c, req)
	if err != nil || again.Outcome != packet.NoteAlreadyAdded || again.NoteID != out.NoteID {
		t.Errorf("retry: %+v %v", again, err)
	}
	if count(f.requests, "POST /crm/v3/objects/notes") != 1 {
		t.Error("note added twice")
	}
	// Another approval is another note.
	req.IdempotencyKey = "run-10:log"
	other, _ := crm.AddNote(ctx, c, req)
	if other.Outcome != packet.NoteAddedNow || other.NoteID == out.NoteID {
		t.Errorf("second note: %+v", other)
	}
	// A deal-only note, and a contact that is gone.
	dealOnly, err := crm.AddNote(ctx, c, packet.NoteApproved{DealID: "301", Text: "Pricing sent", Approval: approval(), IdempotencyKey: "run-11:deal"})
	if err != nil || dealOnly.Outcome != packet.NoteAddedNow || f.notes[dealOnly.NoteID]["hs_timestamp"] != "2026-12-13T10:00:00Z" {
		t.Errorf("deal only: %+v %v", dealOnly, err)
	}
	if _, err := crm.AddNote(ctx, c, packet.NoteApproved{ContactID: "999", Text: "x", Approval: approval(), IdempotencyKey: "run-12:x"}); !errors.Is(err, crm.ErrNotFound) {
		t.Errorf("gone contact: %v", err)
	}
	if _, err := crm.AddNote(ctx, c, packet.NoteApproved{Text: "x", Approval: approval(), IdempotencyKey: "k"}); !isInvalid(err) {
		t.Errorf("no target: %v", err)
	}
}

func TestNoteSearchCoversContactsWithManyNotes(t *testing.T) {
	f := newFakeHub()
	c := client(t, f)
	ref := crm.NoteRef("run-13:log", crm.NoteTarget{ContactID: "102"})
	f.notes["499"] = map[string]string{"hs_note_body": "old<br><br><small>Added after your OK · ref " + ref + "</small>"}
	// One page of associations says there are more; the note is on a later page.
	f.failOnce("GET /crm/v4/objects/contacts/102/associations/notes", 200, `{"results":[],"paging":{"next":{"after":"500"}}}`, nil)
	out, err := crm.AddNote(ctx, c, packet.NoteApproved{ContactID: "102", Text: "x", Approval: approval(), IdempotencyKey: "run-13:log"})
	if err != nil || out.Outcome != packet.NoteAlreadyAdded || out.NoteID != "499" {
		t.Errorf("search fallback: %+v %v", out, err)
	}
}

func TestErrorsAreClassifiedAndNeverCarryTheKeyOrMessage(t *testing.T) {
	f := newFakeHub()
	c := client(t, f)
	f.failOnce("GET /crm/v3/objects/contacts/", 403, `{"status":"error","message":"This app hasn't been granted all required scopes; ada@mail.example","category":"MISSING_SCOPES","errors":[{"message":"x","context":{"requiredGranularScopes":["crm.objects.contacts.read"]}}]}`, nil)
	_, err := c.Contact(ctx, "ada@mail.example")
	var e *Error
	if !errors.As(err, &e) || !errors.Is(err, connect.ErrNeedsReconnect) || !slices.Equal(e.MissingScopes, []string{"crm.objects.contacts.read"}) {
		t.Fatalf("missing scope: %v", err)
	}
	if strings.Contains(err.Error(), "ada@") || strings.Contains(err.Error(), testToken) {
		t.Errorf("error text leaks: %s", err)
	}

	bad := client(t, &fakeHub{token: "other"})
	bad.token = testToken
	if _, err := bad.Contact(ctx, "ada@mail.example"); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("401: %v", err)
	}

	f.failOnce("POST /crm/v3/objects/companies/search", 502, `bad gateway`, nil)
	_, _, err = c.Companies(ctx, "x.example", 3)
	var tmp interface{ Temporary() bool }
	if !errors.As(err, &tmp) || !tmp.Temporary() {
		t.Errorf("502: %v", err)
	}
}

func TestRateLimitIsWaitedOutOnceExceptDaily(t *testing.T) {
	f := newFakeHub()
	var slept []time.Duration
	c := client(t, f, WithMaxRetryWait(2*time.Second))
	c.sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }

	f.failOnce("GET /crm/v3/objects/contacts/", 429, `{"status":"error","category":"RATE_LIMIT","policyName":"TEN_SECONDLY_ROLLING"}`, nil)
	if ct, err := c.Contact(ctx, "ada@mail.example"); err != nil || ct == nil {
		t.Fatalf("after one 429: %v", err)
	}
	if !slices.Equal(slept, []time.Duration{time.Second}) {
		t.Errorf("slept %v", slept)
	}

	f.failOnce("GET /crm/v3/objects/contacts/", 429, `{"status":"error","category":"RATE_LIMIT","policyName":"DAILY"}`, nil)
	_, err := c.Contact(ctx, "ada@mail.example")
	var rl interface{ RateLimited() bool }
	if !errors.As(err, &rl) || !rl.RateLimited() || len(slept) != 1 {
		t.Errorf("daily: %v, slept %v", err, slept)
	}

	f.failOnce("GET /crm/v3/objects/contacts/", 429, `{"status":"error","category":"RATE_LIMIT"}`, map[string]string{"Retry-After": "30"})
	if _, err := c.Contact(ctx, "ada@mail.example"); !errors.As(err, &rl) || len(slept) != 1 {
		t.Errorf("long Retry-After waited: %v %v", err, slept)
	}
}

func TestCheckReadsAccountRegionAndRefusesExtraScopes(t *testing.T) {
	f := newFakeHub()
	c := client(t, f)
	// A service key: token-info does not know it, scopes unknown.
	info, err := c.Check(ctx)
	if err != nil || info.AccountID != "4242" || info.Region != "eu1" || info.Scopes != nil || info.Missing([]string{"crm.objects.contacts.read"}) != nil {
		t.Fatalf("service key: %+v %v", info, err)
	}
	f.scopes = []string{"crm.objects.contacts.write", "crm.objects.contacts.read", "oauth"}
	info, err = c.Check(ctx)
	if err != nil || !slices.Equal(info.Missing(ScopesFor("flowdsl/crm-open-deals")), []string{"crm.objects.deals.read"}) {
		t.Errorf("private app: %+v %v", info, err)
	}
	f.scopes = append(f.scopes, "crm.objects.contacts.sensitive.read", "settings.users.write")
	info, err = c.Check(ctx)
	if !errors.Is(err, ErrTooMuchAccess) || !slices.Equal(info.Extra, []string{"crm.objects.contacts.sensitive.read", "settings.users.write"}) {
		t.Errorf("extra scopes: %+v %v", info, err)
	}
	for _, r := range f.requests {
		if !strings.HasPrefix(r, "GET ") && r != "POST /oauth/v2/private-apps/get/access-token-info" {
			t.Errorf("Check sent %s", r)
		}
	}
}

// Only these routes are ever sent: no delete, merge, archive, owner or
// deal change.
func TestOnlyKnownRoutesAreSent(t *testing.T) {
	f := newFakeHub()
	c := client(t, f)
	_, _ = crm.FindContact(ctx, c, packet.ContactLookupRequested{Email: "ada@mail.example"})
	_, _ = crm.FindCompanies(ctx, c, packet.CompanyLookupRequested{Domain: "analytical.example"}, 3)
	_, _ = crm.ListOpenDeals(ctx, c, packet.OpenDealsRequested{ContactID: "101"}, 10)
	_, _ = crm.SaveContact(ctx, c, packet.ContactSaveApproved{Email: "z@mail.example", Fields: packet.ContactFields{FirstName: str("Z")}, Approval: approval(), IdempotencyKey: "k-123456"})
	_, _ = crm.SaveContact(ctx, c, packet.ContactSaveApproved{Email: "grace@mail.example", Fields: packet.ContactFields{LastName: str("H")}, Approval: approval(), IdempotencyKey: "k-123457"})
	_, _ = crm.AddNote(ctx, c, packet.NoteApproved{ContactID: "101", Text: "x", Approval: approval(), IdempotencyKey: "k-123458"})
	_, _ = c.Check(ctx)
	for _, r := range f.requests {
		method := strings.SplitN(r, " ", 2)[0]
		switch {
		case method == http.MethodGet, r == "POST /crm/v3/objects/companies/search", r == "POST /crm/v3/objects/deals/batch/read",
			r == "POST /crm/v3/objects/notes/batch/read", r == "POST /crm/v3/objects/contacts", r == "POST /crm/v3/objects/notes",
			r == "POST /oauth/v2/private-apps/get/access-token-info", strings.HasPrefix(r, "PATCH /crm/v3/objects/contacts/"):
		default:
			t.Errorf("unexpected request %s", r)
		}
	}
}

func isInvalid(err error) bool {
	var inv *crm.InvalidError
	return errors.As(err, &inv)
}

func count(list []string, s string) int {
	n := 0
	for _, x := range list {
		if x == s {
			n++
		}
	}
	return n
}

// Each crm-* manifest's x-key-scopes equals Scopes, and every node has an
// entry.
func TestManifestKeyScopesMatchScopes(t *testing.T) {
	files, _ := filepath.Glob("../nodes/crm-*.flowdsl-node.json")
	if len(files) != len(Scopes) {
		t.Fatalf("%d crm manifests, %d scope entries", len(files), len(Scopes))
	}
	for _, f := range files {
		raw, _ := os.ReadFile(f)
		var m struct {
			ID        string              `json:"id"`
			KeyScopes map[string][]string `json:"x-key-scopes"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(m.KeyScopes["hubspot"], Scopes[m.ID]) {
			t.Errorf("%s: manifest %v, Scopes %v", m.ID, m.KeyScopes["hubspot"], Scopes[m.ID])
		}
		for _, s := range Scopes[m.ID] {
			if strings.Contains(s, "sensitive") {
				t.Errorf("%s needs %s", m.ID, s)
			}
		}
	}
}
