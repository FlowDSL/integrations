package calendar

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flowdsl/integrations/packet"
)

func TestGroupKeys(t *testing.T) {
	k := func(i int) string { return "trp_" + strings.Repeat(string(rune('a'+i)), 24) }
	got, err := GroupKeys([]string{k(0), k(1), k(0)})
	if err != nil || len(got) != 2 || got[0] != k(0) || got[1] != k(1) {
		t.Fatalf("%v %v", got, err)
	}
	many := make([]string, MaxGroupKeys+1)
	for i := range many {
		many[i] = k(i)
	}
	for name, keys := range map[string][]string{
		"none": nil, "short": {"trp_1"}, "long": {strings.Repeat("x", MaxKey+1)}, "too many": many,
	} {
		if _, err := GroupKeys(keys); !errors.As(err, new(*InvalidError)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCheckUpdate(t *testing.T) {
	start := time.Date(2027, 1, 10, 6, 5, 0, 0, time.UTC)
	ok := packet.EventUpdateApproved{EventKey: "trv_aaaaaaaa", Title: " Flight ", Start: start, End: start.Add(time.Hour), IdempotencyKey: "trv_aaaaaaaa:update:1"}
	u, err := CheckUpdate(ok)
	if err != nil || u.Title != "Flight" || u.ShowAs != ShowBusy {
		t.Fatalf("%+v %v", u, err)
	}
	bad := func(f func(*packet.EventUpdateApproved)) packet.EventUpdateApproved { r := ok; f(&r); return r }
	for name, r := range map[string]packet.EventUpdateApproved{
		"short eventKey":       bad(func(r *packet.EventUpdateApproved) { r.EventKey = "k" }),
		"no idempotencyKey":    bad(func(r *packet.EventUpdateApproved) { r.IdempotencyKey = "" }),
		"no title":             bad(func(r *packet.EventUpdateApproved) { r.Title = "  " }),
		"end before start":     bad(func(r *packet.EventUpdateApproved) { r.End = r.Start }),
		"all day without zone": bad(func(r *packet.EventUpdateApproved) { r.AllDay = true }),
		"showAs tentative":     bad(func(r *packet.EventUpdateApproved) { r.ShowAs = "tentative" }),
	} {
		if _, err := CheckUpdate(r); !errors.As(err, new(*InvalidError)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if u, err := CheckUpdate(bad(func(r *packet.EventUpdateApproved) { r.ShowAs = "free" })); err != nil || u.ShowAs != ShowFree {
		t.Errorf("free: %+v %v", u, err)
	}
}

func TestHasGuestsAndFound(t *testing.T) {
	if HasGuests([]string{" ME@example.com", ""}, "me@example.com") || !HasGuests([]string{"me@example.com", "ada@mail.example"}, "me@example.com") {
		t.Error("HasGuests")
	}
	t0 := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	evs := Found([]packet.FoundEvent{
		{EventID: "b", Start: t0.Add(time.Hour), Title: strings.Repeat("x", 2000)},
		{EventID: "a", Start: t0},
	})
	if evs[0].EventID != "a" || len(evs[1].Title) != 1000 {
		t.Errorf("%+v", evs)
	}
	if Found(nil) == nil {
		t.Error("nil list")
	}
	many := make([]packet.FoundEvent, MaxPerGroup+5)
	for i := range many {
		many[i] = packet.FoundEvent{EventID: string(rune('A' + i)), Start: t0.Add(-time.Duration(i) * time.Hour)}
	}
	if e := Earliest(many); len(e) != MaxPerGroup || !e[0].Start.Equal(t0.Add(-time.Duration(MaxPerGroup+4)*time.Hour)) {
		t.Errorf("earliest %d", len(e))
	}
}
