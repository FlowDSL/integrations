package imapsmtp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/smtp"
	"net/textproto"
	"strings"
)

// smtpError is an SMTP reply code and text, without anything we sent.
type smtpError struct {
	Code int
	Msg  string
}

func (e *smtpError) Error() string { return fmt.Sprintf("smtp %d %s", e.Code, e.Msg) }

type smtpConn struct{ c *smtp.Client }

// smtpSession connects to the SMTP server over TLS (implicit or STARTTLS,
// never plain), authenticates and runs fn.
func (c *Client) smtpSession(ctx context.Context, fn func(*smtpConn) error) error {
	if c.smtp.host == "" {
		return ErrNoSMTP
	}
	conn, err := c.dial(ctx, c.smtp)
	if err != nil {
		return err
	}
	cfg, err := c.tlsConfig(c.smtp.host)
	if err != nil {
		conn.Close()
		return err
	}
	if c.smtp.implicit {
		tc := tls.Client(conn, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			conn.Close()
			return fmt.Errorf("imapsmtp: TLS with %s: %w", c.smtp.addr(), err)
		}
		conn = tc
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	sc, err := smtp.NewClient(conn, c.smtp.host)
	if err != nil {
		conn.Close()
		return smtpErr("greeting", err)
	}
	defer sc.Close()
	if !c.smtp.implicit {
		if ok, _ := sc.Extension("STARTTLS"); !ok {
			return ErrNoTLS
		}
		if err := sc.StartTLS(cfg); err != nil {
			return fmt.Errorf("imapsmtp: STARTTLS with %s: %w", c.smtp.addr(), err)
		}
	}
	ok, mechs := sc.Extension("AUTH")
	if !ok {
		return &Error{Op: "smtp auth", Err: errors.New("the SMTP server offers no sign-in")}
	}
	var auth smtp.Auth
	switch m := " " + strings.ToUpper(mechs) + " "; {
	case strings.Contains(m, " PLAIN "):
		auth = smtp.PlainAuth("", c.acct.Username, c.acct.Password, c.smtp.host)
	case strings.Contains(m, " LOGIN "):
		auth = &loginAuth{user: c.acct.Username, pass: c.acct.Password}
	default:
		return &Error{Op: "smtp auth", Err: fmt.Errorf("the SMTP server offers no password sign-in (%s)", strings.TrimSpace(mechs))}
	}
	if err := sc.Auth(auth); err != nil {
		var te *textproto.Error
		if errors.As(err, &te) && te.Code >= 500 {
			return ErrLoginRefused
		}
		return smtpErr("smtp auth", err)
	}
	if err := fn(&smtpConn{c: sc}); err != nil {
		return err
	}
	_ = sc.Quit()
	return nil
}

// sendMail transmits one message.
func (c *Client) sendMail(ctx context.Context, from string, rcpts []string, raw []byte) error {
	return c.smtpSession(ctx, func(s *smtpConn) error {
		if err := s.c.Mail(from); err != nil {
			return smtpErr("MAIL FROM", err)
		}
		for _, r := range rcpts {
			if err := s.c.Rcpt(r); err != nil {
				return smtpErr("RCPT TO", err)
			}
		}
		w, err := s.c.Data()
		if err != nil {
			return smtpErr("DATA", err)
		}
		if _, err := w.Write(raw); err != nil {
			return smtpErr("DATA", err)
		}
		return smtpErr("DATA", w.Close())
	})
}

func smtpErr(op string, err error) error {
	if err == nil {
		return nil
	}
	var te *textproto.Error
	if errors.As(err, &te) {
		return &Error{Op: op, Err: &smtpError{Code: te.Code, Msg: te.Msg}}
	}
	return fmt.Errorf("imapsmtp: %s: %w", op, err)
}

// loginAuth is the LOGIN mechanism, for servers without PLAIN. Like
// smtp.PlainAuth it only runs over TLS, which smtpSession guarantees.
type loginAuth struct{ user, pass string }

func (a *loginAuth) Start(si *smtp.ServerInfo) (string, []byte, error) {
	if !si.TLS {
		return "", nil, ErrNoTLS
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(from []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimSpace(string(from))) {
	case "username:", "user name", "username":
		return []byte(a.user), nil
	case "password:", "password":
		return []byte(a.pass), nil
	}
	return nil, errors.New("imapsmtp: unexpected LOGIN challenge")
}
