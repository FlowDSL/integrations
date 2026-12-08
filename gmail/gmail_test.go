package gmail

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/mail/mailtest"
	"github.com/flowdsl/integrations/packet"
)

var bg = context.Background()

func TestRegisteredForGoogle(t *testing.T) {
	mb, err := mail.Open(bg, connect.Account{Provider: connect.Google, AccessToken: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := mb.(*Client); !ok {
		t.Fatalf("mail.Open gave %T", mb)
	}
	if _, err := New(connect.Account{Provider: connect.Google}); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("no token: %v", err)
	}
	if _, err := New(connect.Account{Provider: connect.Microsoft365, AccessToken: "x"}); err == nil {
		t.Error("wrong provider accepted")
	}
}

func TestExpiredHistoryFallsBackToSearch(t *testing.T) {
	f := newFakeGmail(t)
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := fakeClient(t, f, srv)
	_, cur, err := c.New(bg, "", mail.NewOptions{Folder: "Inbox"})
	if err != nil {
		t.Fatal(err)
	}
	f.tick()
	f.deliver(mailtest.Incoming{From: packet.Address{Address: "a@x.example"}, Subject: "after expiry", Body: "b"})
	f.mu.Lock()
	f.minHist = f.history // Google forgot every older historyId
	f.mu.Unlock()
	got, next, err := c.New(bg, cur, mail.NewOptions{Folder: "Inbox"})
	if err != nil {
		t.Fatalf("New with an expired historyId: %v", err)
	}
	if len(got) != 1 || got[0].Subject != "after expiry" {
		t.Fatalf("want the message from the search fallback, got %v", got)
	}
	if again, _, err := c.New(bg, next, mail.NewOptions{Folder: "Inbox"}); err != nil || len(again) != 0 {
		t.Fatalf("after the fallback the cursor must be current: %v %v", again, err)
	}
}

func TestErrorsMapForTheNodes(t *testing.T) {
	status, body := 401, `{"error":{"code":401,"message":"Invalid Credentials","errors":[{"reason":"authError"}]}}`
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	defer srv.Close()
	c, _ := New(connect.Account{Provider: connect.Google, AccessToken: "secret-token"}, WithBaseURL(srv.URL), WithRetry(1, time.Second))
	_, _, err := c.New(bg, "", mail.NewOptions{})
	if !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Errorf("401: %v", err)
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Error("the error contains the token")
	}
	status, body, hits = 403, `{"error":{"code":403,"message":"slow down","errors":[{"reason":"userRateLimitExceeded"}]}}`, 0
	_, _, err = c.New(bg, "", mail.NewOptions{})
	var ge *Error
	if !errors.As(err, &ge) || !ge.RateLimited() || !ge.Temporary() || hits != 2 {
		t.Errorf("rate limit: %v after %d tries", err, hits)
	}
	status, body = 403, `{"error":{"code":403,"message":"Request had insufficient authentication scopes.","errors":[{"reason":"insufficientPermissions"}]}}`
	_, _, err = c.New(bg, "", mail.NewOptions{})
	if !errors.As(err, &ge) || ge.Temporary() {
		t.Errorf("missing scope must be permanent: %v", err)
	}
}

func TestSendRetryAfterTheDraftIsGoneReportsTheSend(t *testing.T) {
	f := newFakeGmail(t)
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := fakeClient(t, f, srv)
	d, err := c.Draft(bg, packet.DraftRequested{To: []packet.Address{{Address: "z@x.example"}}, Subject: "once", BodyText: "x", IdempotencyKey: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	ok := packet.DraftApproved{DraftID: d.DraftID, Approval: packet.Approval{By: "me", At: time.Now()}, IdempotencyKey: "s1"}
	first, err := c.Send(bg, ok)
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.Send(bg, ok)
	if err != nil || second.MessageID != first.MessageID || f.sendCalls != 1 {
		t.Fatalf("retry: %+v %v, %d sends", second, err, f.sendCalls)
	}
	// A draft that is gone and was never sent is an error, never a send.
	gid, _ := splitDraftID(d.DraftID)
	if _, err := c.Send(bg, packet.DraftApproved{DraftID: draftID(gid, "<other@x>"), Approval: ok.Approval}); !IsNotFound(err) {
		t.Errorf("unknown draft: %v", err)
	}
}

func TestArchiveAndTrashMoves(t *testing.T) {
	f := newFakeGmail(t)
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := fakeClient(t, f, srv)
	f.deliver(mailtest.Incoming{From: packet.Address{Address: "a@x.example"}, Subject: "m", Body: "b"})
	got, err := c.Recent(bg, mail.RecentOptions{Limit: 1})
	if err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	id := got[0].MessageID
	for i, want := range []string{"moved", "unchanged"} {
		ch, err := c.Move(bg, packet.MailChangeRequested{MessageID: id, Folder: "Archive", IdempotencyKey: "a"}, false)
		if err != nil || ch.Change != want {
			t.Fatalf("archive %d: %+v %v", i, ch, err)
		}
	}
	if f.msgs[id].labels["INBOX"] {
		t.Error("archived message still in the inbox")
	}
	if ch, err := c.Move(bg, packet.MailChangeRequested{MessageID: id, Folder: "Trash", IdempotencyKey: "t"}, false); err != nil || ch.Change != "moved" || !f.msgs[id].labels["TRASH"] {
		t.Fatalf("trash: %+v %v", ch, err)
	}
	if _, err := c.Label(bg, packet.MailChangeRequested{MessageID: id, Label: "Archive", IdempotencyKey: "l"}, true); err == nil {
		t.Error("Archive is not a label")
	}
}

func TestCharsetsAndHTML(t *testing.T) {
	p := &part{MimeType: "multipart/alternative", Parts: []part{
		{MimeType: "text/html", Headers: []header{{"Content-Type", "text/html; charset=iso-8859-1"}}, Body: body{Data: b64([]byte("<p>Gr\xfc\xdfe &amp; mehr</p>"))}},
	}}
	if got := p.text(); got != "Grüße & mehr" {
		t.Errorf("text = %q", got)
	}
	if got := decodeWords("=?UTF-8?Q?Gr=C3=BC=C3=9Fe?="); got != "Grüße" {
		t.Errorf("subject = %q", got)
	}
}
