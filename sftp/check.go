package sftp

import (
	"context"
	"crypto/subtle"
	"errors"
	"net"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/files"
)

// HostKey is a server's host key as the owner sees it when connecting.
type HostKey struct {
	// Line is the key in authorized_keys form, for connect.Account.HostKey.
	Line string
	// Type is the key's algorithm, such as ssh-ed25519.
	Type string
	// Fingerprint is the key's SHA-256 fingerprint as OpenSSH prints it
	// (SHA256:…), the form providers show and ssh-keygen -lf prints.
	Fingerprint string
}

func hostKeyOf(k ssh.PublicKey) HostKey {
	return HostKey{Line: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))), Type: k.Type(), Fingerprint: ssh.FingerprintSHA256(k)}
}

// Fingerprint reads the fingerprint an owner typed: "SHA256:…" or the
// base64 part alone. It returns it in OpenSSH's form, or "" when it is not
// a SHA-256 fingerprint.
func Fingerprint(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "SHA256:"), "sha256:")
	s = strings.TrimRight(s, "=")
	if len(s) != 43 || strings.ContainsFunc(s, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '+' || r == '/')
	}) {
		return ""
	}
	return "SHA256:" + s
}

// HostKeyUnconfirmedError is Check's answer when the owner has not confirmed
// the server's key yet: the error carries the key to show them. Nothing
// was signed in.
type HostKeyUnconfirmedError struct{ Key HostKey }

func (e *HostKeyUnconfirmedError) Error() string {
	return "sftp: confirm the server's host key " + e.Key.Fingerprint
}

// FingerprintMismatchError: the server showed a key whose fingerprint is not
// the one the owner typed. Nothing was signed in.
type FingerprintMismatchError struct{ Key HostKey }

func (e *FingerprintMismatchError) Error() string {
	return "sftp: the server's host key " + e.Key.Fingerprint + " is not the one given"
}

// Check is the test a host runs when the owner connects or reconnects an
// SFTP account, before it stores anything. The host key is never trusted
// blindly:
//
//   - with a.HostKey set (a reconnect that keeps the pinned key), the
//     server must show that key;
//   - otherwise fingerprint, the SHA-256 fingerprint the owner confirmed
//     or typed from their provider, must match the key the server shows;
//   - with neither, Check stops after the key exchange, before signing in,
//     and returns *HostKeyUnconfirmedError with the key to show the owner.
//
// Then it signs in, opens SFTP and resolves the connected folder (a.Root).
// It returns the key to pin and the folder as the server resolved it.
func Check(ctx context.Context, a connect.Account, fingerprint string, opts ...Option) (HostKey, string, error) {
	o := build(opts)
	addr, err := Address(a, o.allowPrivate)
	if err != nil {
		return HostKey{}, "", err
	}
	var want ssh.PublicKey
	algos := preferred
	if strings.TrimSpace(a.HostKey) != "" {
		if want, err = pinnedKey(a.HostKey); err != nil {
			return HostKey{}, "", err
		}
		algos = algorithms(want)
	}
	if fingerprint != "" && Fingerprint(fingerprint) == "" {
		return HostKey{}, "", &files.InvalidError{Reason: "the fingerprint is a SHA-256 fingerprint, such as SHA256:uNiVztksCsDhcc0u9e8BujQXVUpKZIDTMczCvj3tD2s"}
	}
	fp := Fingerprint(fingerprint)
	methods, err := auth(a)
	if err != nil {
		return HostKey{}, "", err
	}
	var seen HostKey
	stopped := errors.New("stopped before sign-in")
	check := func(_ string, _ net.Addr, got ssh.PublicKey) error {
		seen = hostKeyOf(got)
		switch {
		case want != nil:
			if got.Type() != want.Type() || subtle.ConstantTimeCompare(got.Marshal(), want.Marshal()) != 1 {
				return files.ErrHostKeyChanged
			}
		case fp != "":
			if subtle.ConstantTimeCompare([]byte(seen.Fingerprint), []byte(fp)) != 1 {
				return &FingerprintMismatchError{Key: seen}
			}
		default:
			return stopped
		}
		return nil
	}
	sc, err := connectSSH(ctx, o, addr, a.Username, methods, algos, check)
	if err != nil {
		var mm *FingerprintMismatchError
		switch {
		case errors.Is(err, stopped):
			return seen, "", &HostKeyUnconfirmedError{Key: seen}
		case errors.As(err, &mm):
			return seen, "", mm
		}
		return seen, "", signInError(err)
	}
	defer sc.Close()
	st, err := session(ctx, o, sc, a.Root)
	if err != nil {
		return seen, "", err
	}
	root := st.root
	st.c.Close()
	return seen, root, nil
}
