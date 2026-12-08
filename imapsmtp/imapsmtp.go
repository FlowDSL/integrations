// Package imapsmtp is the provider for any mailbox reached over IMAP (read,
// label, move, draft) and SMTP (send): custom domains, Fastmail, iCloud,
// Yahoo, Mailu and the like. It implements mail.Mailbox with the account's
// user name and password, usually an app password.
//
// Importing the package registers it for the "imap-smtp" provider:
//
//	import _ "github.com/flowdsl/integrations/imapsmtp"
//
// The rules it keeps:
//
//   - TLS always. Port 993 (IMAP) and 465 (SMTP) use TLS from the first
//     byte; 143, 587 and 25 must upgrade with STARTTLS, and a server that
//     doesn't offer it is refused. Other ports follow the account's
//     "security" setting. Nothing is ever sent in the clear.
//   - Public servers only, by default. The dialer refuses loopback, private,
//     link-local, carrier-grade NAT and other non-public addresses after DNS
//     resolution, so an account can't point a host's runner at its own
//     network. Hosts that need otherwise (tests, a self-hosted server on the
//     same network) say so with AllowPrivateHosts.
//   - One connection per operation, closed when it returns.
//   - The password is never logged, and errors never contain it.
package imapsmtp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	_ "github.com/emersion/go-message/charset" // decode non-UTF-8 headers and bodies

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
)

func init() { mail.Register(connect.IMAPSMTP, Opener()) }

// Option configures a Client.
type Option func(*options)

type options struct {
	roots        *x509.CertPool
	tlsConfig    *tls.Config
	allowPrivate bool
	now          func() time.Time
	timeout      time.Duration
}

// WithRootCAs trusts these certificate authorities instead of the system's
// (a private CA for a self-hosted server).
func WithRootCAs(p *x509.CertPool) Option { return func(o *options) { o.roots = p } }

// WithTLSConfig sets the TLS configuration (tests). ServerName and the
// minimum version are set by the client. A configuration that skips
// verification must verify the peer itself (VerifyConnection or
// VerifyPeerCertificate), or every dial fails.
func WithTLSConfig(c *tls.Config) Option { return func(o *options) { o.tlsConfig = c } }

// AllowPrivateHosts lets the client connect to loopback and private
// addresses (tests, development, a server on the host's own network).
func AllowPrivateHosts() Option { return func(o *options) { o.allowPrivate = true } }

// WithClock sets the clock (tests).
func WithClock(now func() time.Time) Option { return func(o *options) { o.now = now } }

// WithTimeout bounds each network operation when the context has no
// earlier deadline. The default is one minute.
func WithTimeout(d time.Duration) Option { return func(o *options) { o.timeout = d } }

// Opener returns a mail.Opener with these options. A host re-registers the
// provider to change them:
//
//	mail.Register(connect.IMAPSMTP, imapsmtp.Opener(imapsmtp.WithRootCAs(pool)))
func Opener(opts ...Option) mail.Opener {
	return func(_ context.Context, a connect.Account) (mail.Mailbox, error) { return New(a, opts...) }
}

// Client is one IMAP + SMTP account. It implements mail.Mailbox.
type Client struct {
	acct connect.Account
	opt  options
	imap endpoint
	smtp endpoint // zero when the account has no SMTP server: no send
}

var _ mail.Mailbox = (*Client)(nil)

type endpoint struct {
	host     string
	port     int
	implicit bool // TLS from the first byte; otherwise STARTTLS, required
}

func (e endpoint) addr() string { return net.JoinHostPort(e.host, strconv.Itoa(e.port)) }

// ErrNoSMTP means the account has no SMTP server, so it can't send.
var ErrNoSMTP = errors.New("imapsmtp: the account has no SMTP server, so it can't send")

// ErrLoginRefused means the server refused the user name or password. It
// matches connect.ErrNeedsReconnect.
var ErrLoginRefused = fmt.Errorf("%w: the server refused the user name or password", connect.ErrNeedsReconnect)

// ErrBlockedHost means the host resolves to an address the client won't
// connect to (see AllowPrivateHosts).
var ErrBlockedHost = errors.New("imapsmtp: the server's address is not a public internet address")

// ErrNoTLS means the server offers no way to encrypt the connection.
var ErrNoTLS = errors.New("imapsmtp: the server does not offer TLS (STARTTLS), and plain-text connections are refused")

// New returns a client for a resolved imap-smtp account.
func New(acct connect.Account, opts ...Option) (*Client, error) {
	if acct.Provider != connect.IMAPSMTP {
		return nil, fmt.Errorf("imapsmtp: account provider is %q, want %q", acct.Provider, connect.IMAPSMTP)
	}
	c := &Client{acct: acct, opt: options{now: time.Now, timeout: time.Minute}}
	for _, o := range opts {
		o(&c.opt)
	}
	if c.acct.Username == "" {
		c.acct.Username = acct.Address
	}
	if c.acct.Username == "" || acct.Password == "" {
		return nil, fmt.Errorf("imapsmtp: %w: user name and password are required", connect.ErrNeedsReconnect)
	}
	var err error
	if c.imap, err = endpointFor(acct.IMAPHost, acct.IMAPPort, acct.Security, 993, 143); err != nil {
		return nil, fmt.Errorf("imapsmtp: IMAP server: %w", err)
	}
	if acct.SMTPHost != "" {
		if c.smtp, err = endpointFor(acct.SMTPHost, acct.SMTPPort, acct.Security, 465, 587, 25); err != nil {
			return nil, fmt.Errorf("imapsmtp: SMTP server: %w", err)
		}
	}
	return c, nil
}

// endpointFor picks TLS or STARTTLS: the well-known implicit-TLS port, the
// well-known STARTTLS ports, else the account's security setting.
func endpointFor(host string, port int, security string, implicitPort int, startTLSPorts ...int) (endpoint, error) {
	host = strings.TrimSpace(host)
	if host == "" || strings.ContainsAny(host, "/@ :") && net.ParseIP(host) == nil {
		return endpoint{}, errors.New("a host name is required")
	}
	if port == 0 {
		port = implicitPort
		if security == "starttls" {
			port = startTLSPorts[0]
		}
	}
	if port < 1 || port > 65535 {
		return endpoint{}, errors.New("port must be between 1 and 65535")
	}
	e := endpoint{host: host, port: port}
	switch {
	case port == implicitPort:
		e.implicit = true
	case contains(startTLSPorts, port):
		e.implicit = false
	case security == "" || security == "tls":
		e.implicit = true
	case security == "starttls":
		e.implicit = false
	default:
		return endpoint{}, fmt.Errorf("security must be tls or starttls, not %q", security)
	}
	return e, nil
}

func contains(ns []int, n int) bool {
	for _, x := range ns {
		if x == n {
			return true
		}
	}
	return false
}

func (c *Client) now() time.Time { return c.opt.now().UTC() }

func (c *Client) tlsConfig(host string) (*tls.Config, error) {
	cfg := &tls.Config{}
	if c.opt.tlsConfig != nil {
		cfg = c.opt.tlsConfig.Clone()
	}
	if cfg.InsecureSkipVerify && cfg.VerifyConnection == nil && cfg.VerifyPeerCertificate == nil {
		return nil, errors.New("imapsmtp: refusing a TLS configuration that verifies nothing")
	}
	if c.opt.roots != nil {
		cfg.RootCAs = c.opt.roots
	}
	cfg.ServerName = host
	if cfg.MinVersion < tls.VersionTLS12 {
		cfg.MinVersion = tls.VersionTLS12
	}
	return cfg, nil
}

// dial connects to the endpoint (TCP only; TLS is the caller's) through the
// address guard, with the context's deadline on the connection.
func (c *Client) dial(ctx context.Context, e endpoint) (net.Conn, error) {
	d := &net.Dialer{Timeout: 20 * time.Second}
	if !c.opt.allowPrivate {
		d.Control = guard
	}
	conn, err := d.DialContext(ctx, "tcp", e.addr())
	if err != nil {
		if errors.Is(err, ErrBlockedHost) {
			return nil, ErrBlockedHost
		}
		return nil, fmt.Errorf("imapsmtp: connect to %s: %w", e.addr(), err)
	}
	deadline := time.Now().Add(c.opt.timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	return conn, nil
}

// guard runs after DNS resolution, on the address actually dialled, so a
// name that resolves (or re-resolves) to a private address is refused.
func guard(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return ErrBlockedHost
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !Public(ip) {
		return ErrBlockedHost
	}
	return nil
}

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT, tailnets
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64 can reach private IPv4
	netip.MustParsePrefix("2001:db8::/32"),
}

// Public reports whether ip is a public unicast address.
func Public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// session opens an authenticated IMAP connection, runs fn and logs out.
func (c *Client) session(ctx context.Context, fn func(s *session) error) error {
	conn, err := c.dial(ctx, c.imap)
	if err != nil {
		return err
	}
	cfg, err := c.tlsConfig(c.imap.host)
	if err != nil {
		conn.Close()
		return err
	}
	opts := &imapclient.Options{TLSConfig: cfg}
	var ic *imapclient.Client
	if c.imap.implicit {
		tc := tls.Client(conn, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			conn.Close()
			return fmt.Errorf("imapsmtp: TLS with %s: %w", c.imap.addr(), err)
		}
		ic = imapclient.New(tc, opts)
	} else {
		if ic, err = imapclient.NewStartTLS(conn, opts); err != nil {
			return fmt.Errorf("imapsmtp: STARTTLS with %s: %w", c.imap.addr(), noTLS(err))
		}
	}
	stop := context.AfterFunc(ctx, func() { ic.Close() })
	defer stop()
	defer ic.Close()
	if err := ic.WaitGreeting(); err != nil {
		return fmt.Errorf("imapsmtp: IMAP greeting: %w", err)
	}
	if err := ic.Login(c.acct.Username, c.acct.Password).Wait(); err != nil {
		var ie *imap.Error
		if errors.As(err, &ie) && (ie.Type == imap.StatusResponseTypeNo || ie.Type == imap.StatusResponseTypeBad) {
			if ie.Code == imap.ResponseCodeUnavailable {
				return &Error{Op: "login", Err: err}
			}
			return ErrLoginRefused
		}
		return fmt.Errorf("imapsmtp: login: %w", err)
	}
	s := &session{c: c, ic: ic}
	err = fn(s)
	if ctx.Err() != nil && err != nil {
		return fmt.Errorf("imapsmtp: %w", ctx.Err())
	}
	if err == nil {
		_ = ic.Logout().Wait()
	}
	return err
}

func noTLS(err error) error {
	if err != nil && strings.Contains(strings.ToUpper(err.Error()), "STARTTLS") {
		return fmt.Errorf("%w (%v)", ErrNoTLS, err)
	}
	return err
}

// Error is an IMAP or SMTP failure that is not a network error.
type Error struct {
	Op  string
	Err error
}

func (e *Error) Error() string { return "imapsmtp: " + e.Op + ": " + e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// Temporary reports whether a later try may succeed: the server said it is
// busy or unavailable, or SMTP answered 4xx.
func (e *Error) Temporary() bool {
	var ie *imap.Error
	if errors.As(e.Err, &ie) {
		switch ie.Code {
		case imap.ResponseCodeUnavailable, imap.ResponseCodeInUse, imap.ResponseCodeServerBug, imap.ResponseCodeLimit:
			return true
		}
		return false
	}
	var se *smtpError
	if errors.As(e.Err, &se) {
		return se.Code >= 400 && se.Code < 500
	}
	return false
}

// RateLimited reports whether the server asked us to slow down.
func (e *Error) RateLimited() bool {
	var ie *imap.Error
	if errors.As(e.Err, &ie) {
		return ie.Code == imap.ResponseCodeLimit
	}
	var se *smtpError
	return errors.As(e.Err, &se) && se.Code == 421 || errors.As(e.Err, &se) && se.Code == 450 && strings.Contains(strings.ToLower(se.Msg), "rate")
}

// Check logs in to the IMAP server (and the SMTP server, when the account
// has one) and logs out, changing nothing. Hosts call it before saving an
// account, so a wrong password or host is reported at once.
func Check(ctx context.Context, acct connect.Account, opts ...Option) error {
	c, err := New(acct, opts...)
	if err != nil {
		return err
	}
	if err := c.session(ctx, func(s *session) error {
		_, err := s.ic.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait()
		return s.wrap("examine INBOX", err)
	}); err != nil {
		return err
	}
	if c.smtp.host == "" {
		return nil
	}
	return c.smtpSession(ctx, func(*smtpConn) error { return nil })
}
