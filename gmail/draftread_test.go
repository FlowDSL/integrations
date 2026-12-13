package gmail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	gomail "github.com/emersion/go-message/mail"

	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/packet"
)

func draftReadSetup(t *testing.T, body string) (*fakeGmail, *Client, packet.DraftSaved) {
	t.Helper()
	f := newFakeGmail(t)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := fakeClient(t, f, srv)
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
	return f, c, saved
}

// editInGmail updates the draft the way Gmail does when the person edits
// it: the draft id stays, its message is replaced by a new one (new
// message id) with only an HTML body here, to exercise the fallback.
func (f *fakeGmail) editInGmail(t *testing.T, draftID, subject, html string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	gid, _ := splitDraftID(draftID)
	old := f.msgs[f.drafts[gid]]
	var h gomail.Header
	h.SetAddressList("From", []*gomail.Address{{Address: "me@gmail.example"}})
	h.SetAddressList("To", []*gomail.Address{{Name: "Ada L.", Address: "ada@client.example"}, {Address: "second@client.example"}})
	h.SetSubject(subject)
	h.Set("Message-ID", headerOf(old.raw, "Message-ID"))
	h.SetContentType("text/html", map[string]string{"charset": "utf-8"})
	var buf bytes.Buffer
	w, err := gomail.CreateSingleInlineWriter(&buf, h)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(w, html)
	w.Close()
	delete(f.msgs, old.id)
	m := f.add(buf.Bytes(), old.thread, "DRAFT")
	f.drafts[gid] = m.id
}

func TestReadDraftReturnsWhatWasSaved(t *testing.T) {
	_, c, saved := draftReadSetup(t, "Hello Ada,\nthe invoice is attached.")
	got, err := c.ReadDraft(context.Background(), saved.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	want := mail.DraftNow{To: []string{"ada@client.example"}, Cc: []string{"bookkeeper@office.example"}, Subject: "Your invoice", Text: "Hello Ada,\nthe invoice is attached."}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("ReadDraft = %+v, want %+v", got, want)
	}
}

func TestReadDraftAfterAnEditInGmail(t *testing.T) {
	f, c, saved := draftReadSetup(t, "first text")
	f.editInGmail(t, saved.DraftID, "Your invoice (edited)", "<p>Hello Ada,</p><p>edited &amp; shorter.</p>")
	got, err := c.ReadDraft(context.Background(), saved.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Subject != "Your invoice (edited)" || strings.Join(got.To, ",") != "ada@client.example,second@client.example" || len(got.Cc) != 0 {
		t.Fatalf("ReadDraft = %+v, want the edited draft", got)
	}
	if got.Text != "Hello Ada,\nedited & shorter." {
		t.Fatalf("text = %q", got.Text)
	}
}

func TestReadDraftGone(t *testing.T) {
	f, c, saved := draftReadSetup(t, "to be deleted")
	gid, _ := splitDraftID(saved.DraftID)
	f.mu.Lock()
	delete(f.drafts, gid)
	f.mu.Unlock()
	_, err := c.ReadDraft(context.Background(), saved.DraftID)
	if !errors.Is(err, mail.ErrDraftGone) || !IsNotFound(err) {
		t.Fatalf("ReadDraft of a deleted draft: %v, want mail.ErrDraftGone (and the 404)", err)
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
