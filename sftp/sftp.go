// Package sftp is the SFTP provider of file stores (provider "sftp",
// profile kind file-store). It speaks SFTP only: after the SSH handshake it
// asks for the "sftp" subsystem and nothing else. It never opens a shell,
// runs a command, forwards a port or an agent.
//
// The rules it keeps on top of package files:
//
//   - the server's host key must be the pinned one (connect.Account.HostKey);
//     any other key is files.ErrHostKeyChanged, which asks the owner to
//     connect again. Check, used when the owner connects, reads the key
//     and compares it with the fingerprint the owner typed, if any;
//   - the server's address is checked after DNS (egress.Dialer): private,
//     loopback, link-local and metadata addresses are refused;
//   - the connected folder is resolved by the server once (realpath), and
//     every folder a path goes through must resolve inside it, so a link
//     in a folder can't lead out of it; links themselves are skipped when
//     listing and refused when reading or writing;
//   - a new file is written under a temporary name and renamed into place,
//     and a plain rename never replaces a file, so a file already there is
//     files.ErrExists and is left as it was.
package sftp

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	pkgsftp "github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/egress"
	"github.com/flowdsl/integrations/files"
)

// DefaultPort is SFTP's port when an account sets none.
const DefaultPort = 22

// Time limits. A server can't hold a run or a connect check longer than
// these, however it answers (or doesn't):
//
//   - dialTimeout: the TCP connection;
//   - handshakeTimeout: the whole SSH handshake and sign-in;
//   - idleTimeout: each read and each write on the connection (a server
//     that stops sending, or stops reading, ends the session);
//   - opTimeout: the whole of one operation (opening the SFTP session and
//     resolving the folder, a listing, a read, a write), so a server that
//     sends a byte now and then can't keep one going either.
//
// An operation also ends when its context does; the session is then closed.
const (
	dialTimeout      = 10 * time.Second
	handshakeTimeout = 15 * time.Second
	idleTimeout      = 30 * time.Second
	opTimeout        = 60 * time.Second
)

// tempPrefix starts the name of a file being written; List skips such
// names, so file-new never hands out a half-written file of ours.
const tempPrefix = ".coded-"

func init() { files.Register(connect.SFTP, Opener()) }

// Option changes how the provider connects.
type Option func(*options)

type options struct {
	allowPrivate bool
	dial         func(ctx context.Context, network, addr string) (net.Conn, error)
	handshake    time.Duration
	idle         time.Duration
	op           time.Duration
}

// WithTimeouts replaces the handshake, idle and operation limits (tests).
func WithTimeouts(handshake, idle, op time.Duration) Option {
	return func(o *options) { o.handshake, o.idle, o.op = handshake, idle, op }
}

// AllowPrivateHosts lets the provider connect to loopback and private
// addresses: tests and self-hosted setups only. A public host never sets
// it, or an account could reach the host's own network.
func AllowPrivateHosts() Option { return func(o *options) { o.allowPrivate = true } }

// Opener returns the files.Opener for these options. A host registers its
// own with files.Register(connect.SFTP, sftp.Opener(...)).
func Opener(opts ...Option) files.Opener {
	return func(ctx context.Context, a connect.Account) (files.Store, error) {
		return Open(ctx, a, opts...)
	}
}

func build(opts []Option) options {
	var o options
	for _, f := range opts {
		f(&o)
	}
	if o.dial == nil {
		o.dial = egress.Dialer(dialTimeout, o.allowPrivate).DialContext
	}
	if o.handshake <= 0 {
		o.handshake = handshakeTimeout
	}
	if o.idle <= 0 {
		o.idle = idleTimeout
	}
	if o.op <= 0 {
		o.op = opTimeout
	}
	return o
}

// idleConn gives every read and write on the connection its own deadline,
// so a server that goes quiet (or stops reading) ends the session instead
// of holding it. The SSH client reads in the background all the time, so
// an idle session also ends after the limit: sessions here are short, one
// node call each.
type idleConn struct {
	net.Conn
	idle time.Duration
}

func (c idleConn) Read(b []byte) (int, error) {
	_ = c.Conn.SetReadDeadline(time.Now().Add(c.idle))
	return c.Conn.Read(b)
}

func (c idleConn) Write(b []byte) (int, error) {
	_ = c.Conn.SetWriteDeadline(time.Now().Add(c.idle))
	return c.Conn.Write(b)
}

// closeWhen closes c when ctx ends, until stop is called. A blocked SFTP
// call (pkg/sftp mostly takes no context) then returns at once.
func closeWhen(ctx context.Context, c io.Closer) (stop func()) {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			select {
			case <-done: // stopped first: a normal end
			default:
				_ = c.Close()
			}
		case <-done:
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}

// Address checks an account's host and port and returns host:port.
func Address(a connect.Account, allowPrivate bool) (string, error) {
	host := strings.TrimSpace(a.Host)
	if allowPrivate {
		host = strings.ToLower(strings.Trim(host, "[]"))
		if host == "" {
			return "", &files.InvalidError{Reason: "the server's host name is missing"}
		}
	} else {
		var err error
		if host, err = egress.ServerHost(host); err != nil {
			if errors.Is(err, egress.ErrBlockedHost) {
				return "", err
			}
			return "", &files.InvalidError{Reason: "the server's host name is not valid"}
		}
	}
	port := a.Port
	if port == 0 {
		port = DefaultPort
	}
	if port < 1 || port > 65535 {
		return "", &files.InvalidError{Reason: "the port is a number from 1 to 65535"}
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// auth turns the account's password or private key into SSH sign-in
// methods. A private key is tried first.
func auth(a connect.Account) ([]ssh.AuthMethod, error) {
	var out []ssh.AuthMethod
	if a.PrivateKey != "" {
		var signer ssh.Signer
		var err error
		if a.Passphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(a.PrivateKey), []byte(a.Passphrase))
		} else {
			signer, err = ssh.ParsePrivateKey([]byte(a.PrivateKey))
		}
		var missing *ssh.PassphraseMissingError
		switch {
		case errors.As(err, &missing):
			return nil, ErrPassphraseNeeded
		case err != nil:
			return nil, ErrBadKey
		}
		out = append(out, ssh.PublicKeys(signer))
	}
	if a.Password != "" {
		// The SSH password method only; a server that asks through
		// keyboard-interactive (a second factor, say) can't be answered by
		// a flow.
		out = append(out, ssh.Password(a.Password))
	}
	if len(out) == 0 {
		return nil, &files.InvalidError{Reason: "the account has no password or private key"}
	}
	return out, nil
}

// Errors about the account's sign-in. ErrSignIn wraps
// connect.ErrNeedsReconnect: the server refused the password or key.
var (
	ErrSignIn           = fmt.Errorf("sftp: the server refused the user name, password or key: %w", connect.ErrNeedsReconnect)
	ErrBadKey           = errors.New("sftp: the private key can't be read (or its passphrase is wrong)")
	ErrPassphraseNeeded = errors.New("sftp: the private key is encrypted and needs its passphrase")
	ErrNoSFTP           = errors.New("sftp: the server does not offer SFTP")
)

// pinnedKey parses the pinned host key.
func pinnedKey(line string) (ssh.PublicKey, error) {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil, &files.InvalidError{Reason: "the account has no pinned host key"}
	}
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return nil, &files.InvalidError{Reason: "the pinned host key can't be read"}
	}
	return k, nil
}

// preferred are the host key algorithms asked for before a key is pinned:
// the server shows its ed25519 key when it has one.
var preferred = []string{
	ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521,
	ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256,
}

// algorithms are the host key algorithms that make the server show the
// key of the pinned type (an RSA key signs with SHA-2).
func algorithms(k ssh.PublicKey) []string {
	if k.Type() == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
	}
	return []string{k.Type()}
}

// connect dials, checks the host key with check and signs in.
func connectSSH(ctx context.Context, o options, addr, user string, methods []ssh.AuthMethod, algos []string, check ssh.HostKeyCallback) (*ssh.Client, error) {
	raw, err := o.dial(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	conn := idleConn{Conn: raw, idle: o.idle}
	// The whole handshake is bounded too, not only each read: a server
	// that sends its banner a byte at a time is cut off.
	hctx, cancel := context.WithTimeout(ctx, o.handshake)
	defer cancel()
	stop := closeWhen(hctx, raw)
	cfg := &ssh.ClientConfig{
		User:              user,
		Auth:              methods,
		HostKeyCallback:   check,
		HostKeyAlgorithms: algos,
		Timeout:           o.handshake,
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	stop()
	if err != nil {
		raw.Close()
		if hctx.Err() != nil && ctx.Err() == nil {
			return nil, fmt.Errorf("sftp: the handshake took longer than %s: %w", o.handshake, context.DeadlineExceeded)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return ssh.NewClient(c, chans, reqs), nil
}

// signInError says which part of the handshake failed.
func signInError(err error) error {
	switch {
	case errors.Is(err, files.ErrHostKeyChanged), errors.Is(err, egress.ErrBlockedHost):
		return err
	case strings.Contains(err.Error(), "unable to authenticate"):
		return ErrSignIn
	}
	return err
}

// Store is an open SFTP session on one account's folder.
type Store struct {
	ssh       *ssh.Client
	c         *pkgsftp.Client
	root      string // as the server resolved it
	op        time.Duration
	stopWatch func() // the watch that closes the session when Open's ctx ends
}

// bound runs one operation under its own time limit: the session is
// closed if ctx ends or the limit passes first, and the error says so.
func (s *Store) bound(ctx context.Context, f func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, s.op)
	defer cancel()
	stop := closeWhen(ctx, s.ssh)
	err := f(ctx)
	stop()
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("sftp: the server did not finish in time: %w", ctx.Err())
	}
	return err
}

// Open connects to the account's server, checks its host key against the
// pinned one, signs in and resolves the connected folder.
func Open(ctx context.Context, a connect.Account, opts ...Option) (*Store, error) {
	o := build(opts)
	addr, err := Address(a, o.allowPrivate)
	if err != nil {
		return nil, err
	}
	want, err := pinnedKey(a.HostKey)
	if err != nil {
		return nil, err
	}
	methods, err := auth(a)
	if err != nil {
		return nil, err
	}
	check := func(_ string, _ net.Addr, got ssh.PublicKey) error {
		if got.Type() != want.Type() || subtle.ConstantTimeCompare(got.Marshal(), want.Marshal()) != 1 {
			return files.ErrHostKeyChanged
		}
		return nil
	}
	sc, err := connectSSH(ctx, o, addr, a.Username, methods, algorithms(want), check)
	if err != nil {
		return nil, signInError(err)
	}
	st, err := session(ctx, o, sc, a.Root)
	if err != nil {
		sc.Close()
		return nil, err
	}
	st.stopWatch = closeWhen(ctx, sc)
	return st, nil
}

// session opens SFTP on the connection and resolves the folder, within one
// operation's time limit.
func session(ctx context.Context, o options, sc *ssh.Client, root string) (*Store, error) {
	st := &Store{ssh: sc, op: o.op}
	err := st.bound(ctx, func(context.Context) error {
		var err error
		st.c, st.root, err = openSFTP(sc, root)
		return err
	})
	if err != nil {
		if st.c != nil {
			st.c.Close()
		}
		return nil, err
	}
	return st, nil
}

func openSFTP(sc *ssh.Client, root string) (*pkgsftp.Client, string, error) {
	c, err := pkgsftp.NewClient(sc)
	if err != nil {
		return nil, "", ErrNoSFTP
	}
	root = strings.TrimSpace(root)
	if root == "" {
		root = "."
	}
	if strings.ContainsAny(root, "\x00\r\n") {
		c.Close()
		return nil, "", &files.InvalidError{Reason: "the folder is not a valid path"}
	}
	real, err := c.RealPath(root)
	if err != nil {
		c.Close()
		return nil, "", mapErr(err)
	}
	fi, err := c.Stat(real)
	if err != nil {
		c.Close()
		return nil, "", mapErr(err)
	}
	if !fi.IsDir() {
		c.Close()
		return nil, "", &files.InvalidError{Reason: "the connected folder is not a folder"}
	}
	return c, real, nil
}

// Close ends the SFTP session and the SSH connection.
func (s *Store) Close() error {
	if s.stopWatch != nil {
		s.stopWatch()
	}
	err := s.c.Close()
	if e := s.ssh.Close(); err == nil {
		err = e
	}
	return err
}

// Root is the connected folder as the server resolved it.
func (s *Store) Root() string { return s.root }

// dir resolves a folder (relative to the root) on the server and checks
// it is still inside the root: a link to a folder elsewhere is refused.
func (s *Store) dir(rel string) (string, error) {
	full := files.Join(s.root, rel)
	if rel == "" {
		return full, nil
	}
	real, err := s.c.RealPath(full)
	if err != nil {
		return "", mapErr(err)
	}
	if !files.Within(s.root, real) {
		return "", files.ErrOutsideRoot
	}
	return real, nil
}

// file resolves a file's folder and returns the file's full path in it.
func (s *Store) file(rel string) (string, error) {
	rel, err := files.CleanPath(rel, false)
	if err != nil {
		return "", err
	}
	d := s.root
	if parent := path.Dir(rel); parent != "." {
		d, err = s.dir(parent)
	}
	if err != nil {
		return "", err
	}
	return path.Join(d, path.Base(rel)), nil
}

// list returns the regular files directly in dir. Folders, links, other
// entries and this provider's own temporary files are left out.
func (s *Store) list(ctx context.Context, dir string) ([]files.Entry, error) {
	dir, err := files.CleanPath(dir, true)
	if err != nil {
		return nil, err
	}
	full, err := s.dir(dir)
	if err != nil {
		return nil, err
	}
	infos, err := s.c.ReadDirContext(ctx, full)
	if err != nil {
		return nil, mapErr(err)
	}
	if len(infos) > files.MaxEntries {
		return nil, files.ErrFolderTooLarge
	}
	out := make([]files.Entry, 0, len(infos))
	for _, fi := range infos {
		name := fi.Name()
		if !fi.Mode().IsRegular() || strings.HasPrefix(name, tempPrefix) || files.CheckName(name) != nil {
			continue
		}
		out = append(out, files.Entry{Path: files.Join(dir, name), Size: fi.Size(), ModifiedAt: fi.ModTime().UTC()})
	}
	return out, nil
}

// read returns the file's content, at most max bytes.
func (s *Store) read(ctx context.Context, rel string, max int64) ([]byte, files.Entry, error) {
	full, err := s.file(rel)
	if err != nil {
		return nil, files.Entry{}, err
	}
	fi, err := s.c.Lstat(full)
	if err != nil {
		return nil, files.Entry{}, mapErr(err)
	}
	if !fi.Mode().IsRegular() {
		return nil, files.Entry{}, files.ErrNotAFile
	}
	if fi.Size() > max {
		return nil, files.Entry{}, files.ErrTooLarge
	}
	f, err := s.c.OpenFile(full, os.O_RDONLY)
	if err != nil {
		return nil, files.Entry{}, mapErr(err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(readerCtx{ctx, f}, max+1))
	if err != nil {
		return nil, files.Entry{}, mapErr(err)
	}
	if int64(len(b)) > max {
		return nil, files.Entry{}, files.ErrTooLarge
	}
	return b, files.Entry{Path: rel, Size: int64(len(b)), ModifiedAt: fi.ModTime().UTC()}, nil
}

type readerCtx struct {
	ctx context.Context
	r   io.Reader
}

func (r readerCtx) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// write stores data as rel: written under a temporary name in the same
// folder, then renamed into place. Create uses a plain SFTP rename, which
// never replaces a file; Replace needs the server's posix-rename
// extension (OpenSSH has it).
func (s *Store) write(ctx context.Context, rel string, data []byte, mode files.Mode) (files.Entry, error) {
	if int64(len(data)) > files.MaxBytes {
		return files.Entry{}, files.ErrTooLarge
	}
	full, err := s.file(rel)
	if err != nil {
		return files.Entry{}, err
	}
	fi, err := s.c.Lstat(full)
	switch {
	case err == nil && !fi.Mode().IsRegular():
		return files.Entry{}, files.ErrNotAFile
	case err == nil && mode == files.Create:
		return files.Entry{}, files.ErrExists
	case err != nil && !errors.Is(mapErr(err), files.ErrNotFound):
		return files.Entry{}, mapErr(err)
	}
	if mode == files.Replace {
		if _, ok := s.c.HasExtension("posix-rename@openssh.com"); !ok {
			return files.Entry{}, &files.InvalidError{Reason: "the server can't replace a file in one step (no posix-rename); write new files only"}
		}
	}
	tmp := path.Join(path.Dir(full), tempPrefix+randomName()+".part")
	f, err := s.c.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return files.Entry{}, mapErr(err)
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = ctx.Err()
	}
	if werr == nil {
		if mode == files.Replace {
			werr = s.c.PosixRename(tmp, full)
		} else {
			werr = s.c.Rename(tmp, full)
		}
	}
	if werr != nil {
		// Our own temporary file only; nothing else is ever removed.
		_ = s.c.Remove(tmp)
		if mode == files.Create {
			if _, err := s.c.Lstat(full); err == nil {
				return files.Entry{}, files.ErrExists
			}
		}
		return files.Entry{}, mapErr(werr)
	}
	out := files.Entry{Path: rel, Size: int64(len(data)), ModifiedAt: time.Now().UTC()}
	if fi, err := s.c.Lstat(full); err == nil {
		out.ModifiedAt = fi.ModTime().UTC()
	}
	return out, nil
}

// List, Read and Write each run within one operation's time limit (bound).

// List returns the regular files directly in dir (see list).
func (s *Store) List(ctx context.Context, dir string) (out []files.Entry, err error) {
	err = s.bound(ctx, func(ctx context.Context) error { out, err = s.list(ctx, dir); return err })
	return out, err
}

// Read returns the file's content, at most max bytes (see read).
func (s *Store) Read(ctx context.Context, rel string, max int64) (b []byte, e files.Entry, err error) {
	err = s.bound(ctx, func(ctx context.Context) error { b, e, err = s.read(ctx, rel, max); return err })
	return b, e, err
}

// Write stores data as rel (see write).
func (s *Store) Write(ctx context.Context, rel string, data []byte, mode files.Mode) (e files.Entry, err error) {
	err = s.bound(ctx, func(ctx context.Context) error { e, err = s.write(ctx, rel, data, mode); return err })
	return e, err
}

// mapErr turns SFTP status codes into the files errors.
func mapErr(err error) error {
	var se *pkgsftp.StatusError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%w: %v", files.ErrNotFound, err)
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("%w: %v", files.ErrDenied, err)
	case errors.As(err, &se) && se.FxCode() == pkgsftp.ErrSSHFxNoSuchFile:
		return fmt.Errorf("%w: %v", files.ErrNotFound, err)
	case errors.As(err, &se) && se.FxCode() == pkgsftp.ErrSSHFxPermissionDenied:
		return fmt.Errorf("%w: %v", files.ErrDenied, err)
	}
	return err
}
