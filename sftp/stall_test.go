package sftp

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	pkgsftp "github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/flowdsl/integrations/connect"
)

// A hostile or broken server must not hold a run or a connect check: it
// can stop answering before its banner, after the handshake, or in the
// middle of a listing, and each case ends within the limits.

type stallMode int

const (
	stallBanner  stallMode = iota // accepts TCP, never sends anything
	stallSession                  // signs in, accepts the sftp subsystem, never answers SFTP
	stallList                     // answers SFTP, but a listing never finishes
)

// stallServer is an in-process SSH server for one mode; it returns its
// address and host key.
func stallServer(t *testing.T, mode stallMode) (string, ssh.PublicKey) {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold); ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveStall(c, cfg, mode, hold)
		}
	}()
	return ln.Addr().String(), signer.PublicKey()
}

func serveStall(c net.Conn, cfg *ssh.ServerConfig, mode stallMode, hold chan struct{}) {
	defer c.Close()
	if mode == stallBanner {
		<-hold
		return
	}
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, creqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for r := range creqs {
				_ = r.Reply(r.Type == "subsystem", nil)
				if r.Type != "subsystem" {
					continue
				}
				if mode == stallSession {
					<-hold
					return
				}
				srv := pkgsftp.NewRequestServer(ch, pkgsftp.Handlers{
					FileGet: stallHandlers{hold}, FilePut: stallHandlers{hold}, FileCmd: stallHandlers{hold}, FileList: stallHandlers{hold},
				})
				go func() { _ = srv.Serve() }()
			}
		}()
	}
}

// stallHandlers serve a root folder that exists; a listing never ends.
type stallHandlers struct{ hold chan struct{} }

func (h stallHandlers) Fileread(*pkgsftp.Request) (io.ReaderAt, error) {
	<-h.hold
	return nil, os.ErrClosed
}
func (h stallHandlers) Filewrite(*pkgsftp.Request) (io.WriterAt, error) {
	<-h.hold
	return nil, os.ErrClosed
}
func (h stallHandlers) Filecmd(*pkgsftp.Request) error { <-h.hold; return os.ErrClosed }
func (h stallHandlers) Filelist(r *pkgsftp.Request) (pkgsftp.ListerAt, error) {
	if r.Method == "Stat" || r.Method == "Lstat" {
		return dirLister{}, nil
	}
	<-h.hold
	return nil, os.ErrClosed
}

type dirLister struct{}

func (dirLister) ListAt(fs []os.FileInfo, off int64) (int, error) {
	if off > 0 {
		return 0, io.EOF
	}
	fs[0] = dirInfo{}
	return 1, io.EOF
}

type dirInfo struct{}

func (dirInfo) Name() string       { return "/" }
func (dirInfo) Size() int64        { return 0 }
func (dirInfo) Mode() os.FileMode  { return os.ModeDir | 0o755 }
func (dirInfo) ModTime() time.Time { return time.Time{} }
func (dirInfo) IsDir() bool        { return true }
func (dirInfo) Sys() any           { return nil }

func stallAccount(t *testing.T, addr string, key ssh.PublicKey) connect.Account {
	host, port, _ := net.SplitHostPort(addr)
	p, _ := strconv.Atoi(port)
	return connect.Account{Kind: connect.KindFileStore, Provider: connect.SFTP, Host: host, Port: p, Username: "u", Password: "p",
		HostKey: string(ssh.MarshalAuthorizedKey(key)), Root: "/"}
}

func within(t *testing.T, limit time.Duration, f func()) {
	t.Helper()
	done := make(chan struct{})
	start := time.Now()
	go func() { f(); close(done) }()
	select {
	case <-done:
		t.Logf("returned after %v", time.Since(start).Round(time.Millisecond))
	case <-time.After(limit):
		t.Fatalf("still waiting after %v", limit)
	}
}

func TestStallingServersEnd(t *testing.T) {
	short := WithTimeouts(time.Second, 500*time.Millisecond, 2*time.Second)
	for name, mode := range map[string]stallMode{"before its banner": stallBanner, "after sign-in": stallSession} {
		t.Run(name, func(t *testing.T) {
			addr, key := stallServer(t, mode)
			a := stallAccount(t, addr, key)
			within(t, 5*time.Second, func() {
				if _, err := Open(context.Background(), a, AllowPrivateHosts(), short); err == nil {
					t.Error("Open on a stalled server returned no error")
				}
			})
			// A connect check with only the caller's deadline (the API's
			// 30 s, here 1 s) and the default limits also ends on time.
			within(t, 5*time.Second, func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if _, _, err := Check(ctx, a, "", AllowPrivateHosts()); err == nil {
					t.Error("Check on a stalled server returned no error")
				}
			})
		})
	}

	t.Run("in a listing", func(t *testing.T) {
		addr, key := stallServer(t, stallList)
		a := stallAccount(t, addr, key)
		st, err := Open(context.Background(), a, AllowPrivateHosts(), WithTimeouts(time.Second, 10*time.Second, 2*time.Second))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()
		within(t, 5*time.Second, func() {
			_, err := st.List(context.Background(), "")
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("List = %v, want a deadline error", err)
			}
		})
	})

	t.Run("cancelled by the caller", func(t *testing.T) {
		addr, key := stallServer(t, stallList)
		a := stallAccount(t, addr, key)
		st, err := Open(context.Background(), a, AllowPrivateHosts())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		within(t, 3*time.Second, func() {
			if _, err := st.List(ctx, ""); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("List = %v, want the caller's deadline", err)
			}
		})
	})
}
