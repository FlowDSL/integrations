package nodes

import (
	"context"
	"testing"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/crm"
	"github.com/flowdsl/integrations/packet"
)

const fakeCRMProvider = "test-crm"

// memCRM is an in-memory CRM for the node tests (the HubSpot client has
// its own fake API in package hubspot).
type memCRM struct {
	contacts map[string]*crm.Contact
	notes    map[string]string // ref → id
	writes   int
}

var mem *memCRM

func init() {
	crm.Register(fakeCRMProvider, func(context.Context, connect.Account) (crm.CRM, error) { return mem, nil })
}

func (m *memCRM) Contact(_ context.Context, email string) (*crm.Contact, error) {
	return m.contacts[email], nil
}
func (m *memCRM) Companies(context.Context, string, int) ([]packet.CrmCompany, bool, error) {
	return []packet.CrmCompany{{ID: "7", Name: "Example Co", Domain: "example.com"}}, false, nil
}
func (m *memCRM) OpenDeals(_ context.Context, id string, _ int) ([]packet.CrmDeal, bool, error) {
	if id == "404" {
		return nil, false, crm.ErrNotFound
	}
	return []packet.CrmDeal{{ID: "3", Name: "Renewal"}}, false, nil
}
func (m *memCRM) CreateContact(_ context.Context, email string, f map[string]string) (string, error) {
	m.writes++
	m.contacts[email] = &crm.Contact{ID: "9", Fields: f, Out: packet.CrmContact{ID: "9", Email: email}}
	return "9", nil
}
func (m *memCRM) UpdateContact(context.Context, string, map[string]string) error {
	m.writes++
	return nil
}
func (m *memCRM) FindNote(_ context.Context, _ crm.NoteTarget, ref string) (string, error) {
	return m.notes[ref], nil
}
func (m *memCRM) CreateNote(_ context.Context, n crm.Note) (string, error) {
	m.writes++
	m.notes[n.Ref] = "n1"
	return "n1", nil
}

type crmCreds struct {
	fakeCreds
	kind string
}

func (c *crmCreds) Account(_ context.Context, id string) (connect.Account, error) {
	c.accountCalls++
	kind := c.kind
	if kind == "" {
		kind = connect.KindCRM
	}
	return connect.Account{ProfileID: id, Kind: kind, Provider: fakeCRMProvider, AccessToken: "k"}, nil
}

func crmNodes(t *testing.T, kind string) (*crmCreds, map[string]Handler) {
	t.Helper()
	mem = &memCRM{contacts: map[string]*crm.Contact{
		"ada@mail.example": {ID: "1", Fields: map[string]string{"firstName": "Ada"}, Out: packet.CrmContact{ID: "1", Email: "ada@mail.example", FirstName: "Ada"}},
	}, notes: map[string]string{}}
	creds := &crmCreds{kind: kind}
	hs := New(Deps{Credentials: creds})
	for _, id := range []string{"flowdsl/crm-contact-find", "flowdsl/crm-company-find", "flowdsl/crm-open-deals", "flowdsl/crm-contact-save", "flowdsl/crm-note-add"} {
		initH(t, hs[id], nil)
	}
	return creds, hs
}

func TestCRMReads(t *testing.T) {
	_, hs := crmNodes(t, "")
	out, err := hs["flowdsl/crm-contact-find"].Handle(ctx, node.NewMockInput("ContactLookupRequested", map[string]any{"email": "ADA@mail.example"}))
	if err != nil || out.Packet("ContactLookup").Data()["found"] != true {
		t.Fatalf("contact: %v %v", out.Packets(), err)
	}
	out, err = hs["flowdsl/crm-company-find"].Handle(ctx, node.NewMockInput("CompanyLookupRequested", map[string]any{"email": "ada@example.com"}))
	if err != nil || out.Packet("CompanyLookup").Data()["match"] != "one" {
		t.Fatalf("company: %v %v", out.Packets(), err)
	}
	out, err = hs["flowdsl/crm-open-deals"].Handle(ctx, node.NewMockInput("OpenDealsRequested", map[string]any{"contactId": "1"}))
	if err != nil || len(out.Packet("OpenDeals").Data()["deals"].([]any)) != 1 {
		t.Fatalf("deals: %v %v", out.Packets(), err)
	}
	if _, err := hs["flowdsl/crm-open-deals"].Handle(ctx, node.NewMockInput("OpenDealsRequested", map[string]any{"contactId": "404"})); code(err) != node.ErrCodePermanent {
		t.Errorf("gone contact: %v", err)
	}
	for name, c := range map[string]struct {
		id, port string
		in       map[string]any
	}{
		"bad email":     {"flowdsl/crm-contact-find", "ContactLookupRequested", map[string]any{"email": "nope"}},
		"unknown field": {"flowdsl/crm-contact-find", "ContactLookupRequested", map[string]any{"email": "ada@mail.example", "phone": "1"}},
		"no domain":     {"flowdsl/crm-company-find", "CompanyLookupRequested", map[string]any{}},
		"bad id":        {"flowdsl/crm-open-deals", "OpenDealsRequested", map[string]any{"contactId": "1/../2"}},
	} {
		if _, err := hs[c.id].Handle(ctx, node.NewMockInput(c.port, c.in)); code(err) != node.ErrCodeValidation {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCRMWritesWithoutApprovalNeverReachTheAccount(t *testing.T) {
	creds, hs := crmNodes(t, "")
	for id, in := range map[string]struct {
		port string
		data map[string]any
	}{
		"flowdsl/crm-contact-save": {"ContactSaveApproved", map[string]any{"email": "new@mail.example", "fields": map[string]any{"firstName": "N"}, "approval": map[string]any{}, "idempotencyKey": "run-1:save"}},
		"flowdsl/crm-note-add":     {"NoteApproved", map[string]any{"contactId": "1", "text": "hi", "approval": map[string]any{}, "idempotencyKey": "run-1:note"}},
	} {
		_, err := hs[id].Handle(ctx, node.NewMockInput(in.port, in.data))
		if code(err) != node.ErrCodePermanent {
			t.Errorf("%s without approval: %v", id, err)
		}
		in.data["approval"] = map[string]any{"by": "owner-1", "at": "2026-12-13T10:00:00Z"}
		delete(in.data, "idempotencyKey")
		if _, err := hs[id].Handle(ctx, node.NewMockInput(in.port, in.data)); code(err) != node.ErrCodeValidation {
			t.Errorf("%s without key: %v", id, err)
		}
	}
	if creds.accountCalls != 0 || mem.writes != 0 {
		t.Fatalf("account resolved %d times, %d writes", creds.accountCalls, mem.writes)
	}
}

func TestCRMWritesAfterApproval(t *testing.T) {
	_, hs := crmNodes(t, "")
	ok := map[string]any{"by": "owner-1", "at": "2026-12-13T10:00:00Z"}
	save := map[string]any{"email": "new@mail.example", "fields": map[string]any{"firstName": "Nia"}, "approval": ok, "idempotencyKey": "run-2:save"}
	out, err := hs["flowdsl/crm-contact-save"].Handle(ctx, node.NewMockInput("ContactSaveApproved", save))
	if err != nil || out.Packet("ContactSaved").Data()["outcome"] != "created" {
		t.Fatalf("save: %v %v", out.Packets(), err)
	}
	// An unknown field inside fields is refused (the packet allows six).
	bad := map[string]any{"email": "new@mail.example", "fields": map[string]any{"phone": "1"}, "approval": ok, "idempotencyKey": "run-3:save"}
	if _, err := hs["flowdsl/crm-contact-save"].Handle(ctx, node.NewMockInput("ContactSaveApproved", bad)); code(err) != node.ErrCodeValidation {
		t.Errorf("phone field: %v", err)
	}
	note := map[string]any{"contactId": "1", "text": "Met at the fair", "approval": ok, "idempotencyKey": "run-4:note"}
	out, err = hs["flowdsl/crm-note-add"].Handle(ctx, node.NewMockInput("NoteApproved", note))
	if err != nil || out.Packet("NoteAdded").Data()["outcome"] != "added" {
		t.Fatalf("note: %v %v", out.Packets(), err)
	}
	out, _ = hs["flowdsl/crm-note-add"].Handle(ctx, node.NewMockInput("NoteApproved", note))
	if out.Packet("NoteAdded").Data()["outcome"] != "already" || mem.writes != 2 {
		t.Errorf("retry: %v, %d writes", out.Packets(), mem.writes)
	}
}

func TestCRMNodesRefuseOtherAccountKinds(t *testing.T) {
	_, hs := crmNodes(t, connect.KindShop)
	_, err := hs["flowdsl/crm-contact-find"].Handle(ctx, node.NewMockInput("ContactLookupRequested", map[string]any{"email": "ada@mail.example"}))
	if code(err) != node.ErrCodeValidation {
		t.Errorf("shop account: %v", err)
	}
}
