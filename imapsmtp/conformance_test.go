package imapsmtp

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	gomail "github.com/emersion/go-message/mail"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
	"github.com/flowdsl/integrations/mail/mailtest"
	"github.com/flowdsl/integrations/packet"
)

// The conformance suite runs against a real IMAP + SMTP server in a
// throwaway container: GreenMail, which speaks IMAPS and SMTPS with a
// self-signed certificate (pinned below) and delivers what its SMTP accepts
// into local mailboxes, so the test can count what was sent.
//
//	IMAPSMTP_TEST_IMAGE    image to run (default greenmail/standalone:2.1.5;
//	                       CI on our runners uses the registry mirror)
//	IMAPSMTP_TEST_REQUIRE  1: fail instead of skipping when Docker is missing
const defaultImage = "greenmail/standalone:2.1.5"

const (
	owner    = "owner@example.test"
	ownerPwd = "app-password-1"
)

type server struct {
	imapPort, smtpPort int
	tls                *tls.Config
}

var (
	srvOnce sync.Once
	srv     *server
	srvErr  error
	srvStop func()
)

func TestMain(m *testing.M) {
	code := m.Run()
	if srvStop != nil {
		srvStop()
	}
	os.Exit(code)
}

func startServer(t *testing.T) *server {
	t.Helper()
	srvOnce.Do(func() { srv, srvErr = runContainer() })
	if srvErr != nil {
		if os.Getenv("IMAPSMTP_TEST_REQUIRE") == "1" {
			t.Fatalf("IMAP test server: %v", srvErr)
		}
		t.Skipf("no IMAP test server (set IMAPSMTP_TEST_REQUIRE=1 to fail instead): %v", srvErr)
	}
	return srv
}

func runContainer() (*server, error) {
	if _, err := exec.LookPath("docker"); err != nil {
		return nil, err
	}
	image := os.Getenv("IMAPSMTP_TEST_IMAGE")
	if image == "" {
		image = defaultImage
	}
	name := fmt.Sprintf("imapsmtp-test-%d", time.Now().UnixNano())
	opts := "-Dgreenmail.setup.test.all -Dgreenmail.hostname=0.0.0.0 -Dgreenmail.users.login=email -Dgreenmail.verbose=false " +
		"-Dgreenmail.users=owner:" + ownerPwd + "@example.test"
	out, err := exec.Command("docker", "run", "-d", "--rm", "--name", name,
		"-e", "GREENMAIL_OPTS="+opts, "-p", "127.0.0.1::3993", "-p", "127.0.0.1::3465", image).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("docker run %s: %v: %s", image, err, bytes.TrimSpace(out))
	}
	srvStop = func() { _ = exec.Command("docker", "rm", "-f", name).Run() }
	port := func(p string) (int, error) {
		out, err := exec.Command("docker", "port", name, p).Output()
		if err != nil {
			return 0, err
		}
		line := strings.TrimSpace(strings.Split(string(out), "\n")[0])
		_, ps, err := net.SplitHostPort(line)
		if err != nil {
			return 0, err
		}
		return strconv.Atoi(ps)
	}
	s := &server{}
	if s.imapPort, err = port("3993/tcp"); err != nil {
		return nil, err
	}
	if s.smtpPort, err = port("3465/tcp"); err != nil {
		return nil, err
	}
	// Wait for IMAPS, then pin the certificate it presents.
	var cert *x509.Certificate
	for deadline := time.Now().Add(60 * time.Second); ; {
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", "127.0.0.1:"+strconv.Itoa(s.imapPort), &tls.Config{InsecureSkipVerify: true})
		if err == nil {
			buf := make([]byte, 64)
			_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
			n, _ := c.Read(buf)
			cert = c.ConnectionState().PeerCertificates[0]
			c.Close()
			if bytes.HasPrefix(buf[:n], []byte("* OK")) {
				break
			}
		}
		if time.Now().After(deadline) {
			return nil, errors.New("GreenMail did not start")
		}
		time.Sleep(500 * time.Millisecond)
	}
	s.tls = pinned(cert)
	return s, nil
}

// pinned trusts exactly this certificate: GreenMail's self-signed one has
// no host names, so ordinary verification can't pass.
func pinned(cert *x509.Certificate) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || !cs.PeerCertificates[0].Equal(cert) {
				return errors.New("unexpected certificate")
			}
			return nil
		},
	}
}

func (s *server) account(user, pwd string) connect.Account {
	return connect.Account{
		ProfileID: "conn_test", Kind: connect.KindMail, Provider: connect.IMAPSMTP, Address: user,
		IMAPHost: "127.0.0.1", IMAPPort: s.imapPort, SMTPHost: "127.0.0.1", SMTPPort: s.smtpPort,
		Security: "tls", Username: user, Password: pwd,
	}
}

func (s *server) client(t *testing.T, a connect.Account) *Client {
	t.Helper()
	c, err := New(a, AllowPrivateHosts(), WithTLSConfig(s.tls))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// raw logs in directly (to deliver and to read other mailboxes).
func (s *server) raw(t *testing.T, user, pwd string) (*imapclient.Client, error) {
	t.Helper()
	c, err := imapclient.DialTLS("127.0.0.1:"+strconv.Itoa(s.imapPort), &imapclient.Options{TLSConfig: s.tls})
	if err != nil {
		return nil, err
	}
	if err := c.Login(user, pwd).Wait(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

var seq int

func (s *server) deliver(t *testing.T, in mailtest.Incoming) {
	t.Helper()
	c, err := s.raw(t, owner, ownerPwd)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	seq++
	var h gomail.Header
	h.SetDate(time.Now())
	h.SetAddressList("From", []*gomail.Address{{Name: in.From.Name, Address: in.From.Address}})
	if len(in.ReplyTo) > 0 {
		var rt []*gomail.Address
		for _, a := range in.ReplyTo {
			rt = append(rt, &gomail.Address{Name: a.Name, Address: a.Address})
		}
		h.SetAddressList("Reply-To", rt)
	}
	h.SetAddressList("To", []*gomail.Address{{Address: owner}})
	h.SetSubject(in.Subject)
	h.SetMessageID(fmt.Sprintf("m%d.%d@client.example", time.Now().UnixNano(), seq))
	if in.InReplyTo != "" {
		h.SetMsgIDList("In-Reply-To", []string{trimID(in.InReplyTo)})
		h.SetMsgIDList("References", []string{trimID(in.InReplyTo)})
	}
	h.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	var buf bytes.Buffer
	w, err := gomail.CreateSingleInlineWriter(&buf, h)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(w, in.Body)
	w.Close()
	cmd := c.Append("INBOX", int64(buf.Len()), nil)
	cmd.Write(buf.Bytes())
	cmd.Close()
	if _, err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

// sent reads what GreenMail's SMTP delivered to the two addresses the suite
// sends to. GreenMail creates a mailbox per recipient, login = password =
// the address.
func (s *server) sent(t *testing.T, subject string) []mailtest.Outgoing {
	t.Helper()
	var out []mailtest.Outgoing
	for _, rcpt := range []string{"ada@client.example", "bookkeeper@office.example"} {
		c, err := s.raw(t, rcpt, rcpt)
		if err != nil {
			continue // nothing was ever delivered there
		}
		if _, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
			c.Close()
			continue
		}
		data, err := c.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Subject", Value: subject}}}, nil).Wait()
		if err == nil && len(data.AllUIDs()) > 0 {
			msgs, _ := c.Fetch(imap.UIDSetNum(data.AllUIDs()...), &imap.FetchOptions{Envelope: true}).Collect()
			for _, m := range msgs {
				o := mailtest.Outgoing{Subject: m.Envelope.Subject}
				for _, a := range m.Envelope.To {
					o.To = append(o.To, a.Addr())
				}
				out = append(out, o)
			}
		}
		c.Close()
	}
	return out
}

func TestConformance(t *testing.T) {
	s := startServer(t)
	mailtest.Run(t, mailtest.Harness{
		Provider: connect.IMAPSMTP,
		Owner:    owner,
		Open:     func(t *testing.T) mail.Mailbox { return s.client(t, s.account(owner, ownerPwd)) },
		Deliver:  s.deliver,
		Sent:     s.sent,
	})
}

func TestCheckLogsInOrSaysWhy(t *testing.T) {
	s := startServer(t)
	ctx := context.Background()
	if err := Check(ctx, s.account(owner, ownerPwd), AllowPrivateHosts(), WithTLSConfig(s.tls)); err != nil {
		t.Fatalf("Check with the right password: %v", err)
	}
	err := Check(ctx, s.account(owner, "wrong"), AllowPrivateHosts(), WithTLSConfig(s.tls))
	if !errors.Is(err, ErrLoginRefused) || !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Fatalf("wrong password: %v, want ErrLoginRefused", err)
	}
	if strings.Contains(fmt.Sprint(err), "wrong") {
		t.Fatal("the error contains the password")
	}
	// Without AllowPrivateHosts, 127.0.0.1 is refused before any byte is sent.
	if err := Check(ctx, s.account(owner, ownerPwd), WithTLSConfig(s.tls)); !errors.Is(err, ErrBlockedHost) {
		t.Fatalf("loopback without AllowPrivateHosts: %v, want ErrBlockedHost", err)
	}
	// The system roots don't trust GreenMail's certificate.
	if err := Check(ctx, s.account(owner, ownerPwd), AllowPrivateHosts()); err == nil {
		t.Fatal("an untrusted certificate must fail")
	}
}

func TestLabelsAreKeywordsAndShowInNew(t *testing.T) {
	s := startServer(t)
	c := s.client(t, s.account(owner, ownerPwd))
	ctx := context.Background()
	_, cur, err := c.New(ctx, "", mail.NewOptions{Folder: "Inbox"})
	if err != nil {
		t.Fatal(err)
	}
	subj := fmt.Sprintf("keyword %d", time.Now().UnixNano())
	s.deliver(t, mailtest.Incoming{From: connectAddr("ada@client.example"), Subject: subj, Body: "x"})
	got, _, err := c.New(ctx, cur, mail.NewOptions{Folder: "Inbox"})
	if err != nil || len(got) != 1 {
		t.Fatalf("New: %v %v", err, got)
	}
	if _, err := c.Label(ctx, labelReq(got[0].MessageID, "VIP Clients"), true); err != nil {
		t.Fatal(err)
	}
	again, _, err := c.New(ctx, cur, mail.NewOptions{Folder: "Inbox"})
	if err != nil || len(again) != 1 || len(again[0].Labels) != 1 || again[0].Labels[0] != "VIP_Clients" {
		t.Fatalf("labels after Label: %v %+v", err, again)
	}
}

// An email the owner sent is in Sent and the answer arrives in the Inbox: the
// thread read from the sent email finds both (Waiting on asks this to notice
// an answer).
func TestThreadOfASentEmailFindsTheAnswerInTheInbox(t *testing.T) {
	s := startServer(t)
	ctx := context.Background()
	raw, err := s.raw(t, owner, ownerPwd)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	_ = raw.Create("Sent", nil).Wait() // GreenMail has no Sent until one is made
	sentID := fmt.Sprintf("sent%d@example.test", time.Now().UnixNano())
	var h gomail.Header
	h.SetDate(time.Now().Add(-time.Hour))
	h.SetAddressList("From", []*gomail.Address{{Address: owner}})
	h.SetAddressList("To", []*gomail.Address{{Address: "ada@client.example"}})
	subject := "Signed contract " + sentID
	h.SetSubject(subject)
	h.SetMessageID(sentID)
	h.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	var buf bytes.Buffer
	w, err := gomail.CreateSingleInlineWriter(&buf, h)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(w, "Could you send it back by Friday?")
	w.Close()
	cmd := raw.Append("Sent", int64(buf.Len()), nil)
	cmd.Write(buf.Bytes())
	cmd.Close()
	if _, err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	s.deliver(t, mailtest.Incoming{From: packet.Address{Address: "ada@client.example"}, Subject: "Re: " + subject, Body: "Here it is.", InReplyTo: "<" + sentID + ">"})

	c := s.client(t, s.account(owner, ownerPwd))
	recent, err := c.Recent(ctx, mail.RecentOptions{Folder: "Sent", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var ref string
	for _, m := range recent {
		if m.Subject == subject {
			ref = m.MessageID
		}
	}
	if ref == "" {
		t.Fatalf("the sent email is not in Sent: %+v", recent)
	}
	th, err := c.Thread(ctx, ref, mail.ThreadOptions{MaxMessages: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(th.Messages) != 2 || !th.Messages[0].FromOwner || th.Messages[1].FromOwner || th.Messages[1].From.Address != "ada@client.example" || th.Messages[1].BodyText != "" {
		t.Fatalf("thread %+v", th.Messages)
	}
}
