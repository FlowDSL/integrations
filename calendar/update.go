package calendar

import (
	"context"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/flowdsl/integrations/packet"
)

// EventUpdater is a Calendar that can find the events a flow made and
// change them. It is a separate interface so the Calendar implementations
// outside this repository keep compiling; the nodes ask for it with a type
// assertion.
//
// FindEvents returns only events that carry a group-key stamp equal to one
// of groupKeys (EventApproved.groupKey): events no flow made are never
// read. At most MaxPerGroup events per key, earliest first, never a
// description or a guest's address.
//
// UpdateEvent finds the event whose idempotency stamp is req.EventKey and
// makes it what req says. It must return connect.ErrNotApproved when the
// approval is empty, before any call to the provider. No event with the
// stamp (or one the owner deleted) is not an error: Updated is false and
// nothing is written. An event with guests is refused (ErrHasGuests):
// changing it would send them an update in the owner's name. Attendees are
// never touched.
type EventUpdater interface {
	FindEvents(ctx context.Context, calendarID string, groupKeys []string) ([]packet.FoundEvent, error)
	UpdateEvent(ctx context.Context, calendarID string, req packet.EventUpdateApproved) (packet.EventUpdated, error)
}

// Limits of find and update.
const (
	// MaxGroupKeys is the most group keys one find asks for.
	MaxGroupKeys = 10
	// MaxPerGroup is the most events returned per group key.
	MaxPerGroup = 50
	// MinKey and MaxKey bound a group key and an event key, as
	// idempotency keys are bounded.
	MinKey, MaxKey = 8, 200
)

// ShowAs values an update may set.
const (
	ShowBusy = "busy"
	ShowFree = "free"
)

// ErrHasGuests refuses to change an event with guests (an InvalidError, so
// the nodes report it as a validation error: retrying can't help).
var ErrHasGuests error = &InvalidError{Reason: "an event with guests is not changed: they would get an update in your name"}

// CheckKey checks a group key or an event key: MinKey to MaxKey characters.
func CheckKey(name, k string) error {
	if n := utf8.RuneCountInString(k); n < MinKey || n > MaxKey {
		return invalid("%s must be %d to %d characters", name, MinKey, MaxKey)
	}
	return nil
}

// GroupKeys checks the keys of one find and returns them without
// duplicates, in the order given.
func GroupKeys(keys []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, k := range keys {
		if err := CheckKey("each group key", k); err != nil {
			return nil, err
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	if len(out) == 0 {
		return nil, invalid("groupKeys needs at least one key")
	}
	if len(out) > MaxGroupKeys {
		return nil, invalid("at most %d group keys", MaxGroupKeys)
	}
	return out, nil
}

// Update is a checked EventUpdateApproved.
type Update struct {
	Times
	Title, Location, Notes string
	// ShowAs is ShowBusy or ShowFree.
	ShowAs string
}

// CheckUpdate checks an update: the keys, the title, the times (with the
// rules of TimesOf, as for a new event) and showAs.
func CheckUpdate(req packet.EventUpdateApproved) (Update, error) {
	if err := CheckKey("eventKey", req.EventKey); err != nil {
		return Update{}, err
	}
	if err := CheckKey("idempotencyKey", req.IdempotencyKey); err != nil {
		return Update{}, err
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		return Update{}, invalid("title is required")
	}
	when, err := TimesOf(req.Start, req.End, req.TimeZone, req.AllDay)
	if err != nil {
		return Update{}, err
	}
	show := req.ShowAs
	switch show {
	case "":
		show = ShowBusy
	case ShowBusy, ShowFree:
	default:
		return Update{}, invalid("showAs %q: busy or free", req.ShowAs)
	}
	return Update{Times: when, Title: title, Location: strings.TrimSpace(req.Location), Notes: req.Notes, ShowAs: show}, nil
}

// HasGuests reports whether any of the addresses is someone other than the
// owner.
func HasGuests(addresses []string, owner string) bool {
	me := strings.ToLower(strings.TrimSpace(owner))
	for _, a := range addresses {
		a = strings.ToLower(strings.TrimSpace(a))
		if a != "" && a != me {
			return true
		}
	}
	return false
}

// Found tidies what a provider found: titles and places cut, sorted by
// start (then end and id, so the order is stable), never nil.
func Found(events []packet.FoundEvent) []packet.FoundEvent {
	out := make([]packet.FoundEvent, 0, len(events))
	for _, e := range events {
		e.Title = Cut(strings.TrimSpace(e.Title), maxText)
		e.Location = Cut(strings.TrimSpace(e.Location), maxText)
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		switch {
		case !a.Start.Equal(b.Start):
			return a.Start.Before(b.Start)
		case !a.End.Equal(b.End):
			return a.End.Before(b.End)
		}
		return a.EventID < b.EventID
	})
	return out
}

// Earliest keeps the first MaxPerGroup events by start: what one group key
// may return.
func Earliest(events []packet.FoundEvent) []packet.FoundEvent {
	out := Found(events)
	if len(out) > MaxPerGroup {
		out = out[:MaxPerGroup]
	}
	return out
}
