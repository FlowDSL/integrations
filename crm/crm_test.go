package crm

import (
	"context"
	"errors"
	"testing"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// loose is a CRM that matches emails loosely (as a careless connector
// might) and records whether a write was sent.
type loose struct {
	contact *Contact
	wrote   bool
}

func (l *loose) Contact(context.Context, string) (*Contact, error) { return l.contact, nil }
func (l *loose) Companies(context.Context, string, int) ([]packet.CrmCompany, bool, error) {
	return []packet.CrmCompany{{ID: "1", Domain: "www.example.com"}, {ID: "2", Domain: "sub.example.com"}}, false, nil
}
func (l *loose) OpenDeals(context.Context, string, int) ([]packet.CrmDeal, bool, error) {
	return nil, false, nil
}
func (l *loose) CreateContact(context.Context, string, map[string]string) (string, error) {
	l.wrote = true
	return "9", nil
}
func (l *loose) UpdateContact(context.Context, string, map[string]string) error {
	l.wrote = true
	return nil
}
func (l *loose) FindNote(context.Context, NoteTarget, string) (string, error) { return "", nil }
func (l *loose) CreateNote(context.Context, Note) (string, error)             { l.wrote = true; return "n", nil }

func TestAContactWithAnotherEmailIsNeverReturned(t *testing.T) {
	c := &loose{contact: &Contact{ID: "1", Out: packet.CrmContact{ID: "1", Email: "someone.else@mail.example"}}}
	out, err := FindContact(context.Background(), c, packet.ContactLookupRequested{Email: "ada@mail.example"})
	if err != nil || out.Found || out.Contact != nil {
		t.Errorf("loose match returned: %+v %v", out, err)
	}
}

func TestCompaniesMustMatchTheDomainExactly(t *testing.T) {
	out, err := FindCompanies(context.Background(), &loose{}, packet.CompanyLookupRequested{Domain: "example.com"}, 5)
	if err != nil || out.Match != packet.MatchOne || len(out.Companies) != 1 || out.Companies[0].ID != "1" {
		t.Errorf("out = %+v %v", out, err)
	}
	if _, err := FindCompanies(context.Background(), &loose{}, packet.CompanyLookupRequested{Domain: "a.example", Email: "b@a.example"}, 5); err == nil {
		t.Error("domain and email both accepted")
	}
}

func TestInputChecks(t *testing.T) {
	for in, want := range map[string]string{
		"Example.COM": "example.com", "www.example.com": "example.com", "https://www.example.com/path?q=1": "example.com",
		"shop.example.co.uk.": "shop.example.co.uk",
	} {
		if got, err := NormalizeDomain(in); err != nil || got != want {
			t.Errorf("NormalizeDomain(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "localhost", "exa mple.com", "-x.example", "x..example", "a@b.example"} {
		if _, err := NormalizeDomain(bad); err == nil {
			t.Errorf("NormalizeDomain(%q) accepted", bad)
		}
	}
	if got, err := NormalizeEmail("Ada <Ada@Mail.Example>"); err != nil || got != "ada@mail.example" {
		t.Errorf("NormalizeEmail = %q %v", got, err)
	}
	for _, bad := range []string{"", "ada", "ada@localhost", "a@b@c.example"} {
		if _, err := NormalizeEmail(bad); err == nil {
			t.Errorf("NormalizeEmail(%q) accepted", bad)
		}
	}
	if !PersonalDomain("GMAIL.com") || PersonalDomain("example.com") {
		t.Error("PersonalDomain")
	}
	if ValidID("12/34") || ValidID("") || !ValidID("12345") {
		t.Error("ValidID")
	}
	a, b := NoteRef("k", NoteTarget{ContactID: "1"}), NoteRef("k", NoteTarget{DealID: "1"})
	if a == b || a != NoteRef("k", NoteTarget{ContactID: "1"}) || len(a) != 21 {
		t.Errorf("NoteRef %s %s", a, b)
	}
}

func TestOpenRefusesOtherKindsAndUnknownProviders(t *testing.T) {
	if _, err := Open(context.Background(), connect.Account{Kind: connect.KindShop, Provider: connect.HubSpot}); err == nil {
		t.Error("shop account opened as a CRM")
	}
	if _, err := Open(context.Background(), connect.Account{Kind: connect.KindCRM, Provider: "nope"}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("unknown provider: %v", err)
	}
}

func TestLongTextIsRefusedBeforeAnyWrite(t *testing.T) {
	l := &loose{}
	long := make([]rune, MaxNoteChars+1)
	for i := range long {
		long[i] = 'x'
	}
	if _, err := AddNote(context.Background(), l, packet.NoteApproved{ContactID: "1", Text: string(long), IdempotencyKey: "k"}); err == nil || l.wrote {
		t.Errorf("long note: %v wrote=%v", err, l.wrote)
	}
}
