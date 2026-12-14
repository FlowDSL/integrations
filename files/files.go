// Package files is the provider-neutral side of file stores (profile kind
// file-store): a folder on an SFTP server or a prefix in an S3-compatible
// bucket that the owner picked when connecting (connect.Account.Root).
//
// A provider (package sftp, package s3) implements Store and registers an
// Opener for its provider name. The rules every provider keeps are here:
//
//   - every path is relative to the account's root, slash-separated, and
//     checked by CleanPath: no "..", no ".", no empty parts, no control
//     characters, no backslashes, so nothing a run carries can reach a file
//     outside the root;
//   - symbolic links are never followed: List skips them, Read and Write
//     refuse them (ErrNotAFile);
//   - reads and writes are bounded (MaxBytes), and a folder with more than
//     MaxEntries entries is refused rather than listed in part;
//   - nothing moves, deletes or changes permissions: Store has no such
//     method.
package files

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/flowdsl/integrations/connect"
)

// Limits. Files travel in run packets, which a host keeps in memory and in
// its run state, so they are bounded like other packet payloads.
const (
	// DefaultMaxBytes is a read's size limit when a node sets none.
	DefaultMaxBytes = 256 << 10
	// MaxBytes is the most a node reads or writes in one file.
	MaxBytes = 1 << 20
	// MaxEntries is the most entries a folder may hold for List; a bigger
	// folder is ErrFolderTooLarge.
	MaxEntries = 5000
	// MaxPathBytes bounds a relative path, MaxNameBytes one part of it.
	MaxPathBytes = 1024
	MaxNameBytes = 255
	// MaxNew is the most new files one poll returns.
	MaxNew = 100
)

// Entry is one file in a folder.
type Entry struct {
	// Path is relative to the account's root, slash-separated.
	Path       string
	Size       int64
	ModifiedAt time.Time
}

// Name is the file's name, the last part of Path.
func (e Entry) Name() string { return path.Base(e.Path) }

// Mode says what Write may do when the file is already there.
type Mode int

const (
	// Create writes a new file only; a file already there is ErrExists and
	// is not touched.
	Create Mode = iota
	// Replace writes the file whether or not it is there.
	Replace
)

// Store is one connected file store, opened for one node call.
type Store interface {
	// List returns the regular files directly in dir (relative to the
	// root, "" for the root itself): no folders, no links, nothing below.
	List(ctx context.Context, dir string) ([]Entry, error)
	// Read returns the file's content, at most max bytes; a bigger file is
	// ErrTooLarge and nothing is returned.
	Read(ctx context.Context, rel string, max int64) ([]byte, Entry, error)
	// Write stores data as the file rel. With Create, a file already there
	// is ErrExists and is left as it was. The folder must exist.
	Write(ctx context.Context, rel string, data []byte, mode Mode) (Entry, error)
	// Close ends the session.
	Close() error
}

// Opener opens a provider's store for an account.
type Opener func(ctx context.Context, a connect.Account) (Store, error)

var openers = map[string]Opener{}

// Register makes a provider available. Called from the provider package's
// init, or by a host with its own options (or by tests with a fake).
func Register(provider string, open Opener) { openers[provider] = open }

// Open returns the store for a file-store account.
func Open(ctx context.Context, a connect.Account) (Store, error) {
	if a.Kind != connect.KindFileStore {
		return nil, invalid("the account is a %s, not a file-store", a.Kind)
	}
	open, ok := openers[a.Provider]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotSupported, a.Provider)
	}
	return open(ctx, a)
}

// Errors. Nothing was changed when one of them is returned.
var (
	ErrNotSupported = errors.New("files: no connector for this file store")
	ErrNotFound     = errors.New("files: no such file or folder")
	ErrExists       = errors.New("files: a file with that name is already there")
	ErrTooLarge     = errors.New("files: the file is larger than the limit")
	// ErrNotAFile: the path is a folder, a symbolic link or another kind of
	// entry that is not a regular file.
	ErrNotAFile = errors.New("files: not a regular file")
	// ErrFolderTooLarge: the folder holds more than MaxEntries entries.
	ErrFolderTooLarge = errors.New("files: the folder has too many entries to list")
	// ErrDenied: the server or the key refuses the operation (permissions).
	ErrDenied = errors.New("files: permission denied")
	// ErrOutsideRoot: the server resolved the path to a place outside the
	// root (a link in a folder above the file, say).
	ErrOutsideRoot = errors.New("files: the path leads outside the connected folder")
	// ErrHostKeyChanged: an SFTP server showed a host key other than the
	// pinned one. Wraps connect.ErrNeedsReconnect, so the host stops the
	// account's runs until the owner connects it again.
	ErrHostKeyChanged = fmt.Errorf("files: the server's host key changed: %w", connect.ErrNeedsReconnect)
)

// InvalidError is a request that breaks a rule here; nothing was sent.
type InvalidError struct{ Reason string }

func (e *InvalidError) Error() string { return "files: " + e.Reason }

func invalid(format string, a ...any) error {
	return &InvalidError{Reason: fmt.Sprintf(format, a...)}
}

// CleanPath checks a path relative to the root and returns it in its one
// accepted form: parts joined by single slashes, no leading or trailing
// slash. "" (the root) is accepted only when allowRoot. It refuses ".",
// "..", empty parts, backslashes, control characters and invalid UTF-8,
// rather than cleaning them away: a path that needs cleaning is not one a
// flow should send.
func CleanPath(rel string, allowRoot bool) (string, error) {
	if rel == "" {
		if allowRoot {
			return "", nil
		}
		return "", invalid("the path is empty")
	}
	if len(rel) > MaxPathBytes {
		return "", invalid("the path is longer than %d bytes", MaxPathBytes)
	}
	if !utf8.ValidString(rel) {
		return "", invalid("the path is not valid UTF-8")
	}
	if strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") {
		return "", invalid("the path is relative to the connected folder: no leading or trailing /")
	}
	for _, part := range strings.Split(rel, "/") {
		if err := checkName(part); err != nil {
			return "", err
		}
	}
	return rel, nil
}

// CheckName checks one file name (no slashes).
func CheckName(name string) error {
	if strings.Contains(name, "/") {
		return invalid("a file name has no /")
	}
	if !utf8.ValidString(name) {
		return invalid("the file name is not valid UTF-8")
	}
	return checkName(name)
}

func checkName(part string) error {
	switch {
	case part == "":
		return invalid("the path has an empty part (//)")
	case part == "." || part == "..":
		return invalid("the path has a . or .. part")
	case len(part) > MaxNameBytes:
		return invalid("a part of the path is longer than %d bytes", MaxNameBytes)
	case strings.Contains(part, `\`):
		return invalid(`the path has a \`)
	}
	for _, r := range part {
		if unicode.IsControl(r) {
			return invalid("the path has a control character")
		}
	}
	return nil
}

// Join returns root and rel joined with a slash, for providers. rel must
// have passed CleanPath.
func Join(root, rel string) string {
	switch {
	case rel == "":
		return root
	case root == "" || strings.HasSuffix(root, "/"):
		return root + rel
	}
	return root + "/" + rel
}

// Within reports whether full is root itself or inside it, for a provider
// that checks the path a server resolved.
func Within(root, full string) bool {
	if full == root {
		return true
	}
	if !strings.HasSuffix(root, "/") {
		root += "/"
	}
	return strings.HasPrefix(full, root)
}

// MatchName reports whether name matches pattern (path.Match syntax, such
// as "*.csv"); an empty pattern matches every name.
func MatchName(pattern, name string) bool {
	if pattern == "" {
		return true
	}
	ok, err := path.Match(pattern, name)
	return err == nil && ok
}

// CheckPattern checks a name pattern: path.Match syntax, no slash.
func CheckPattern(pattern string) error {
	if pattern == "" {
		return nil
	}
	if strings.Contains(pattern, "/") || len(pattern) > MaxNameBytes {
		return invalid("the name pattern is one file name pattern, such as *.csv")
	}
	if _, err := path.Match(pattern, ""); err != nil {
		return invalid("the name pattern is not valid: %v", err)
	}
	return nil
}

// ---------------------------------------------------------------- cursor

// Cursor is where file-new stopped in one folder: the newest modification
// time it handed out, and the files it handed out with exactly that time
// (two files can share a second, and some servers keep whole seconds only),
// as short hashes of their paths so the cursor stays small (a host keeps it
// in a bounded state value: at most maxTies hashes, about 5 KiB encoded).
type Cursor struct {
	Time  time.Time `json:"t"`
	Names []string  `json:"n,omitempty"`
}

// maxTies bounds the files a cursor keeps with its time.
const maxTies = 200

// tie is a path's short hash in a cursor.
func tie(p string) string {
	sum := sha256.Sum256([]byte(p))
	return hex.EncodeToString(sum[:8])
}

// ParseCursor reads a stored cursor; "" is no cursor (the first poll).
func ParseCursor(s string) (Cursor, bool, error) {
	if s == "" {
		return Cursor{}, false, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return Cursor{}, false, invalid("the stored cursor is not one this node wrote")
	}
	var c Cursor
	if err := json.Unmarshal(raw, &c); err != nil || c.Time.IsZero() {
		return Cursor{}, false, invalid("the stored cursor is not one this node wrote")
	}
	return c, true, nil
}

// String encodes the cursor for the host to store.
func (c Cursor) String() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func (c Cursor) seen(e Entry) bool {
	t := e.ModifiedAt.UTC()
	if t.Before(c.Time) {
		return true
	}
	if t.Equal(c.Time) {
		h := tie(e.Path)
		for _, n := range c.Names {
			if n == h {
				return true
			}
		}
	}
	return false
}

// NewOptions select the new files of one poll.
type NewOptions struct {
	// Pattern keeps only names that match (path.Match), "" for all.
	Pattern string
	// MinAge leaves files changed less than this long ago for a later
	// poll, so a file still being uploaded is not read half-written.
	MinAge time.Duration
	// Max is the most files returned (MaxNew when 0 or more).
	Max int
}

// NewSince picks the files of a listing that are new since cursor, oldest
// first, and returns the cursor to store once they are handled. With no
// cursor (the first poll) it returns no file and a cursor at the newest
// file settled now: a newly connected folder starts from what is there.
// A file is new when its modification time is after the cursor's, or equal
// to it with a name the cursor doesn't hold.
func NewSince(list []Entry, cursor string, o NewOptions, now time.Time) ([]Entry, string, error) {
	cur, have, err := ParseCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	max := o.Max
	if max <= 0 || max > MaxNew {
		max = MaxNew
	}
	settled := now.Add(-o.MinAge)
	var cand []Entry
	for _, e := range list {
		if !MatchName(o.Pattern, e.Name()) || e.ModifiedAt.After(settled) {
			continue
		}
		cand = append(cand, e)
	}
	sort.Slice(cand, func(i, j int) bool {
		a, b := cand[i].ModifiedAt, cand[j].ModifiedAt
		if !a.Equal(b) {
			return a.Before(b)
		}
		return cand[i].Path < cand[j].Path
	})
	if !have {
		next := Cursor{Time: settled.UTC().Truncate(time.Second)}
		if n := len(cand); n > 0 {
			next = Cursor{Time: cand[n-1].ModifiedAt.UTC()}
			for i := n - 1; i >= 0 && cand[i].ModifiedAt.Equal(cand[n-1].ModifiedAt); i-- {
				next.Names = append(next.Names, tie(cand[i].Path))
			}
		}
		return nil, next.String(), nil
	}
	var out []Entry
	next := cur
	for _, e := range cand {
		if cur.seen(e) {
			continue
		}
		t := e.ModifiedAt.UTC()
		if len(out) == max || (t.Equal(next.Time) && len(next.Names) >= maxTies) {
			break
		}
		out = append(out, e)
		if t.After(next.Time) {
			next = Cursor{Time: t}
		}
		next.Names = append(next.Names, tie(e.Path))
	}
	return out, next.String(), nil
}

// ---------------------------------------------------------------- writes

// Saved is what Save did.
type Saved struct {
	Entry
	// Already: the file was there with the same content, so nothing was
	// written (a retried run).
	Already bool
}

// Save writes data as rel. With Create, a file already there with the same
// content is the answer to a retried run (Already), and one with other
// content is ErrExists; neither is touched.
func Save(ctx context.Context, st Store, rel string, data []byte, mode Mode) (Saved, error) {
	if int64(len(data)) > MaxBytes {
		return Saved{}, ErrTooLarge
	}
	e, err := st.Write(ctx, rel, data, mode)
	if err == nil {
		return Saved{Entry: e}, nil
	}
	if mode != Create || !errors.Is(err, ErrExists) {
		return Saved{}, err
	}
	have, he, rerr := st.Read(ctx, rel, int64(len(data)))
	if rerr == nil && bytes.Equal(have, data) {
		return Saved{Entry: he, Already: true}, nil
	}
	return Saved{}, ErrExists
}
