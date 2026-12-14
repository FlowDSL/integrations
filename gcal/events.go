package gcal

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/flowdsl/integrations/calendar"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// IdempotencyProperty is the private extended property that carries the
// flow's idempotency key on every event CreateEvent adds.
const IdempotencyProperty = "flowdslIdempotencyKey"

// GroupProperty is the private extended property that carries the flow's
// groupKey (one trip's flights and hotel) when it gave one, so FindEvents
// finds the events a flow made together.
const GroupProperty = "flowdslGroupKey"

// EventID is the event id CreateEvent gives the event for an idempotency
// key on a calendar: the same key always names the same event, so a retry
// finds the first try's event (Google answers 409) instead of adding a
// second one. Google event ids are base32hex (a-v, 0-9), 5 to 1024
// characters.
func EventID(calendarID, key string) string {
	sum := sha256.Sum256([]byte(calendarID + "\x00" + key))
	return "fd" + strings.ToLower(base32.HexEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:]))
}

type eventTime struct {
	Date     string `json:"date,omitempty"`
	DateTime string `json:"dateTime,omitempty"`
	TimeZone string `json:"timeZone,omitempty"`
}

type attendee struct {
	Email       string `json:"email"`
	DisplayName string `json:"displayName,omitempty"`
	Self        bool   `json:"self,omitempty"`
	Organizer   bool   `json:"organizer,omitempty"`
}

type event struct {
	ID                 string     `json:"id,omitempty"`
	Status             string     `json:"status,omitempty"`
	HTMLLink           string     `json:"htmlLink,omitempty"`
	Summary            string     `json:"summary,omitempty"`
	Description        string     `json:"description,omitempty"`
	Location           string     `json:"location,omitempty"`
	Start              eventTime  `json:"start"`
	End                eventTime  `json:"end"`
	Attendees          []attendee `json:"attendees,omitempty"`
	ExtendedProperties *struct {
		Private map[string]string `json:"private,omitempty"`
	} `json:"extendedProperties,omitempty"`
}

// CreateEvent adds an approved event to the owner's calendar (primary when
// calendarID is empty) and invites the attendees: Google emails each of
// them an invitation from the owner (sendUpdates=all; none when there are
// no attendees).
//
// It refuses a packet without an approval before calling Google. A groupKey
// is stamped as a second private property (GroupProperty), for FindEvents.
// The event id comes from the idempotency key (EventID), so a retry after a lost
// answer gets 409 and returns the event the first try made, and nobody is
// invited twice. An event the owner deleted meanwhile keeps its id at
// Google: the retry returns it (status cancelled) rather than add it again.
//
// A timed event is the same instants whatever its time zone; the zone is
// sent so Google shows it there. An all-day event is sent as dates.
func (c *Client) CreateEvent(ctx context.Context, calendarID string, req packet.EventApproved) (packet.EventCreated, error) {
	if req.Approval.By == "" || req.Approval.At.IsZero() {
		return packet.EventCreated{}, connect.ErrNotApproved
	}
	if req.IdempotencyKey == "" {
		return packet.EventCreated{}, errors.New("gcal: idempotencyKey is required")
	}
	if strings.TrimSpace(req.Title) == "" {
		return packet.EventCreated{}, &calendar.InvalidError{Reason: "title is required"}
	}
	when, err := calendar.TimesOf(req.Start, req.End, req.TimeZone, req.AllDay)
	if err != nil {
		return packet.EventCreated{}, err
	}
	guests, err := calendar.Guests(req.Attendees, c.acct.Address)
	if err != nil {
		return packet.EventCreated{}, err
	}
	if calendarID == "" {
		calendarID = PrimaryCalendar
	}
	id := EventID(calendarID, req.IdempotencyKey)
	ev := event{
		ID:          id,
		Summary:     strings.TrimSpace(req.Title),
		Description: req.Notes,
		Location:    req.Location,
	}
	ev.ExtendedProperties = &struct {
		Private map[string]string `json:"private,omitempty"`
	}{Private: map[string]string{IdempotencyProperty: req.IdempotencyKey}}
	if req.GroupKey != "" {
		ev.ExtendedProperties.Private[GroupProperty] = req.GroupKey
	}
	if when.AllDay {
		ev.Start, ev.End = eventTime{Date: when.StartDate}, eventTime{Date: when.EndDate}
	} else {
		ev.Start = eventTime{DateTime: when.Start.Format(time.RFC3339), TimeZone: when.Zone}
		ev.End = eventTime{DateTime: when.End.Format(time.RFC3339), TimeZone: when.Zone}
	}
	for _, g := range guests {
		ev.Attendees = append(ev.Attendees, attendee{Email: g.Address, DisplayName: g.Name})
	}
	q := url.Values{"sendUpdates": {"none"}}
	if len(guests) > 0 {
		q.Set("sendUpdates", "all")
	}
	path := "/calendars/" + calendarID + "/events"
	var got event
	err = c.call(ctx, http.MethodPost, path, q, ev, &got)
	var ge *Error
	if errors.As(err, &ge) && ge.Status == http.StatusConflict {
		// The first try made it (or the id is taken). Read it and check it is
		// ours before reporting it.
		got = event{}
		if err := c.call(ctx, http.MethodGet, path+"/"+id, nil, nil, &got); err != nil {
			return packet.EventCreated{}, err
		}
		if got.ExtendedProperties == nil || got.ExtendedProperties.Private[IdempotencyProperty] != req.IdempotencyKey {
			return packet.EventCreated{}, fmt.Errorf("gcal: event id %s is taken by an event this key did not make", id)
		}
	} else if err != nil {
		return packet.EventCreated{}, err
	}
	return got.created(when)
}

func (e *event) created(when calendar.Times) (packet.EventCreated, error) {
	out := packet.EventCreated{EventID: e.ID, WebLink: e.HTMLLink}
	if e.Start.Date != "" {
		loc := when.Start.Location()
		if e.Start.TimeZone != "" {
			if l, err := time.LoadLocation(e.Start.TimeZone); err == nil {
				loc = l
			}
		}
		s, err := calendar.DayStart(e.Start.Date, loc)
		if err != nil {
			return packet.EventCreated{}, fmt.Errorf("gcal: event start %q: %w", e.Start.Date, err)
		}
		en, err := calendar.DayStart(e.End.Date, loc)
		if err != nil {
			return packet.EventCreated{}, fmt.Errorf("gcal: event end %q: %w", e.End.Date, err)
		}
		out.Start, out.End, out.AllDay = s.UTC(), en.UTC(), true
	} else {
		s, err := time.Parse(time.RFC3339, e.Start.DateTime)
		if err != nil {
			return packet.EventCreated{}, fmt.Errorf("gcal: event start %q: %w", e.Start.DateTime, err)
		}
		en, err := time.Parse(time.RFC3339, e.End.DateTime)
		if err != nil {
			return packet.EventCreated{}, fmt.Errorf("gcal: event end %q: %w", e.End.DateTime, err)
		}
		out.Start, out.End = s.UTC(), en.UTC()
	}
	for _, a := range e.Attendees {
		if !a.Self && !a.Organizer {
			out.Invited = append(out.Invited, a.Email)
		}
	}
	return out, nil
}
