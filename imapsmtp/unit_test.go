package imapsmtp

import (
	"context"
	"crypto/tls"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/packet"
)

func connectAddr(a string) packet.Address { return packet.Address{Address: a} }

func labelReq(id, label string) packet.MailChangeRequested {
	return packet.MailChangeRequested{MessageID: id, Label: label, IdempotencyKey: "k-" + label}
}

func TestRegisteredForIMAPSMTP(t *testing.T) {
	mb, err := mail.Open(context.Background(), connect.Account{Provider: connect.IMAPSMTP, Address: "a@example.org", Password: "p", IMAPHost: "imap.example.org"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := mb.(*Client); !ok {
		t.Fatalf("mail.Open gave %T", mb)
	}
}

func TestNewChecksTheAccount(t *testing.T) {
	ok := connect.Account{Provider: connect.IMAPSMTP, Address: "a@example.org", Password: "p", IMAPHost: "imap.example.org"}
	cases := map[string]func(a *connect.Account){
		"wrong provider": func(a *connect.Account) { a.Provider = connect.Google },
		"no password":    func(a *connect.Account) { a.Password = "" },
		"no host":        func(a *connect.Account) { a.IMAPHost = "" },
		"bad host":       func(a *connect.Account) { a.IMAPHost = "imap.example.org/x" },
		"bad port":       func(a *connect.Account) { a.IMAPPort = 70000 },
		"bad security":   func(a *connect.Account) { a.IMAPPort = 1993; a.Security = "none" },
	}
	for name, mod := range cases {
		a := ok
		mod(&a)
		if _, err := New(a); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c, err := New(ok)
	if err != nil {
		t.Fatal(err)
	}
	if c.acct.Username != "a@example.org" || c.smtp.host != "" {
		t.Errorf("username defaults to the address, no SMTP without a host: %+v", c.acct)
	}
	if _, err := c.Send(context.Background(), packet.DraftApproved{DraftID: "x", Approval: packet.Approval{By: "o", At: time.Now()}}); !errors.Is(err, ErrNoSMTP) {
		t.Errorf("send without SMTP: %v", err)
	}
}

func TestTLSIsAlwaysOn(t *testing.T) {
	cases := []struct {
		port     int
		security string
		implicit bool
	}{
		{993, "", true}, {993, "starttls", true}, {143, "", false}, {143, "tls", false},
		{0, "", true}, {0, "starttls", false}, {1993, "tls", true}, {1993, "starttls", false},
	}
	for _, c := range cases {
		e, err := endpointFor("imap.example.org", c.port, c.security, 993, 143)
		if err != nil || e.implicit != c.implicit {
			t.Errorf("IMAP port %d security %q: %+v %v, want implicit=%v", c.port, c.security, e, err, c.implicit)
		}
	}
	for port, implicit := range map[int]bool{465: true, 587: false, 25: false} {
		e, err := endpointFor("smtp.example.org", port, "tls", 465, 587, 25)
		if err != nil || e.implicit != implicit {
			t.Errorf("SMTP port %d: %+v %v", port, e, err)
		}
	}
	c, _ := New(connect.Account{Provider: connect.IMAPSMTP, Address: "a@example.org", Password: "p", IMAPHost: "h"}, WithTLSConfig(&tls.Config{InsecureSkipVerify: true}))
	if _, err := c.tlsConfig("h"); err == nil {
		t.Error("a TLS configuration that verifies nothing must be refused")
	}
	cfg, err := New(connect.Account{Provider: connect.IMAPSMTP, Address: "a@example.org", Password: "p", IMAPHost: "h"})
	if err != nil {
		t.Fatal(err)
	}
	if tc, _ := cfg.tlsConfig("h"); tc.MinVersion < tls.VersionTLS12 || tc.ServerName != "h" {
		t.Errorf("tls config %+v", tc)
	}
}

func TestOnlyPublicAddresses(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "100.100.1.1", "169.254.1.1", "0.0.0.0", "::1", "fd00::1", "fe80::1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "224.0.0.1"} {
		if Public(netip.MustParseAddr(s)) {
			t.Errorf("%s counted as public", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "95.216.1.1", "2a01:4f8::1"} {
		if !Public(netip.MustParseAddr(s)) {
			t.Errorf("%s counted as not public", s)
		}
	}
	if err := guard("tcp", "10.0.0.1:993", nil); !errors.Is(err, ErrBlockedHost) {
		t.Errorf("guard: %v", err)
	}
}

func TestKeywordsAreAtoms(t *testing.T) {
	if k := keyword(`VIP (Clients) "x"`); strings.ContainsAny(string(k), ` ()"`) {
		t.Errorf("keyword %q", k)
	}
}

func TestCursorAndIDsRejectGarbage(t *testing.T) {
	if _, err := decodeCursor("x"); err == nil {
		t.Error("garbled cursor accepted")
	}
	if _, err := parseRef("x"); err == nil {
		t.Error("garbled id accepted")
	}
	r := ref{F: "INBOX", V: 7, U: 9, M: "a@b"}
	if got, err := parseRef(r.String()); err != nil || got != r {
		t.Errorf("round trip %+v %v", got, err)
	}
}

func TestParseAndBuild(t *testing.T) {
	raw, thread, err := buildDraft("me@example.org", "id1@example.org", time.Unix(0, 0), packet.DraftRequested{
		To: []packet.Address{{Name: "Zoë", Address: "z@example.org"}}, Subject: "Grüße", BodyText: "Hallo\nZeile zwei", IdempotencyKey: "k",
	}, &parsedMessage{messageID: "orig@x", references: []string{"root@x"}})
	if err != nil {
		t.Fatal(err)
	}
	if thread != "root@x" {
		t.Errorf("thread %q", thread)
	}
	p := parseMessage(raw, true)
	if p.subject != "Grüße" || p.text != "Hallo\nZeile zwei" || p.to[0].Name != "Zoë" || p.messageID != "id1@example.org" || p.inReplyTo[0] != "orig@x" || p.threadRoot() != "root@x" {
		t.Errorf("parsed %+v", p)
	}
	html := parseMessage([]byte("From: a@b\r\nSubject: h\r\nContent-Type: text/html\r\n\r\n<html><head><style>x{}</style></head><p>One &amp; two</p><br>three</html>"), true)
	if html.text != "One & two\n\nthree" && html.text != "One & two\nthree" {
		t.Errorf("html text %q", html.text)
	}
}
