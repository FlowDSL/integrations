package msgraph

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/packet"
)

func draftReadSetup(t *testing.T, body string) (*graphMailbox, *Client, packet.DraftSaved) {
	t.Helper()
	g := newGraphMailbox()
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	c, err := New(connect.Account{Provider: connect.Microsoft365, Address: "me@example.com", AccessToken: "tok"}, WithBaseURL(srv.URL+"/v1.0"), WithClock(g.now))
	if err != nil {
		t.Fatal(err)
	}
	saved, err := c.Draft(context.Background(), packet.DraftRequested{
		To:             []packet.Address{{Name: "Ada", Address: "ada@client.example"}},
		Cc:             []packet.Address{{Name: "Books", Address: "bookkeeper@office.example"}},
		Subject:        "Your invoice",
		BodyText:       body,
		IdempotencyKey: "k1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return g, c, saved
}

func TestReadDraftReturnsWhatWasSaved(t *testing.T) {
	_, c, saved := draftReadSetup(t, "Hello Ada,\r\nthe invoice is attached.\r\n")
	got, err := c.ReadDraft(context.Background(), saved.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	want := mail.DraftNow{To: []string{"ada@client.example"}, Cc: []string{"bookkeeper@office.example"}, Subject: "Your invoice", Text: "Hello Ada,\nthe invoice is attached."}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("ReadDraft = %+v, want %+v", got, want)
	}
}

func TestReadDraftAfterAnEditInOutlook(t *testing.T) {
	g, c, saved := draftReadSetup(t, "first text")
	// Outlook edits a draft in place: same id, new content.
	g.mu.Lock()
	m := g.msgs[saved.DraftID]
	m.Subject = "Your invoice (edited)"
	m.ToRecipients = append(m.ToRecipients, recipient{EmailAddress: emailAddress{Address: "second@client.example"}})
	m.CcRecipients = nil
	m.Body = &itemBody{ContentType: "Text", Content: "edited text"}
	g.mu.Unlock()
	got, err := c.ReadDraft(context.Background(), saved.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "edited text" || got.Subject != "Your invoice (edited)" || strings.Join(got.To, ",") != "ada@client.example,second@client.example" || len(got.Cc) != 0 {
		t.Fatalf("ReadDraft = %+v, want the edited draft", got)
	}
}

func TestReadDraftGone(t *testing.T) {
	cases := map[string]func(m *fakeMsg, g *graphMailbox){
		"deleted for good":         func(m *fakeMsg, g *graphMailbox) { delete(g.msgs, m.ID) },
		"deleted to Deleted Items": func(m *fakeMsg, _ *graphMailbox) { m.ParentFolderID = "f-deleted" },
		"sent":                     func(m *fakeMsg, _ *graphMailbox) { m.IsDraft, m.ParentFolderID = false, "f-sent" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			g, c, saved := draftReadSetup(t, "x")
			g.mu.Lock()
			change(g.msgs[saved.DraftID], g)
			g.mu.Unlock()
			_, err := c.ReadDraft(context.Background(), saved.DraftID)
			if !errors.Is(err, mail.ErrDraftGone) {
				t.Fatalf("ReadDraft: %v, want mail.ErrDraftGone", err)
			}
		})
	}
}

func TestReadDraftCutsALongText(t *testing.T) {
	_, c, saved := draftReadSetup(t, strings.Repeat("Grüße ", mail.MaxDraftText/4))
	got, err := c.ReadDraft(context.Background(), saved.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Cut || len(got.Text) > mail.MaxDraftText || len(got.Text) < mail.MaxDraftText-4 || !strings.HasPrefix(got.Text, "Grüße Grüße") {
		t.Fatalf("cut %v, %d bytes", got.Cut, len(got.Text))
	}
}

// The read asks only for what it shows, as text, and calls nothing else.
func TestReadDraftAsksForTextAndOnlyReads(t *testing.T) {
	f := newFake(t)
	f.on("GET", "/me/messages/d1", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if got := r.URL.Query().Get("$select"); got != draftSelect {
			t.Errorf("$select = %q", got)
		}
		if !strings.Contains(r.Header.Get("Prefer"), preferText) {
			t.Errorf("Prefer = %q, want text bodies", r.Header.Get("Prefer"))
		}
		reply(w, 200, map[string]any{"isDraft": true, "parentFolderId": "f-drafts", "subject": "S",
			"toRecipients": []any{map[string]any{"emailAddress": map[string]string{"name": "Ada", "address": "ada@client.example"}}},
			"body":         map[string]string{"contentType": "text", "content": "hi"}})
	})
	f.on("GET", "/me/mailFolders/drafts", ok(map[string]any{"id": "f-drafts"}))
	got, err := client(t, f).ReadDraft(context.Background(), "d1")
	if err != nil || got.Text != "hi" || strings.Join(got.To, ",") != "ada@client.example" {
		t.Fatalf("ReadDraft = %+v, %v", got, err)
	}
}
