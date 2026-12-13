package imapsmtp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	gomail "github.com/emersion/go-message/mail"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/packet"
)

func saveDraft(t *testing.T, c *Client, body string) (packet.DraftSaved, ref, string) {
	t.Helper()
	subj := fmt.Sprintf("draft read %d", time.Now().UnixNano())
	saved, err := c.Draft(context.Background(), packet.DraftRequested{
		To:             []packet.Address{{Name: "Ada", Address: "ada@client.example"}},
		Cc:             []packet.Address{{Name: "Books", Address: "bookkeeper@office.example"}},
		Subject:        subj,
		BodyText:       body,
		IdempotencyKey: "read-" + subj,
	})
	if err != nil {
		t.Fatal(err)
	}
	r, err := parseRef(saved.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	return saved, r, subj
}

// rawDrafts logs in directly and selects the drafts folder read-write, as a
// person's mail client would.
func rawDrafts(t *testing.T, s *server, folder string) *imapclient.Client {
	t.Helper()
	ic, err := s.raw(t, owner, ownerPwd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ic.Close() })
	if _, err := ic.Select(folder, nil).Wait(); err != nil {
		t.Fatal(err)
	}
	return ic
}

// saveEdit stores an edited copy of the draft the way mail clients do: a new
// message with the same Message-ID, flagged \Draft only (not \Seen, so a
// read that set \Seen would show). It returns the new UID.
func saveEdit(t *testing.T, ic *imapclient.Client, folder, msgID, subject, body string) imap.UID {
	t.Helper()
	var h gomail.Header
	h.SetDate(time.Now())
	h.SetAddressList("From", []*gomail.Address{{Address: owner}})
	h.SetAddressList("To", []*gomail.Address{{Name: "Ada", Address: "ada@client.example"}, {Address: "second@client.example"}})
	h.SetSubject(subject)
	h.SetMessageID(msgID)
	h.SetContentType("multipart/alternative", nil)
	var buf bytes.Buffer
	w, err := gomail.CreateWriter(&buf, h)
	if err != nil {
		t.Fatal(err)
	}
	iw, _ := w.CreateInline()
	var ph gomail.InlineHeader
	ph.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	pw, _ := iw.CreatePart(ph)
	fmt.Fprint(pw, body)
	pw.Close()
	var hh gomail.InlineHeader
	hh.SetContentType("text/html", map[string]string{"charset": "utf-8"})
	hw, _ := iw.CreatePart(hh)
	fmt.Fprint(hw, "<p>html "+body+"</p>")
	hw.Close()
	iw.Close()
	w.Close()
	cmd := ic.Append(folder, int64(buf.Len()), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagDraft}})
	cmd.Write(buf.Bytes())
	cmd.Close()
	if _, err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := ic.Select(folder, nil).Wait(); err != nil { // see the new message
		t.Fatal(err)
	}
	data, err := ic.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: msgID}}}, nil).Wait()
	if err != nil {
		t.Fatal(err)
	}
	uids := data.AllUIDs()
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	if len(uids) == 0 {
		t.Fatal("the edited copy is not there")
	}
	return uids[len(uids)-1]
}

func removeUID(t *testing.T, ic *imapclient.Client, uid imap.UID) {
	t.Helper()
	if err := ic.Store(imap.UIDSetNum(uid), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := ic.Expunge().Close(); err != nil {
		t.Fatal(err)
	}
}

func flagsOf(t *testing.T, ic *imapclient.Client, uid imap.UID) []string {
	t.Helper()
	got, err := ic.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, Flags: true}).Collect()
	if err != nil || len(got) != 1 {
		t.Fatalf("fetch flags: %v %d", err, len(got))
	}
	var out []string
	for _, f := range got[0].Flags {
		out = append(out, string(f))
	}
	sort.Strings(out)
	return out
}

func TestReadDraftReturnsWhatWasSaved(t *testing.T) {
	s := startServer(t)
	c := s.client(t, s.account(owner, ownerPwd))
	saved, _, subj := saveDraft(t, c, "Hello Ada,\nthe invoice is attached.\nIgor")
	got, err := c.ReadDraft(context.Background(), saved.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	want := mail.DraftNow{To: []string{"ada@client.example"}, Cc: []string{"bookkeeper@office.example"}, Subject: subj, Text: "Hello Ada,\nthe invoice is attached.\nIgor"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("ReadDraft = %+v, want %+v", got, want)
	}
}

func TestReadDraftFollowsAnEditAndChangesNoFlags(t *testing.T) {
	s := startServer(t)
	c := s.client(t, s.account(owner, ownerPwd))
	ctx := context.Background()
	for _, oldStays := range []bool{false, true} {
		t.Run(fmt.Sprintf("old copy stays %v", oldStays), func(t *testing.T) {
			saved, r, subj := saveDraft(t, c, "first text")
			ic := rawDrafts(t, s, r.F)
			uid := saveEdit(t, ic, r.F, r.M, subj+" (edited)", "edited text")
			if !oldStays {
				removeUID(t, ic, imap.UID(r.U))
			}
			before := flagsOf(t, ic, uid)
			got, err := c.ReadDraft(ctx, saved.DraftID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Text != "edited text" || got.Subject != subj+" (edited)" || strings.Join(got.To, ",") != "ada@client.example,second@client.example" || len(got.Cc) != 0 {
				t.Fatalf("ReadDraft = %+v, want the edited copy", got)
			}
			if after := flagsOf(t, ic, uid); strings.Join(after, " ") != strings.Join(before, " ") {
				t.Fatalf("flags changed: %v → %v", before, after)
			}
			for _, f := range before {
				if f == string(imap.FlagSeen) {
					t.Fatalf("the edited copy was \\Seen before the read: %v", before)
				}
			}
		})
	}
}

func TestReadDraftGone(t *testing.T) {
	s := startServer(t)
	c := s.client(t, s.account(owner, ownerPwd))
	saved, r, _ := saveDraft(t, c, "to be deleted")
	removeUID(t, rawDrafts(t, s, r.F), imap.UID(r.U))
	_, err := c.ReadDraft(context.Background(), saved.DraftID)
	if !errors.Is(err, mail.ErrDraftGone) {
		t.Fatalf("ReadDraft of a deleted draft: %v, want mail.ErrDraftGone", err)
	}
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("error %T is not the package's *Error", err)
	}
}

func TestReadDraftCutsALongText(t *testing.T) {
	s := startServer(t)
	c := s.client(t, s.account(owner, ownerPwd))
	saved, _, _ := saveDraft(t, c, strings.Repeat("Grüße ", mail.MaxDraftText/4))
	got, err := c.ReadDraft(context.Background(), saved.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Cut || len(got.Text) > mail.MaxDraftText || len(got.Text) < mail.MaxDraftText-4 || !strings.HasPrefix(got.Text, "Grüße Grüße") {
		t.Fatalf("cut %v, %d bytes", got.Cut, len(got.Text))
	}
}

func TestReadDraftRefusesAForeignID(t *testing.T) {
	c, err := New(connect.Account{Provider: connect.IMAPSMTP, Address: "a@example.org", Password: "p", IMAPHost: "imap.example.org"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadDraft(context.Background(), "not-a-ref"); err == nil || errors.Is(err, mail.ErrDraftGone) {
		t.Fatalf("a foreign id: %v, want an id error", err)
	}
}
