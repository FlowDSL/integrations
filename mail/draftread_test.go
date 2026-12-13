package mail

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCutDraftText(t *testing.T) {
	if got, cut := CutDraftText("short"); got != "short" || cut {
		t.Fatalf("short: %q %v", got, cut)
	}
	exact := strings.Repeat("a", MaxDraftText)
	if got, cut := CutDraftText(exact); got != exact || cut {
		t.Fatalf("exactly the limit was cut")
	}
	// "é" is two bytes: a cut at the limit would split one.
	long := "a" + strings.Repeat("é", MaxDraftText)
	got, cut := CutDraftText(long)
	if !cut || len(got) > MaxDraftText || !utf8.ValidString(got) || !strings.HasPrefix(long, got) {
		t.Fatalf("cut: len %d, cut %v, valid %v", len(got), cut, utf8.ValidString(got))
	}
	if len(got) != MaxDraftText-1 {
		t.Fatalf("cut at %d bytes, want %d (the last whole rune)", len(got), MaxDraftText-1)
	}
}
