package sftp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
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

	"golang.org/x/crypto/ssh"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/egress"
	"github.com/flowdsl/integrations/files"
)

// These tests run against a throwaway OpenSSH server in a container: an
// Alpine image from the registry mirror with openssh-server added at start.
// Nothing real is reached, and every password and key is made up here.
//
//	SFTP_TEST_IMAGE    Alpine-based image to run (default: the mirror's)
//	SFTP_TEST_REQUIRE  1: fail instead of skipping when Docker or the image is missing
const defaultImage = "hel:5000/mirror/alpine/socat:latest-6b3f31694b0b"

const (
	user     = "owner"
	password = "made-up-password-1"
)

type server struct {
	port    int
	name    string
	keyPEM  string // the owner's private key (made up here)
	hostFP  string // the server's ed25519 key fingerprint, from ssh-keygen in the container
	hostKey string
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
	srvOnce.Do(func() { srv, srvErr = runServer() })
	if srvErr != nil {
		if os.Getenv("SFTP_TEST_REQUIRE") == "1" {
			t.Fatalf("SFTP test server: %v", srvErr)
		}
		t.Skipf("SFTP test server not available: %v", srvErr)
	}
	return srv
}

func runServer() (*server, error) {
	if _, err := exec.LookPath("docker"); err != nil {
		return nil, err
	}
	image := os.Getenv("SFTP_TEST_IMAGE")
	if image == "" {
		image = defaultImage
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		return nil, err
	}
	sshPub, _ := ssh.NewPublicKey(pub)
	authorized := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	// /srv/drop is the folder the account connects to. Inside it: in/ with
	// files, a link to a file outside, a link to a folder outside; out/ for
	// writes. /srv/secret is outside and must stay out of reach.
	script := strings.Join([]string{
		"set -e",
		"apk add --no-cache openssh-server openssh-sftp-server >/dev/null",
		"ssh-keygen -A >/dev/null",
		"adduser -D -s /bin/sh " + user,
		"echo '" + user + ":" + password + "' | chpasswd",
		"mkdir -p /home/" + user + "/.ssh",
		"echo '" + authorized + "' > /home/" + user + "/.ssh/authorized_keys",
		"chown -R " + user + " /home/" + user + " && chmod 700 /home/" + user + "/.ssh",
		"mkdir -p /srv/drop/in/sub /srv/drop/out /srv/secret",
		"echo outside > /srv/secret/s.txt",
		"printf 'id,total\\n1,9.50\\n' > /srv/drop/in/a.csv",
		"printf 'notes' > /srv/drop/in/b.txt",
		"head -c 3000 /dev/zero > /srv/drop/in/big.bin",
		"printf 'deeper' > /srv/drop/in/sub/c.csv",
		"ln -s /srv/secret/s.txt /srv/drop/in/link.txt",
		"ln -s /srv/secret /srv/drop/in/linkdir",
		"chown -R " + user + " /srv/drop",
		"sed -i 's/^#\\?PasswordAuthentication.*/PasswordAuthentication yes/' /etc/ssh/sshd_config",
		"echo READY",
		"exec /usr/sbin/sshd -D -e",
	}, "\n")
	name := fmt.Sprintf("sftp-test-%d", time.Now().UnixNano())
	out, err := exec.Command("docker", "run", "-d", "--rm", "--name", name, "-p", "127.0.0.1::22",
		"--entrypoint", "sh", image, "-c", script).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("docker run %s: %v: %s", image, err, bytes.TrimSpace(out))
	}
	srvStop = func() { _ = exec.Command("docker", "rm", "-f", name).Run() }

	// Wait for sshd to listen (apk add runs first).
	deadline := time.Now().Add(4 * time.Minute)
	for {
		logs, _ := exec.Command("docker", "logs", name).CombinedOutput()
		if bytes.Contains(logs, []byte("Server listening")) {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("sshd did not start: %s", logs)
		}
		time.Sleep(time.Second)
	}
	hp, err := dockerPort(name, "22/tcp")
	if err != nil {
		return nil, err
	}
	_, ps, err := net.SplitHostPort(hp)
	if err != nil {
		return nil, err
	}
	port, _ := strconv.Atoi(ps)
	fp, err := exec.Command("docker", "exec", name, "ssh-keygen", "-lf", "/etc/ssh/ssh_host_ed25519_key.pub").Output()
	if err != nil {
		return nil, err
	}
	hk, err := exec.Command("docker", "exec", name, "cat", "/etc/ssh/ssh_host_ed25519_key.pub").Output()
	if err != nil {
		return nil, err
	}
	f := strings.Fields(string(fp)) // 256 SHA256:… root@host (ED25519)
	if len(f) < 2 {
		return nil, fmt.Errorf("ssh-keygen -lf: %q", fp)
	}
	k, _, _, _, err := ssh.ParseAuthorizedKey(hk)
	if err != nil {
		return nil, err
	}
	return &server{port: port, name: name, keyPEM: string(pem.EncodeToMemory(block)), hostFP: f[1],
		hostKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))}, nil
}

func (s *server) account() connect.Account {
	return connect.Account{Kind: connect.KindFileStore, Provider: connect.SFTP, Host: "127.0.0.1", Port: s.port,
		Username: user, Root: "/srv/drop"}
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestCheckNeverTrustsAHostKeyBlindly(t *testing.T) {
	s := startServer(t)
	a := s.account()
	a.Password = password

	// No pinned key and no fingerprint: stopped before signing in, with the
	// key to show the owner. It is the server's real key.
	_, _, err := Check(ctx(t), a, "", AllowPrivateHosts())
	var unconfirmed *HostKeyUnconfirmedError
	if !errors.As(err, &unconfirmed) {
		t.Fatalf("Check without a fingerprint = %v, want HostKeyUnconfirmedError", err)
	}
	if unconfirmed.Key.Fingerprint != s.hostFP || unconfirmed.Key.Type != ssh.KeyAlgoED25519 {
		t.Fatalf("shown key %+v, server's fingerprint %s", unconfirmed.Key, s.hostFP)
	}

	// A fingerprint that is not the server's.
	_, _, err = Check(ctx(t), a, "SHA256:"+strings.Repeat("A", 43), AllowPrivateHosts())
	var mismatch *FingerprintMismatchError
	if !errors.As(err, &mismatch) || mismatch.Key.Fingerprint != s.hostFP {
		t.Fatalf("wrong fingerprint: %v", err)
	}
	// Not a fingerprint at all.
	var inv *files.InvalidError
	if _, _, err = Check(ctx(t), a, "MD5:aa:bb", AllowPrivateHosts()); !errors.As(err, &inv) {
		t.Fatalf("MD5 fingerprint: %v", err)
	}

	// The confirmed fingerprint (with or without the SHA256: prefix): signs
	// in, returns the key to pin and the folder as the server resolved it.
	for _, fp := range []string{s.hostFP, strings.TrimPrefix(s.hostFP, "SHA256:")} {
		key, root, err := Check(ctx(t), a, fp, AllowPrivateHosts())
		if err != nil {
			t.Fatalf("Check(%s): %v", fp, err)
		}
		if key.Line != s.hostKey || root != "/srv/drop" {
			t.Fatalf("Check = %+v %q", key, root)
		}
	}

	// A reconnect keeps the pinned key: no fingerprint needed.
	a.HostKey = s.hostKey
	if _, _, err := Check(ctx(t), a, "", AllowPrivateHosts()); err != nil {
		t.Fatalf("reconnect with the pinned key: %v", err)
	}
}

func TestPinnedKeyIsChecked(t *testing.T) {
	s := startServer(t)
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	otherKey, _ := ssh.NewPublicKey(other)
	a := s.account()
	a.Password = password
	a.HostKey = string(ssh.MarshalAuthorizedKey(otherKey))
	_, err := Open(ctx(t), a, AllowPrivateHosts())
	if !errors.Is(err, files.ErrHostKeyChanged) || !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Fatalf("Open with another pinned key = %v, want ErrHostKeyChanged (needs reconnect)", err)
	}
	if _, _, err := Check(ctx(t), a, "", AllowPrivateHosts()); !errors.Is(err, files.ErrHostKeyChanged) {
		t.Fatalf("Check with another pinned key = %v", err)
	}
}

func TestSignIn(t *testing.T) {
	s := startServer(t)
	a := s.account()
	a.HostKey = s.hostKey

	a.Password = "wrong-password"
	if _, err := Open(ctx(t), a, AllowPrivateHosts()); !errors.Is(err, ErrSignIn) || !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Fatalf("wrong password = %v", err)
	}
	a.Password = ""
	a.PrivateKey = s.keyPEM
	st, err := Open(ctx(t), a, AllowPrivateHosts())
	if err != nil {
		t.Fatalf("private key: %v", err)
	}
	st.Close()
	a.PrivateKey = "not a key"
	if _, err := Open(ctx(t), a, AllowPrivateHosts()); !errors.Is(err, ErrBadKey) {
		t.Fatalf("bad key = %v", err)
	}
	a.PrivateKey = ""
	if _, err := Open(ctx(t), a, AllowPrivateHosts()); err == nil {
		t.Fatal("no credentials accepted")
	}
}

// The egress rule applies to SFTP servers: without AllowPrivateHosts, a
// loopback, private or metadata address is refused before anything is sent.
func TestPrivateAddressesRefused(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "localhost", "10.0.0.8", "169.254.169.254", "metadata.google.internal", "[::1]", "nas.local"} {
		a := connect.Account{Kind: connect.KindFileStore, Provider: connect.SFTP, Host: host, Username: user, Password: password,
			HostKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl", Root: "/"}
		if _, err := Open(ctx(t), a); !errors.Is(err, egress.ErrBlockedHost) {
			t.Errorf("Open(%s) = %v, want ErrBlockedHost", host, err)
		}
		if _, _, err := Check(ctx(t), a, ""); !errors.Is(err, egress.ErrBlockedHost) {
			t.Errorf("Check(%s) = %v, want ErrBlockedHost", host, err)
		}
	}
}

func open(t *testing.T, s *server) *Store {
	a := s.account()
	a.HostKey = s.hostKey
	a.PrivateKey = s.keyPEM
	st, err := Open(ctx(t), a, AllowPrivateHosts())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestListAndRead(t *testing.T) {
	s := startServer(t)
	st := open(t, s)
	list, err := st.List(ctx(t), "in")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range list {
		got = append(got, e.Path)
	}
	// Regular files only: not sub/, not the links.
	if strings.Join(sortStrings(got), ",") != "in/a.csv,in/b.txt,in/big.bin" {
		t.Fatalf("List(in) = %v", got)
	}
	b, e, err := st.Read(ctx(t), "in/a.csv", 1024)
	if err != nil || string(b) != "id,total\n1,9.50\n" || e.Size != int64(len(b)) || e.ModifiedAt.IsZero() {
		t.Fatalf("Read = %q %+v %v", b, e, err)
	}
	if _, _, err := st.Read(ctx(t), "in/big.bin", 1024); !errors.Is(err, files.ErrTooLarge) {
		t.Fatalf("big: %v", err)
	}
	if _, _, err := st.Read(ctx(t), "in/link.txt", 1024); !errors.Is(err, files.ErrNotAFile) {
		t.Fatalf("link to a file outside: %v", err)
	}
	if _, _, err := st.Read(ctx(t), "in/linkdir/s.txt", 1024); !errors.Is(err, files.ErrOutsideRoot) {
		t.Fatalf("through a link to a folder outside: %v", err)
	}
	if _, err := st.List(ctx(t), "in/linkdir"); !errors.Is(err, files.ErrOutsideRoot) {
		t.Fatalf("listing a linked folder outside: %v", err)
	}
	if _, _, err := st.Read(ctx(t), "in", 1024); !errors.Is(err, files.ErrNotAFile) {
		t.Fatalf("a folder: %v", err)
	}
	if _, _, err := st.Read(ctx(t), "in/missing.csv", 1024); !errors.Is(err, files.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	var inv *files.InvalidError
	for _, p := range []string{"../secret/s.txt", "/srv/secret/s.txt", "in/../../secret/s.txt", "in/./a.csv"} {
		if _, _, err := st.Read(ctx(t), p, 1024); !errors.As(err, &inv) {
			t.Errorf("Read(%q) = %v, want InvalidError", p, err)
		}
	}
}

func TestWrite(t *testing.T) {
	s := startServer(t)
	st := open(t, s)
	c := ctx(t)
	name := fmt.Sprintf("out/r-%d.txt", time.Now().UnixNano())
	if _, err := files.Save(c, st, name, []byte("first"), files.Create); err != nil {
		t.Fatal(err)
	}
	sv, err := files.Save(c, st, name, []byte("first"), files.Create)
	if err != nil || !sv.Already {
		t.Fatalf("retry: %+v %v", sv, err)
	}
	if _, err := files.Save(c, st, name, []byte("other"), files.Create); !errors.Is(err, files.ErrExists) {
		t.Fatalf("other content: %v", err)
	}
	if b, _, _ := st.Read(c, name, 100); string(b) != "first" {
		t.Fatalf("a file was replaced without replace: %q", b)
	}
	if _, err := files.Save(c, st, name, []byte("second"), files.Replace); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if b, _, _ := st.Read(c, name, 100); string(b) != "second" {
		t.Fatalf("after replace: %q", b)
	}
	// No temporary file is left behind, and none is listed.
	list, _ := st.List(c, "out")
	for _, e := range list {
		if strings.HasPrefix(e.Name(), tempPrefix) {
			t.Fatalf("temporary file listed: %s", e.Path)
		}
	}
	ls, _ := exec.Command("docker", "exec", s.name, "ls", "-a", "/srv/drop/out").Output()
	if bytes.Contains(ls, []byte(tempPrefix)) {
		t.Fatalf("temporary file left: %s", ls)
	}
	if _, err := st.Write(c, "in/linkdir/planted.txt", []byte("x"), files.Create); !errors.Is(err, files.ErrOutsideRoot) {
		t.Fatalf("write through a link outside: %v", err)
	}
	if _, err := st.Write(c, "in/link.txt", []byte("x"), files.Replace); !errors.Is(err, files.ErrNotAFile) {
		t.Fatalf("replace a link: %v", err)
	}
	if out, _ := exec.Command("docker", "exec", s.name, "cat", "/srv/secret/s.txt").Output(); string(out) != "outside\n" {
		t.Fatalf("a file outside changed: %q", out)
	}
	if _, err := st.Write(c, "missing-folder/x.txt", []byte("x"), files.Create); !errors.Is(err, files.ErrNotFound) {
		t.Fatalf("missing folder: %v", err)
	}
}

func sortStrings(s []string) []string {
	out := append([]string(nil), s...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// dockerPort waits for the container's published host:port (docker port
// can answer empty for a moment after docker run).
func dockerPort(name, port string) (string, error) {
	var last error
	for i := 0; i < 60; i++ {
		out, err := exec.Command("docker", "port", name, port).Output()
		if hp := strings.TrimSpace(strings.Split(string(out), "\n")[0]); err == nil && strings.Contains(hp, ":") {
			return hp, nil
		}
		last = err
		time.Sleep(500 * time.Millisecond)
	}
	return "", fmt.Errorf("docker port %s %s: no address (%v)", name, port, last)
}
