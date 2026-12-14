package files

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestCleanPath(t *testing.T) {
	ok := []string{"a.csv", "in/2026/a b.csv", "ünïcode.txt", ".hidden", "a..b"}
	for _, p := range ok {
		if got, err := CleanPath(p, false); err != nil || got != p {
			t.Errorf("CleanPath(%q) = %q, %v", p, got, err)
		}
	}
	bad := []string{"", "/etc/passwd", "../x", "a/../../b", "a/./b", "./a", "a//b", "a/", `a\b`, "a\x00b", "a\nb",
		"..", ".", strings.Repeat("a", 256), strings.Repeat("a/", 600) + "a", "a\xffb"}
	for _, p := range bad {
		if _, err := CleanPath(p, false); err == nil {
			t.Errorf("CleanPath(%q) accepted", p)
		}
	}
	if got, err := CleanPath("", true); err != nil || got != "" {
		t.Errorf("root: %q %v", got, err)
	}
}

func TestJoinWithin(t *testing.T) {
	if Join("/srv/in", "a/b") != "/srv/in/a/b" || Join("/", "a") != "/a" || Join("", "a") != "a" || Join("p", "") != "p" {
		t.Error("Join")
	}
	if !Within("/srv/in", "/srv/in/a") || Within("/srv/in", "/srv/inbox/a") || Within("/srv/in", "/srv") || !Within("/", "/etc") {
		t.Error("Within")
	}
}

func TestPattern(t *testing.T) {
	if CheckPattern("*.csv") != nil || CheckPattern("a/*.csv") == nil || CheckPattern("[") == nil {
		t.Error("CheckPattern")
	}
	if !MatchName("*.csv", "x.csv") || MatchName("*.csv", "x.txt") || !MatchName("", "x") {
		t.Error("MatchName")
	}
}

func at(s int) time.Time { return time.Date(2026, 12, 14, 10, 0, s, 0, time.UTC) }

func names(es []Entry) string {
	var out []string
	for _, e := range es {
		out = append(out, e.Path)
	}
	return strings.Join(out, ",")
}

func TestNewSince(t *testing.T) {
	now := at(0).Add(time.Hour)
	o := NewOptions{MinAge: time.Minute}
	list := []Entry{{Path: "a.csv", ModifiedAt: at(1)}, {Path: "b.csv", ModifiedAt: at(2)}}

	// First poll: nothing, a cursor at what is there.
	got, cur, err := NewSince(list, "", o, now)
	if err != nil || len(got) != 0 || cur == "" {
		t.Fatalf("first poll: %v %q %v", got, cur, err)
	}
	// Same listing: nothing new.
	if got, _, _ := NewSince(list, cur, o, now); len(got) != 0 {
		t.Fatalf("again: %v", names(got))
	}
	// Two files with the same second, one older, one too fresh, one not matching.
	list = append(list,
		Entry{Path: "d.csv", ModifiedAt: at(5)}, Entry{Path: "c.csv", ModifiedAt: at(5)},
		Entry{Path: "old.csv", ModifiedAt: at(0)},
		Entry{Path: "fresh.csv", ModifiedAt: now.Add(-10 * time.Second)},
		Entry{Path: "notes.txt", ModifiedAt: at(6)})
	o.Pattern = "*.csv"
	got, cur2, err := NewSince(list, cur, o, now)
	if err != nil || names(got) != "c.csv,d.csv" {
		t.Fatalf("new = %q, %v", names(got), err)
	}
	if got, _, _ := NewSince(list, cur2, o, now); len(got) != 0 {
		t.Fatalf("after commit: %v", names(got))
	}
	// A third file in the same second as the cursor is still new.
	list = append(list, Entry{Path: "e.csv", ModifiedAt: at(5)})
	if got, _, _ := NewSince(list, cur2, o, now); names(got) != "e.csv" {
		t.Fatalf("tie: %v", names(got))
	}
	// The fresh file once it has settled.
	if got, _, _ := NewSince(list, cur2, o, now.Add(time.Minute)); names(got) != "e.csv,fresh.csv" {
		t.Fatalf("settled: %v", names(got))
	}
	// Max: the rest waits for the next poll, in order.
	o.Max = 1
	got, cur3, _ := NewSince(list, cur2, o, now.Add(time.Minute))
	if names(got) != "e.csv" {
		t.Fatalf("max: %v", names(got))
	}
	if got, _, _ := NewSince(list, cur3, o, now.Add(time.Minute)); names(got) != "fresh.csv" {
		t.Fatalf("after max: %v", names(got))
	}
	// Many files in one second keep the cursor small.
	var many []Entry
	for i := 0; i < 500; i++ {
		many = append(many, Entry{Path: "in/" + strings.Repeat("x", 200) + string(rune('a'+i%26)) + strings.Repeat("y", i), ModifiedAt: at(30)})
	}
	_, big, _ := NewSince(many, cur2, NewOptions{Max: MaxNew}, now)
	if len(big) > 8<<10 {
		t.Fatalf("cursor is %d bytes", len(big))
	}
	if _, _, err := NewSince(list, "not-a-cursor", o, now); err == nil {
		t.Fatal("bad cursor accepted")
	}
}

type memStore struct{ files map[string][]byte }

func (m *memStore) List(context.Context, string) ([]Entry, error) { return nil, nil }
func (m *memStore) Read(_ context.Context, p string, max int64) ([]byte, Entry, error) {
	b, ok := m.files[p]
	if !ok {
		return nil, Entry{}, ErrNotFound
	}
	if int64(len(b)) > max {
		return nil, Entry{}, ErrTooLarge
	}
	return b, Entry{Path: p, Size: int64(len(b))}, nil
}
func (m *memStore) Write(_ context.Context, p string, d []byte, mode Mode) (Entry, error) {
	if _, ok := m.files[p]; ok && mode == Create {
		return Entry{}, ErrExists
	}
	m.files[p] = d
	return Entry{Path: p, Size: int64(len(d))}, nil
}
func (m *memStore) Close() error { return nil }

func TestSaveIsSafeToRetry(t *testing.T) {
	ctx := context.Background()
	m := &memStore{files: map[string][]byte{}}
	s, err := Save(ctx, m, "out/a.txt", []byte("one"), Create)
	if err != nil || s.Already {
		t.Fatalf("first: %+v %v", s, err)
	}
	s, err = Save(ctx, m, "out/a.txt", []byte("one"), Create)
	if err != nil || !s.Already {
		t.Fatalf("retry: %+v %v", s, err)
	}
	if _, err := Save(ctx, m, "out/a.txt", []byte("two"), Create); !errors.Is(err, ErrExists) {
		t.Fatalf("other content: %v", err)
	}
	if string(m.files["out/a.txt"]) != "one" {
		t.Fatal("a file was replaced")
	}
	if _, err := Save(ctx, m, "big", make([]byte, MaxBytes+1), Create); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("too large: %v", err)
	}
}
