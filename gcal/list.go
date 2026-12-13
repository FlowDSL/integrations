package gcal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/calendar"
	"github.com/flowdsl/integrations/packet"
)

var _ calendar.EventLister = (*Client)(nil)

// pageSize is how many events one events.list page asks for (Google's
// default; its maximum is 2500).
const pageSize = 250

// ErrNoCalendarList is returned for AllOwned: listing the owner's calendars
// needs calendar.calendarlist.readonly, which no node asks for.
var ErrNoCalendarList = errors.New("gcal: \"all calendars I own\" is not built for Google Calendar: it needs the calendar-list permission; name the calendars instead")

type listedEvent struct {
	ID               string    `json:"id"`
	Status           string    `json:"status"`
	HTMLLink         string    `json:"htmlLink"`
	Summary          string    `json:"summary"`
	Description      string    `json:"description"`
	Location         string    `json:"location"`
	Visibility       string    `json:"visibility"`
	Transparency     string    `json:"transparency"`
	EventType        string    `json:"eventType"`
	Start            eventTime `json:"start"`
	End              eventTime `json:"end"`
	RecurringEventID string    `json:"recurringEventId"`
	HangoutLink      string    `json:"hangoutLink"`
	ConferenceData   *struct{} `json:"conferenceData"`
	Organizer        *struct {
		Email       string `json:"email"`
		DisplayName string `json:"displayName"`
		Self        bool   `json:"self"`
	} `json:"organizer"`
	Attendees []struct {
		Email          string `json:"email"`
		DisplayName    string `json:"displayName"`
		Self           bool   `json:"self"`
		Organizer      bool   `json:"organizer"`
		Resource       bool   `json:"resource"`
		Optional       bool   `json:"optional"`
		ResponseStatus string `json:"responseStatus"`
	} `json:"attendees"`
}

type eventsPage struct {
	AccessRole    string        `json:"accessRole"`
	TimeZone      string        `json:"timeZone"`
	Items         []listedEvent `json:"items"`
	NextPageToken string        `json:"nextPageToken"`
}

// ListEvents lists the events of the owner's calendars that overlap the
// range, on events.list with the calendar.events.readonly scope. Recurring
// events come as their occurrences (singleEvents). Cancelled events are
// left out.
//
// Only calendars the owner owns are read: events.list says the caller's
// accessRole, and anything but "owner" (a calendar shared with them) is
// refused with calendar.NotOwnedError before its events are returned.
// AllOwned is not built (ErrNoCalendarList).
func (c *Client) ListEvents(ctx context.Context, o calendar.ListOptions) (packet.CalendarEvents, error) {
	if o.Zone == nil {
		o.Zone = time.UTC
	}
	if o.AllOwned {
		return packet.CalendarEvents{}, ErrNoCalendarList
	}
	ids, err := o.CalendarIDs()
	if err != nil {
		return packet.CalendarEvents{}, err
	}
	var all []packet.CalendarEvent
	for _, id := range ids {
		evs, err := c.listCalendar(ctx, id, o)
		if err != nil {
			return packet.CalendarEvents{}, err
		}
		all = append(all, evs...)
	}
	return o.Result(ids, all), nil
}

func (c *Client) listCalendar(ctx context.Context, calendarID string, o calendar.ListOptions) ([]packet.CalendarEvent, error) {
	if strings.ContainsAny(calendarID, "/?") {
		return nil, &calendar.InvalidError{Reason: fmt.Sprintf("calendar id %q is not a Google calendar id", calendarID)}
	}
	q := url.Values{
		"timeMin":      {o.Start.Format(time.RFC3339)},
		"timeMax":      {o.End.Format(time.RFC3339)},
		"singleEvents": {"true"},
		"orderBy":      {"startTime"},
		"maxResults":   {strconv.Itoa(pageSize)},
	}
	var out []packet.CalendarEvent
	for page := 0; ; page++ {
		var p eventsPage
		if err := c.call(ctx, http.MethodGet, "/calendars/"+calendarID+"/events", q, nil, &p); err != nil {
			return nil, err
		}
		if page == 0 && p.AccessRole != "owner" {
			return nil, &calendar.NotOwnedError{CalendarID: calendarID, Role: p.AccessRole}
		}
		loc := o.Zone
		if o.ZoneName == "" && p.TimeZone != "" {
			if l, err := time.LoadLocation(p.TimeZone); err == nil {
				loc = l // no zone asked: an all-day event's days are the calendar's
			}
		}
		for i := range p.Items {
			ev, ok, err := p.Items[i].packet(calendarID, loc)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			o.Tidy(&ev, c.acct.Address)
			out = append(out, ev)
		}
		// Pages come in start order, so the calendar's earliest MaxEvents
		// are all the merged list can keep from it.
		if p.NextPageToken == "" || o.MaxEvents > 0 && len(out) > o.MaxEvents {
			return out, nil
		}
		q.Set("pageToken", p.NextPageToken)
	}
}

func (e *listedEvent) packet(calendarID string, loc *time.Location) (packet.CalendarEvent, bool, error) {
	if e.Status == "cancelled" {
		return packet.CalendarEvent{}, false, nil
	}
	out := packet.CalendarEvent{
		EventID:    e.ID,
		CalendarID: calendarID,
		Private:    e.Visibility == "private" || e.Visibility == "confidential",
		Title:      e.Summary,
		Location:   e.Location,
		WebLink:    e.HTMLLink,
		Recurring:  e.RecurringEventID != "",
		SeriesID:   e.RecurringEventID,
	}
	if e.Start.Date != "" {
		if err := calendar.AllDayTimes(&out, e.Start.Date, e.End.Date, loc); err != nil {
			return packet.CalendarEvent{}, false, err
		}
	} else {
		s, err := time.Parse(time.RFC3339, e.Start.DateTime)
		if err != nil {
			return packet.CalendarEvent{}, false, fmt.Errorf("gcal: event start %q: %w", e.Start.DateTime, err)
		}
		en, err := time.Parse(time.RFC3339, e.End.DateTime)
		if err != nil {
			return packet.CalendarEvent{}, false, fmt.Errorf("gcal: event end %q: %w", e.End.DateTime, err)
		}
		out.Start, out.End = s.UTC(), en.UTC()
	}
	out.MyResponse = "none"
	if e.Organizer != nil {
		if e.Organizer.Self {
			out.MyResponse = "organizer"
		}
		out.Organizer = &packet.Address{Name: e.Organizer.DisplayName, Address: e.Organizer.Email}
	}
	if len(e.Attendees) == 0 && (e.Organizer == nil || e.Organizer.Self) {
		out.MyResponse = "organizer" // the owner's own event without guests
	}
	for _, a := range e.Attendees {
		if a.Self {
			if out.MyResponse != "organizer" {
				out.MyResponse = response(a.ResponseStatus)
			}
			continue
		}
		if a.Resource {
			continue // a room, not a person
		}
		out.Attendees = append(out.Attendees, packet.Attendee{Name: a.DisplayName, Address: a.Email, Response: response(a.ResponseStatus), Optional: a.Optional})
	}
	switch {
	case e.EventType == "outOfOffice":
		out.ShowAs = "outOfOffice"
	case e.EventType == "workingLocation":
		out.ShowAs = "workingElsewhere"
	case e.Transparency == "transparent":
		out.ShowAs = "free"
	case out.MyResponse == "tentative":
		out.ShowAs = "tentative"
	default:
		out.ShowAs = "busy"
	}
	out.OnlineMeeting = e.HangoutLink != "" || e.ConferenceData != nil
	out.Description = calendar.PlainText(e.Description)
	return out, true, nil
}

func response(s string) string {
	switch s {
	case "accepted", "tentative", "declined":
		return s
	}
	return "none"
}
