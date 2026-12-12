package calendar

import (
	"fmt"
	"net/mail"
	"strings"
	"time"

	// Time zones are named by the flow (IANA names). Embed the database so a
	// host image without /usr/share/zoneinfo reads them the same way.
	_ "time/tzdata"

	"github.com/flowdsl/integrations/packet"
)

// MaxGuests is the most attendees one event may invite. Every attendee gets
// an email in the owner's name, so a flow can't invite a mailing list.
const MaxGuests = 50

// InvalidError is an event the provider must not be asked to create: the
// flow's packet is wrong, so retrying it can't help.
type InvalidError struct{ Reason string }

func (e *InvalidError) Error() string { return "calendar: invalid event: " + e.Reason }

func invalid(format string, a ...any) error { return &InvalidError{Reason: fmt.Sprintf(format, a...)} }

// Times is when an event happens, checked and put in its time zone.
type Times struct {
	AllDay bool
	// Zone is the IANA name the event is shown in, "" when the flow gave
	// none (the provider then uses the calendar's own zone).
	Zone string
	// Start and End are the event's instants in Zone (UTC when Zone is "").
	Start, End time.Time
	// StartDate and EndDate are set for an all-day event (YYYY-MM-DD):
	// EndDate is the day after the last day, as both Google and Graph want.
	StartDate, EndDate string
}

// DateLayout is how an all-day event's days are written.
const DateLayout = "2006-01-02"

// TimesOf checks an event's start, end, time zone and all-day flag.
//
// start and end are instants: a timed event is never moved by a time zone
// or a daylight-saving change, the zone only says how it is shown. An
// all-day event names whole days, so it needs the zone the days are in, and
// start and end must each be the first instant of a day there (local
// midnight, or the first instant after it on a day whose midnight a
// daylight-saving change skips).
func TimesOf(start, end time.Time, zone string, allDay bool) (Times, error) {
	if start.IsZero() || end.IsZero() {
		return Times{}, invalid("start and end are required")
	}
	if !end.After(start) {
		return Times{}, invalid("end must be after start")
	}
	t := Times{AllDay: allDay, Zone: strings.TrimSpace(zone)}
	loc := time.UTC
	if t.Zone != "" {
		if t.Zone == "Local" {
			return Times{}, invalid("time zone %q is not an IANA name", t.Zone)
		}
		l, err := time.LoadLocation(t.Zone)
		if err != nil {
			return Times{}, invalid("unknown time zone %q (use an IANA name such as Europe/Warsaw)", t.Zone)
		}
		loc = l
	}
	t.Start, t.End = start.In(loc), end.In(loc)
	if !allDay {
		return t, nil
	}
	if t.Zone == "" {
		return Times{}, invalid("an all-day event needs timeZone: the days are in a time zone")
	}
	for _, x := range []time.Time{t.Start, t.End} {
		if !x.Equal(StartOfDay(x)) {
			return Times{}, invalid("an all-day event starts and ends at midnight in %s; %s is not", t.Zone, x.Format(time.RFC3339))
		}
	}
	t.StartDate, t.EndDate = t.Start.Format(DateLayout), t.End.Format(DateLayout)
	return t, nil
}

// StartOfDay is the first instant of t's day in t's location.
func StartOfDay(t time.Time) time.Time {
	// Walk back from noon in quarter hours (every zone's offsets and changes
	// fall on them) while still on the same day: midnight when it exists, else
	// the first instant after the change that skipped it. time.Date alone
	// doesn't say which side of a skipped midnight it picks.
	y, m, d := t.Date()
	loc := t.Location()
	s := time.Date(y, m, d, 12, 0, 0, 0, loc)
	for {
		p := s.Add(-15 * time.Minute).In(loc)
		if _, _, pd := p.Date(); pd != d {
			return s
		}
		s = p
	}
}

// DayStart is the first instant of the day named by date (YYYY-MM-DD) in
// loc: what a provider's all-day date means as an instant.
func DayStart(date string, loc *time.Location) (time.Time, error) {
	d, err := time.Parse(DateLayout, date) // the day's name only; loc may skip its midnight
	if err != nil {
		return time.Time{}, err
	}
	y, m, day := d.Date()
	return StartOfDay(time.Date(y, m, day, 12, 0, 0, 0, loc)), nil
}

// Guests checks the attendees and returns them without duplicates and
// without the owner (who is the organiser, not a guest), in the order given.
func Guests(attendees []packet.Address, owner string) ([]packet.Address, error) {
	seen := map[string]bool{strings.ToLower(strings.TrimSpace(owner)): true}
	out := make([]packet.Address, 0, len(attendees))
	for _, a := range attendees {
		addr := strings.TrimSpace(a.Address)
		p, err := mail.ParseAddress(addr)
		if err != nil || p.Address != addr {
			return nil, invalid("attendee %q is not an email address", addr)
		}
		k := strings.ToLower(addr)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, packet.Address{Name: strings.TrimSpace(a.Name), Address: addr})
	}
	if len(out) > MaxGuests {
		return nil, invalid("at most %d attendees: each one gets an invitation", MaxGuests)
	}
	return out, nil
}

// Addresses lists the guests' addresses (EventCreated.invited).
func Addresses(guests []packet.Address) []string {
	if len(guests) == 0 {
		return nil
	}
	out := make([]string, len(guests))
	for i, g := range guests {
		out[i] = g.Address
	}
	return out
}
