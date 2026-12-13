package calendar

import (
	"context"
	"fmt"
	"html"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/flowdsl/integrations/packet"
)

// EventLister is a Calendar that can list the owner's events. It is a
// separate interface so the Calendar implementations outside this
// repository keep compiling; the node asks for it with a type assertion.
//
// ListEvents reads only calendars the owner owns: a calendar shared with
// them (another person's, a team's) is refused with NotOwnedError, before
// any of its events is returned.
type EventLister interface {
	ListEvents(ctx context.Context, o ListOptions) (packet.CalendarEvents, error)
}

// Primary names the owner's main calendar on every provider.
const Primary = "primary"

// Limits of one list.
const (
	// MaxRange is the longest range one call reads: two weeks for a weekly
	// review, a month with its edges.
	MaxRange = 35 * 24 * time.Hour
	// MaxCalendars is the most calendars one call reads.
	MaxCalendars = 10
	// MaxEventsCap is the highest maxEvents a node may set.
	MaxEventsCap = 1000
	// MaxAttendees is the most guests kept per event; attendeeCount has the total.
	MaxAttendees = 50
	// MaxDescriptionCap is the longest description a node may ask for.
	MaxDescriptionCap = 8000
	// maxText cuts a title or a place.
	maxText = 1000
)

// ListOptions is one list call.
type ListOptions struct {
	// Start and End are the range: events that overlap [Start, End).
	Start, End time.Time
	// Zone is the range's time zone, where all-day events' days are. Never nil
	// after Range.
	Zone *time.Location
	// ZoneName is Zone's IANA name, "" when the flow gave none (UTC).
	ZoneName string
	// Calendars are calendar ids, Primary for the main one. Empty means
	// Primary. Ignored when AllOwned.
	Calendars []string
	// AllOwned reads every calendar the owner owns (Outlook only: Google
	// needs the calendar-list permission, which is not asked for).
	AllOwned bool
	// IncludeDescription returns each event's text, plain, cut to
	// MaxDescription characters.
	IncludeDescription bool
	MaxDescription     int
	// MaxEvents is the most events returned, earliest first.
	MaxEvents int
}

// Range checks the range and fills Zone. A range longer than MaxRange is
// refused rather than cut: a flow that wanted a month and got a week would
// report a quiet calendar.
func (o *ListOptions) Range(start, end time.Time, zone string) error {
	if start.IsZero() || end.IsZero() {
		return invalid("start and end are required")
	}
	if !end.After(start) {
		return invalid("end must be after start")
	}
	if end.Sub(start) > MaxRange {
		return invalid("the range is at most %d days", int(MaxRange/(24*time.Hour)))
	}
	o.Start, o.End, o.Zone, o.ZoneName = start.UTC(), end.UTC(), time.UTC, strings.TrimSpace(zone)
	if o.ZoneName != "" {
		if o.ZoneName == "Local" {
			return invalid("time zone %q is not an IANA name", o.ZoneName)
		}
		l, err := time.LoadLocation(o.ZoneName)
		if err != nil {
			return invalid("unknown time zone %q (use an IANA name such as Europe/Warsaw)", o.ZoneName)
		}
		o.Zone = l
	}
	return nil
}

// CalendarIDs returns the calendars to read: Primary when none is named,
// without duplicates.
func (o ListOptions) CalendarIDs() ([]string, error) {
	if len(o.Calendars) == 0 {
		return []string{Primary}, nil
	}
	seen := map[string]bool{}
	var out []string
	for _, id := range o.Calendars {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) == 0 {
		return []string{Primary}, nil
	}
	if len(out) > MaxCalendars {
		return nil, invalid("at most %d calendars", MaxCalendars)
	}
	return out, nil
}

// NotOwnedError is a calendar the owner can read but does not own (shared
// with them). Its events are not returned: they are other people's.
type NotOwnedError struct{ CalendarID, Role string }

func (e *NotOwnedError) Error() string {
	return fmt.Sprintf("calendar: %s is shared with the owner (%s), not theirs: shared calendars are not read", e.CalendarID, e.Role)
}

// Tidy makes one event safe to return: a private event loses everything
// but its times and status; text is cut; the description is dropped unless
// asked for; the owner is taken out of the guests and the guests are capped.
func (o ListOptions) Tidy(e *packet.CalendarEvent, owner string) {
	if e.Private {
		*e = packet.CalendarEvent{
			EventID: e.EventID, CalendarID: e.CalendarID,
			Start: e.Start, End: e.End, AllDay: e.AllDay, StartDate: e.StartDate, EndDate: e.EndDate,
			Private: true, ShowAs: e.ShowAs, MyResponse: e.MyResponse,
			Recurring: e.Recurring, SeriesID: e.SeriesID,
		}
		return
	}
	e.Title = Cut(strings.TrimSpace(e.Title), maxText)
	e.Location = Cut(strings.TrimSpace(e.Location), maxText)
	if o.IncludeDescription {
		e.Description = Cut(strings.TrimSpace(e.Description), o.MaxDescription)
	} else {
		e.Description = ""
	}
	me := strings.ToLower(strings.TrimSpace(owner))
	guests := e.Attendees[:0]
	for _, a := range e.Attendees {
		a.Address = strings.TrimSpace(a.Address)
		if a.Address == "" || strings.ToLower(a.Address) == me {
			continue
		}
		guests = append(guests, a)
	}
	e.AttendeeCount = len(guests)
	if len(guests) > MaxAttendees {
		guests = guests[:MaxAttendees]
	}
	e.Attendees = guests
	if len(e.Attendees) == 0 {
		e.Attendees = nil
	}
	if e.Organizer != nil && strings.TrimSpace(e.Organizer.Address) == "" {
		e.Organizer = nil
	}
}

// Result sorts the events by start (then end, calendar and id, so the
// order is stable), keeps the earliest MaxEvents and builds the packet.
func (o ListOptions) Result(calendars []string, events []packet.CalendarEvent) packet.CalendarEvents {
	sort.SliceStable(events, func(i, j int) bool {
		a, b := events[i], events[j]
		switch {
		case !a.Start.Equal(b.Start):
			return a.Start.Before(b.Start)
		case !a.End.Equal(b.End):
			return a.End.Before(b.End)
		case a.CalendarID != b.CalendarID:
			return a.CalendarID < b.CalendarID
		}
		return a.EventID < b.EventID
	})
	out := packet.CalendarEvents{Start: o.Start, End: o.End, TimeZone: o.ZoneName, Calendars: calendars, Events: events}
	if out.Events == nil {
		out.Events = []packet.CalendarEvent{}
	}
	if o.MaxEvents > 0 && len(out.Events) > o.MaxEvents {
		out.Events, out.Truncated = out.Events[:o.MaxEvents], true
	}
	return out
}

// AllDayTimes turns an all-day event's days (YYYY-MM-DD, end exclusive)
// into instants in loc.
func AllDayTimes(e *packet.CalendarEvent, startDate, endDate string, loc *time.Location) error {
	s, err := DayStart(startDate, loc)
	if err != nil {
		return fmt.Errorf("calendar: all-day start %q: %w", startDate, err)
	}
	en, err := DayStart(endDate, loc)
	if err != nil {
		return fmt.Errorf("calendar: all-day end %q: %w", endDate, err)
	}
	e.AllDay, e.StartDate, e.EndDate, e.Start, e.End = true, startDate, endDate, s.UTC(), en.UTC()
	return nil
}

// NearestDay is the day (YYYY-MM-DD) whose start in loc is nearest to t: a
// provider that sends an all-day event's day as an instant shifted into
// another zone still names the right day, as long as the two zones are less
// than 12 hours apart.
func NearestDay(t time.Time, loc *time.Location) string {
	return t.In(loc).Add(12 * time.Hour).Format(DateLayout)
}

// Cut shortens s to at most n characters, on a rune boundary.
func Cut(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

var (
	reDrop  = regexp.MustCompile(`(?is)<(script|style|head)[^>]*>.*?</(script|style|head)>`)
	reBreak = regexp.MustCompile(`(?i)<(br|/p|/div|/li|/tr|/h[1-6])[^>]*>`)
	reTag   = regexp.MustCompile(`<[^>]*>`)
	reBlank = regexp.MustCompile(`\n{3,}`)
)

// PlainText turns an event description that may be HTML (Google's are,
// often) into plain text.
func PlainText(s string) string {
	if !strings.Contains(s, "<") && !strings.Contains(s, "&") {
		return s
	}
	s = reDrop.ReplaceAllString(s, "")
	s = reBreak.ReplaceAllString(s, "\n")
	s = reTag.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(l)
	}
	return strings.TrimSpace(reBlank.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}
