package nodes

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/files"
)

const fakeFilesProvider = "test-files"

// memFiles is an in-memory file store for the node tests (the SFTP and S3
// providers have their own tests against throwaway servers).
type memFiles struct {
	files  map[string][]byte
	times  map[string]time.Time
	writes int
}

var memFS *memFiles

func init() {
	files.Register(fakeFilesProvider, func(context.Context, connect.Account) (files.Store, error) { return memFS, nil })
}

func (m *memFiles) List(_ context.Context, dir string) ([]files.Entry, error) {
	var out []files.Entry
	for p, b := range m.files {
		if d := dirOf(p); d == dir {
			out = append(out, files.Entry{Path: p, Size: int64(len(b)), ModifiedAt: m.times[p]})
		}
	}
	return out, nil
}

func dirOf(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[:i]
		}
	}
	return ""
}

func (m *memFiles) Read(_ context.Context, p string, max int64) ([]byte, files.Entry, error) {
	b, ok := m.files[p]
	if !ok {
		return nil, files.Entry{}, files.ErrNotFound
	}
	if int64(len(b)) > max {
		return nil, files.Entry{}, files.ErrTooLarge
	}
	return b, files.Entry{Path: p, Size: int64(len(b)), ModifiedAt: m.times[p]}, nil
}

func (m *memFiles) Write(_ context.Context, p string, d []byte, mode files.Mode) (files.Entry, error) {
	if _, ok := m.files[p]; ok && mode == files.Create {
		return files.Entry{}, files.ErrExists
	}
	m.writes++
	m.files[p] = d
	return files.Entry{Path: p, Size: int64(len(d))}, nil
}

func (m *memFiles) Close() error { return nil }

type filesCreds struct {
	fakeCreds
	kind string
}

func (c *filesCreds) Account(_ context.Context, id string) (connect.Account, error) {
	c.accountCalls++
	kind := c.kind
	if kind == "" {
		kind = connect.KindFileStore
	}
	return connect.Account{ProfileID: id, Kind: kind, Provider: fakeFilesProvider, Root: "/srv/drop"}, nil
}

func fileNodes(t *testing.T, kind string) (*filesCreds, *fakeCursors, map[string]Handler) {
	t.Helper()
	old := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	memFS = &memFiles{files: map[string][]byte{"in/a.csv": []byte("id\n1\n"), "in/raw.bin": {0xff, 0x00}, "out/keep.txt": []byte("keep")},
		times: map[string]time.Time{"in/a.csv": old, "in/raw.bin": old, "out/keep.txt": old}}
	creds, cur := &filesCreds{kind: kind}, &fakeCursors{}
	return creds, cur, New(Deps{Credentials: creds, Cursors: cur})
}

func TestFileNewPolls(t *testing.T) {
	_, cur, hs := fileNodes(t, "")
	src := hs["flowdsl/file-new"].(*FileNew)
	initH(t, src, map[string]any{"folder": "in", "pattern": "*.csv", "minAgeSec": 60})
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	src.now = func() time.Time { return now }
	if src.PollInterval() != 5*time.Minute || src.CursorKey() != "files:/in?*.csv" {
		t.Fatalf("interval %v key %s", src.PollInterval(), src.CursorKey())
	}
	got, next, err := src.Poll(ctx)
	if err != nil || len(got) != 0 || next == "" {
		t.Fatalf("first poll: %v %q %v", got, next, err)
	}
	cur.cur = next
	memFS.files["in/b.csv"], memFS.times["in/b.csv"] = []byte("x"), now.Add(-2*time.Minute)
	memFS.files["in/c.txt"], memFS.times["in/c.txt"] = []byte("x"), now.Add(-2*time.Minute)
	memFS.files["in/d.csv"], memFS.times["in/d.csv"] = []byte("x"), now.Add(-10*time.Second)
	got, next2, err := src.Poll(ctx)
	if err != nil || len(got) != 1 || got[0].Path != "in/b.csv" || got[0].Name != "b.csv" || got[0].Size != 1 {
		t.Fatalf("second poll: %+v %v", got, err)
	}
	cur.cur = next2
	if got, _, _ := src.Poll(ctx); len(got) != 0 {
		t.Fatalf("after commit: %+v", got)
	}
	// A cursor that is not this node's starts again from now.
	cur.cur = "garbage"
	if got, next, err := src.Poll(ctx); err != nil || len(got) != 0 || next == "" {
		t.Fatalf("bad cursor: %+v %v", got, err)
	}
	for _, s := range []map[string]any{{"folder": "../x"}, {"folder": "/abs"}, {"pattern": "a/*.csv"}, {"pollIntervalSec": 5}} {
		if err := (&FileNew{}).Init(node.Settings(merge(map[string]any{"account": "p"}, s))); code(err) != node.ErrCodeValidation {
			t.Errorf("settings %v: %v", s, err)
		}
	}
}

// Two flows on one account and folder, for different names, keep separate
// cursors.
func TestFileNewCursorKeyHasThePattern(t *testing.T) {
	csv, pdf, all := &FileNew{}, &FileNew{}, &FileNew{}
	for h, p := range map[*FileNew]string{csv: "*.csv", pdf: "*.pdf", all: ""} {
		if err := h.Init(node.Settings{"account": "p", "folder": "in", "pattern": p}); err != nil {
			t.Fatal(err)
		}
	}
	if csv.CursorKey() == pdf.CursorKey() || csv.CursorKey() == all.CursorKey() || pdf.CursorKey() == all.CursorKey() {
		t.Fatalf("keys: %q %q %q", csv.CursorKey(), pdf.CursorKey(), all.CursorKey())
	}
}

func merge(a, b map[string]any) map[string]any {
	for k, v := range b {
		a[k] = v
	}
	return a
}

func TestFileRead(t *testing.T) {
	_, _, hs := fileNodes(t, "")
	h := hs["flowdsl/file-read"]
	initH(t, h, nil)
	// A FileAdded packet works as it is.
	in := map[string]any{"path": "in/a.csv", "name": "a.csv", "size": 5, "modifiedAt": "2026-12-14T09:00:00Z"}
	out, err := h.Handle(ctx, node.NewMockInput("FileReadRequested", in))
	if err != nil || out.Packet("FileRead").Data()["content"] != "id\n1\n" || out.Packet("FileRead").Data()["encoding"] != "text" {
		t.Fatalf("read: %v %v", out.Packets(), err)
	}
	if _, err := h.Handle(ctx, node.NewMockInput("FileReadRequested", map[string]any{"path": "in/raw.bin"})); code(err) != node.ErrCodePermanent {
		t.Errorf("binary as text: %v", err)
	}
	for _, p := range []string{"../etc/passwd", "/etc/passwd", "in/../../x", ""} {
		if _, err := h.Handle(ctx, node.NewMockInput("FileReadRequested", map[string]any{"path": p})); code(err) != node.ErrCodeValidation {
			t.Errorf("path %q: %v", p, err)
		}
	}
	b64 := hs["flowdsl/file-read"]
	initH(t, b64, map[string]any{"encoding": "base64", "maxBytes": 4})
	out, err = b64.Handle(ctx, node.NewMockInput("FileReadRequested", map[string]any{"path": "in/raw.bin"}))
	if err != nil || out.Packet("FileRead").Data()["content"] != base64.StdEncoding.EncodeToString([]byte{0xff, 0}) {
		t.Fatalf("base64: %v %v", out.Packets(), err)
	}
	if _, err := b64.Handle(ctx, node.NewMockInput("FileReadRequested", map[string]any{"path": "in/a.csv"})); code(err) != node.ErrCodePermanent {
		t.Errorf("over maxBytes: %v", err)
	}
}

func TestFileSave(t *testing.T) {
	_, _, hs := fileNodes(t, "")
	h := hs["flowdsl/file-save"]
	initH(t, h, map[string]any{"folder": "out"})
	in := map[string]any{"name": "report.txt", "content": "total 9.50"}
	out, err := h.Handle(ctx, node.NewMockInput("FileSaveRequested", in))
	if err != nil || out.Packet("FileSaved").Data()["path"] != "out/report.txt" || string(memFS.files["out/report.txt"]) != "total 9.50" {
		t.Fatalf("save: %v %v", out.Packets(), err)
	}
	out, err = h.Handle(ctx, node.NewMockInput("FileSaveRequested", in))
	if err != nil || out.Packet("FileSaved").Data()["already"] != true || memFS.writes != 1 {
		t.Fatalf("retry: %v %v (%d writes)", out.Packets(), err, memFS.writes)
	}
	if _, err := h.Handle(ctx, node.NewMockInput("FileSaveRequested", map[string]any{"name": "keep.txt", "content": "new"})); code(err) != node.ErrCodePermanent || string(memFS.files["out/keep.txt"]) != "keep" {
		t.Errorf("replace refused: %v, file %q", err, memFS.files["out/keep.txt"])
	}
	for _, n := range []string{"../in/a.csv", "sub/x.txt", "..", ".", "", `a\b`} {
		if _, err := h.Handle(ctx, node.NewMockInput("FileSaveRequested", map[string]any{"name": n, "content": "x"})); code(err) != node.ErrCodeValidation {
			t.Errorf("name %q: %v", n, err)
		}
	}
	if _, err := h.Handle(ctx, node.NewMockInput("FileSaveRequested", map[string]any{"name": "b.bin", "content": "!!", "encoding": "base64"})); code(err) != node.ErrCodeValidation {
		t.Errorf("bad base64: %v", err)
	}
}

func TestFileWriteNeedsApproval(t *testing.T) {
	creds, _, hs := fileNodes(t, "")
	h := hs["flowdsl/file-write"]
	initH(t, h, nil)
	in := map[string]any{"path": "out/keep.txt", "content": "changed", "replace": true, "approval": map[string]any{}, "idempotencyKey": "run-1:write"}
	if _, err := h.Handle(ctx, node.NewMockInput("FileWriteApproved", in)); code(err) != node.ErrCodePermanent {
		t.Errorf("without approval: %v", err)
	}
	in["approval"] = map[string]any{"by": "owner-1", "at": "2026-12-14T10:00:00Z"}
	delete(in, "idempotencyKey")
	if _, err := h.Handle(ctx, node.NewMockInput("FileWriteApproved", in)); code(err) != node.ErrCodeValidation {
		t.Errorf("without key: %v", err)
	}
	if creds.accountCalls != 0 || memFS.writes != 0 {
		t.Fatalf("account resolved %d times, %d writes", creds.accountCalls, memFS.writes)
	}
	in["idempotencyKey"] = "run-1:write"
	out, err := h.Handle(ctx, node.NewMockInput("FileWriteApproved", in))
	if err != nil || string(memFS.files["out/keep.txt"]) != "changed" || out.Packet("FileWritten").Data()["path"] != "out/keep.txt" {
		t.Fatalf("approved replace: %v %v", out.Packets(), err)
	}
	in["replace"], in["content"] = false, "again"
	if _, err := h.Handle(ctx, node.NewMockInput("FileWriteApproved", in)); code(err) != node.ErrCodePermanent || string(memFS.files["out/keep.txt"]) != "changed" {
		t.Errorf("without replace: %v", err)
	}
}

func TestFileNodesRefuseOtherAccountKinds(t *testing.T) {
	_, _, hs := fileNodes(t, connect.KindCRM)
	h := hs["flowdsl/file-read"]
	initH(t, h, nil)
	if _, err := h.Handle(ctx, node.NewMockInput("FileReadRequested", map[string]any{"path": "in/a.csv"})); code(err) != node.ErrCodeValidation {
		t.Errorf("crm account: %v", err)
	}
}
