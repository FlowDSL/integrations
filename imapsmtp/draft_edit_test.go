package imapsmtp

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/flowdsl/integrations/packet"
)

// A mail client that saves an edited draft as a new message (Roundcube,
// Thunderbird and others append the edit and remove the old UID, keeping the
// Message-ID). Send must send the edit and then remove the copy it sent,
// not the UID the draft was first saved at.
func TestSendRemovesADraftTheClientSavedAgain(t *testing.T) {
	s := startServer(t)
	c := s.client(t, s.account(owner, ownerPwd))
	ctx := context.Background()

	subj := fmt.Sprintf("edited draft %d", time.Now().UnixNano())
	d, err := c.Draft(ctx, packet.DraftRequested{
		To:             []packet.Address{connectAddr("ada@client.example")},
		Subject:        subj,
		BodyText:       "Text the runner wrote.",
		IdempotencyKey: fmt.Sprintf("edit-%d", time.Now().UnixNano()),
	})
	if err != nil {
		t.Fatal(err)
	}
	r, err := parseRef(d.DraftID)
	if err != nil {
		t.Fatal(err)
	}

	raw, err := s.raw(t, owner, ownerPwd)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	newUID := replaceDraft(t, raw, r, "Text the runner wrote.", "Text the person edited.")
	if newUID == imap.UID(r.U) {
		t.Fatalf("the edit kept UID %d; the test needs a new one", r.U)
	}

	if _, err := c.Send(ctx, packet.DraftApproved{DraftID: d.DraftID, Approval: packet.Approval{By: "owner", At: time.Now()}}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got := s.sent(t, subj); len(got) != 1 {
		t.Fatalf("sent %d messages, want 1: %+v", len(got), got)
	}
	if body := deliveredBody(t, s, "ada@client.example", subj); !strings.Contains(body, "Text the person edited.") {
		t.Fatalf("the send did not carry the edit: %q", body)
	}
	if left := draftsWith(t, raw, r); len(left) != 0 {
		t.Fatalf("Drafts still holds the sent draft at UID %v", left)
	}

	// A retry finds the message in Sent and does not send again.
	if _, err := c.Send(ctx, packet.DraftApproved{DraftID: d.DraftID, Approval: packet.Approval{By: "owner", At: time.Now()}}); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := s.sent(t, subj); len(got) != 1 {
		t.Fatalf("the retry sent again: %d messages", len(got))
	}
}

// A retry after a send whose delete never ran (the edited copy was still in
// Drafts) removes it.
func TestRetryRemovesADraftTheClientSavedAgain(t *testing.T) {
	s := startServer(t)
	c := s.client(t, s.account(owner, ownerPwd))
	ctx := context.Background()

	subj := fmt.Sprintf("edited draft retry %d", time.Now().UnixNano())
	d, err := c.Draft(ctx, packet.DraftRequested{
		To:             []packet.Address{connectAddr("ada@client.example")},
		Subject:        subj,
		BodyText:       "Text the runner wrote.",
		IdempotencyKey: fmt.Sprintf("edit-retry-%d", time.Now().UnixNano()),
	})
	if err != nil {
		t.Fatal(err)
	}
	r, err := parseRef(d.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := s.raw(t, owner, ownerPwd)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	replaceDraft(t, raw, r, "Text the runner wrote.", "Text the person edited.")

	// The state a send leaves when it stops after the copy to Sent: the
	// message is in Sent, the edited draft still in Drafts.
	err = c.session(ctx, func(ss *session) error {
		sent, err := ss.resolve("sent", true)
		if err != nil {
			return err
		}
		uid, _, err := ss.findByMessageID(r.F, r.M, false)
		if err != nil || uid == 0 {
			return fmt.Errorf("edited draft not found: %v", err)
		}
		msg, err := ss.fullMessage(uid)
		if err != nil {
			return err
		}
		return ss.keepSent(sent, msg, r.M)
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.Send(ctx, packet.DraftApproved{DraftID: d.DraftID, Approval: packet.Approval{By: "owner", At: time.Now()}}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got := s.sent(t, subj); len(got) != 0 {
		t.Fatalf("a message already in Sent was sent again: %+v", got)
	}
	if left := draftsWith(t, raw, r); len(left) != 0 {
		t.Fatalf("Drafts still holds the sent draft at UID %v", left)
	}
}

// replaceDraft does what a mail client does on save: append the edited
// message with the same Message-ID, then remove the old UID.
func replaceDraft(t *testing.T, c *imapclient.Client, r ref, from, to string) imap.UID {
	t.Helper()
	if _, err := c.Select(r.F, nil).Wait(); err != nil {
		t.Fatal(err)
	}
	old := imap.UIDSetNum(imap.UID(r.U))
	msgs, err := c.Fetch(old, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{{Peek: true}}}).Collect()
	if err != nil || len(msgs) != 1 {
		t.Fatalf("fetch draft: %v (%d)", err, len(msgs))
	}
	body := bodyBytes(msgs[0])
	if !bytes.Contains(body, []byte(from)) {
		t.Fatalf("draft body does not hold %q:\n%s", from, body)
	}
	edited := bytes.Replace(body, []byte(from), []byte(to), 1)
	cmd := c.Append(r.F, int64(len(edited)), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagDraft, imap.FlagSeen}})
	cmd.Write(edited)
	cmd.Close()
	if _, err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := c.Store(old, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Expunge().Close(); err != nil {
		t.Fatal(err)
	}
	left := draftsWith(t, c, r)
	if len(left) != 1 {
		t.Fatalf("after the edit Drafts holds %v, want one copy", left)
	}
	return left[0]
}

// draftsWith lists the UIDs in the draft's folder that carry its
// Message-ID and are not marked \Deleted.
func draftsWith(t *testing.T, c *imapclient.Client, r ref) []imap.UID {
	t.Helper()
	if _, err := c.Select(r.F, nil).Wait(); err != nil {
		t.Fatal(err)
	}
	data, err := c.UIDSearch(&imap.SearchCriteria{
		Header:  []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: r.M}},
		NotFlag: []imap.Flag{imap.FlagDeleted},
	}, nil).Wait()
	if err != nil {
		t.Fatal(err)
	}
	return data.AllUIDs()
}

// deliveredBody reads the text GreenMail delivered to rcpt under subject.
func deliveredBody(t *testing.T, s *server, rcpt, subject string) string {
	t.Helper()
	c, err := s.raw(t, rcpt, rcpt)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		t.Fatal(err)
	}
	data, err := c.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Subject", Value: subject}}}, nil).Wait()
	if err != nil || len(data.AllUIDs()) == 0 {
		t.Fatalf("nothing delivered: %v", err)
	}
	msgs, err := c.Fetch(imap.UIDSetNum(data.AllUIDs()...), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{{Peek: true}}}).Collect()
	if err != nil || len(msgs) == 0 {
		t.Fatalf("fetch delivered: %v", err)
	}
	return string(bodyBytes(msgs[0]))
}
