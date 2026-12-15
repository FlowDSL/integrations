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
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

var _ calendar.EventUpdater = (*Client)(nil)

// maxFindPages bounds the pages one group key reads (Google may answer a
// page with fewer events than asked for and a next page token).
const maxFindPages = 5

type foundEvent struct {
	ID           string    `json:"id"`
	Status       string    `json:"status"`
	HTMLLink     string    `json:"htmlLink"`
	Summary      string    `json:"summary"`
	Location     string    `json:"location"`
	Transparency string    `json:"transparency"`
	EventType    string    `json:"eventType"`
	Start        eventTime `json:"start"`
	End          eventTime `json:"end"`
	Attendees    []struct {
		Email string `json:"email"`
		Self  bool   `json:"self"`
	} `json:"attendees"`
	ExtendedProperties *struct {
		Private map[string]string `json:"private"`
	} `json:"extendedProperties"`
}

func (e *foundEvent) private(name string) string {
	if e.ExtendedProperties == nil {
		return ""
	}
	return e.ExtendedProperties.Private[name]
}

func (c *Client) guests(e *foundEvent) bool {
	addrs := make([]string, 0, len(e.Attendees))
	for _, a := range e.Attendees {
		if !a.Self {
			addrs = append(addrs, a.Email)
		}
	}
	return calendar.HasGuests(addrs, c.acct.Address)
}

// calendarPath is the events collection of a calendar, primary when
// calendarID is empty (as CreateEvent).
func calendarPath(calendarID string) (string, string, error) {
	if calendarID == "" {
		calendarID = PrimaryCalendar
	}
	if strings.ContainsAny(calendarID, "/?#") {
		return "", "", &calendar.InvalidError{Reason: fmt.Sprintf("calendar id %q is not a Google calendar id", calendarID)}
	}
	return calendarID, "/calendars/" + calendarID + "/events", nil
}

// FindEvents returns the events of the calendar (primary when calendarID
// is empty) stamped with one of the group keys, earliest first, at most
// calendar.MaxPerGroup per key: events.list with privateExtendedProperty,
// so events no flow made are never read (each answer is checked for the
// stamp again). Deleted events are asked for too (showDeleted): an event
// the owner deleted comes back as removed, so a flow never adds it again.
// An event without an idempotency stamp can't be changed by UpdateEvent
// and is left out.
func (c *Client) FindEvents(ctx context.Context, calendarID string, groupKeys []string) ([]packet.FoundEvent, error) {
	keys, err := calendar.GroupKeys(groupKeys)
	if err != nil {
		return nil, err
	}
	_, path, err := calendarPath(calendarID)
	if err != nil {
		return nil, err
	}
	var out []packet.FoundEvent
	for _, k := range keys {
		q := url.Values{
			"privateExtendedProperty": {GroupProperty + "=" + k},
			"showDeleted":             {"true"},
			"singleEvents":            {"false"},
			"maxResults":              {strconv.Itoa(calendar.MaxPerGroup)},
		}
		var group []packet.FoundEvent
		for page := 0; page < maxFindPages; page++ {
			var p struct {
				TimeZone      string       `json:"timeZone"`
				Items         []foundEvent `json:"items"`
				NextPageToken string       `json:"nextPageToken"`
			}
			if err := c.call(ctx, http.MethodGet, path, q, nil, &p); err != nil {
				return nil, err
			}
			for i := range p.Items {
				e := &p.Items[i]
				key := e.private(IdempotencyProperty)
				if e.private(GroupProperty) != k || key == "" {
					continue
				}
				f, err := c.found(e, k, key, p.TimeZone)
				if err != nil {
					return nil, err
				}
				group = append(group, f)
			}
			if p.NextPageToken == "" || len(group) >= calendar.MaxPerGroup {
				break
			}
			q.Set("pageToken", p.NextPageToken)
		}
		out = append(out, calendar.Earliest(group)...)
	}
	return calendar.Found(out), nil
}

func (c *Client) found(e *foundEvent, group, key, calendarZone string) (packet.FoundEvent, error) {
	out := packet.FoundEvent{
		EventID: e.ID, EventKey: key, GroupKey: group, Title: e.Summary, Location: e.Location,
		WebLink: e.HTMLLink, HasGuests: c.guests(e), Removed: e.Status == "cancelled",
	}
	switch {
	case e.EventType == "outOfOffice":
		out.ShowAs = "outOfOffice"
	case e.EventType == "workingLocation":
		out.ShowAs = "workingElsewhere"
	case e.Transparency == "transparent":
		out.ShowAs = "free"
	default:
		out.ShowAs = "busy"
	}
	// The event's zone, else the calendar's (an all-day event has none of
	// its own: its days are the calendar's).
	loc := time.UTC
	for _, z := range []string{e.Start.TimeZone, calendarZone} {
		if z == "" || z == "Local" {
			continue
		}
		if l, err := time.LoadLocation(z); err == nil {
			loc, out.TimeZone = l, z
			break
		}
	}
	if e.Start.Date != "" {
		var days packet.CalendarEvent
		if err := calendar.AllDayTimes(&days, e.Start.Date, e.End.Date, loc); err != nil {
			return packet.FoundEvent{}, err
		}
		out.Start, out.End, out.AllDay = days.Start, days.End, true
		return out, nil
	}
	if e.Start.DateTime == "" && out.Removed {
		return out, nil // a deleted event Google keeps without its times
	}
	s, err := time.Parse(time.RFC3339, e.Start.DateTime)
	if err != nil {
		return packet.FoundEvent{}, fmt.Errorf("gcal: event start %q: %w", e.Start.DateTime, err)
	}
	en, err := time.Parse(time.RFC3339, e.End.DateTime)
	if err != nil {
		return packet.FoundEvent{}, fmt.Errorf("gcal: event end %q: %w", e.End.DateTime, err)
	}
	out.Start, out.End = s.UTC(), en.UTC()
	return out, nil
}

// UpdateEvent changes the event whose idempotency stamp is req.EventKey on
// the calendar (primary when calendarID is empty): summary, description,
// start, end (dates for an all-day event), location and transparency
// (free: transparent, busy: opaque), with sendUpdates=none. The event is
// the one CreateEvent made for that key (EventID), read first: no such
// event, one whose stamp is not the key, or one the owner deleted (status
// cancelled) is Updated false, nothing written. It refuses without an
// approval before calling Google, refuses an event with guests
// (calendar.ErrHasGuests) and never sends attendees.
func (c *Client) UpdateEvent(ctx context.Context, calendarID string, req packet.EventUpdateApproved) (packet.EventUpdated, error) {
	if req.Approval.By == "" || req.Approval.At.IsZero() {
		return packet.EventUpdated{}, connect.ErrNotApproved
	}
	u, err := calendar.CheckUpdate(req)
	if err != nil {
		return packet.EventUpdated{}, err
	}
	cal, path, err := calendarPath(calendarID)
	if err != nil {
		return packet.EventUpdated{}, err
	}
	path += "/" + EventID(cal, req.EventKey)
	var e foundEvent
	err = c.call(ctx, http.MethodGet, path, nil, nil, &e)
	var ge *Error
	if errors.As(err, &ge) && (ge.Status == http.StatusNotFound || ge.Status == http.StatusGone) {
		return packet.EventUpdated{Updated: false}, nil
	}
	if err != nil {
		return packet.EventUpdated{}, err
	}
	if e.private(IdempotencyProperty) != req.EventKey || e.Status == "cancelled" {
		return packet.EventUpdated{Updated: false}, nil
	}
	if c.guests(&e) {
		return packet.EventUpdated{}, calendar.ErrHasGuests
	}
	transparency := "opaque"
	if u.ShowAs == calendar.ShowFree {
		transparency = "transparent"
	}
	// PATCH merges nested objects: the side of start and end not used is
	// cleared with null, so a timed event can become all-day and back.
	var start, end map[string]any
	if u.AllDay {
		start = map[string]any{"date": u.StartDate, "dateTime": nil, "timeZone": nil}
		end = map[string]any{"date": u.EndDate, "dateTime": nil, "timeZone": nil}
	} else {
		var zone any
		if u.Zone != "" {
			zone = u.Zone
		}
		start = map[string]any{"dateTime": u.Start.Format(time.RFC3339), "timeZone": zone, "date": nil}
		end = map[string]any{"dateTime": u.End.Format(time.RFC3339), "timeZone": zone, "date": nil}
	}
	body := map[string]any{
		"summary":      u.Title,
		"description":  u.Notes,
		"location":     u.Location,
		"transparency": transparency,
		"start":        start,
		"end":          end,
	}
	var got event
	if err := c.call(ctx, http.MethodPatch, path, url.Values{"sendUpdates": {"none"}}, body, &got); err != nil {
		return packet.EventUpdated{}, err
	}
	done, err := got.created(u.Times)
	if err != nil {
		return packet.EventUpdated{}, err
	}
	return packet.EventUpdated{EventID: done.EventID, Updated: true, Start: &done.Start, End: &done.End, AllDay: done.AllDay, WebLink: done.WebLink}, nil
}
