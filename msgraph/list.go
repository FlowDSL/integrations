package msgraph

import (
	"context"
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

// Fields asked for when listing events. body is added only when the node's
// includeDescription is on. onlineMeeting (the join link) is never asked for.
const eventSelect = "id,subject,start,end,isAllDay,sensitivity,showAs,isOrganizer,responseStatus,organizer,attendees,location,isOnlineMeeting,webLink,type,seriesMasterId,isCancelled"

// viewPage is how many events one calendarView page asks for.
const viewPage = 100

type listedEvent struct {
	ID             string     `json:"id"`
	Subject        string     `json:"subject"`
	Body           *itemBody  `json:"body"`
	Start          dateTimeTZ `json:"start"`
	End            dateTimeTZ `json:"end"`
	IsAllDay       bool       `json:"isAllDay"`
	Sensitivity    string     `json:"sensitivity"`
	ShowAs         string     `json:"showAs"`
	IsOrganizer    bool       `json:"isOrganizer"`
	ResponseStatus *struct {
		Response string `json:"response"`
	} `json:"responseStatus"`
	Organizer *recipient `json:"organizer"`
	Attendees []struct {
		Type   string `json:"type"`
		Status *struct {
			Response string `json:"response"`
		} `json:"status"`
		EmailAddress emailAddress `json:"emailAddress"`
	} `json:"attendees"`
	Location *struct {
		DisplayName string `json:"displayName"`
	} `json:"location"`
	IsOnlineMeeting bool   `json:"isOnlineMeeting"`
	WebLink         string `json:"webLink"`
	Type            string `json:"type"`
	SeriesMasterID  string `json:"seriesMasterId"`
	IsCancelled     bool   `json:"isCancelled"`
}

type ownedCalendar struct {
	ID    string        `json:"id"`
	Owner *emailAddress `json:"owner"`
}

// ListEvents lists the events of the owner's calendars that overlap the
// range, on calendarView with the Calendars.Read scope. calendarView
// expands recurring events into occurrences. Cancelled events are left out.
//
// Only calendars the owner owns are read: a named calendar's owner is
// checked first, and AllOwned keeps the calendars whose owner is the
// account. A calendar shared with the owner is refused with
// calendar.NotOwnedError (reading it would also need Calendars.Read.Shared,
// which no node asks for).
func (c *Client) ListEvents(ctx context.Context, o calendar.ListOptions) (packet.CalendarEvents, error) {
	if o.Zone == nil {
		o.Zone = time.UTC
	}
	var ids []string
	var err error
	if o.AllOwned {
		ids, err = c.ownedCalendars(ctx)
	} else {
		ids, err = o.CalendarIDs()
	}
	if err != nil {
		return packet.CalendarEvents{}, err
	}
	var all []packet.CalendarEvent
	for _, id := range ids {
		evs, err := c.listCalendar(ctx, id, o, !o.AllOwned)
		if err != nil {
			return packet.CalendarEvents{}, err
		}
		all = append(all, evs...)
	}
	return o.Result(ids, all), nil
}

func (c *Client) mine(cal ownedCalendar) bool {
	return cal.Owner != nil && strings.EqualFold(strings.TrimSpace(cal.Owner.Address), strings.TrimSpace(c.acct.Address))
}

func (c *Client) ownedCalendars(ctx context.Context) ([]string, error) {
	var ids []string
	path, q := "/me/calendars", url.Values{"$select": {"id,owner"}, "$top": {"50"}}
	for {
		var p struct {
			Value    []ownedCalendar `json:"value"`
			NextLink string          `json:"@odata.nextLink"`
		}
		if err := c.call(ctx, http.MethodGet, path, q, nil, &p); err != nil {
			return nil, err
		}
		for _, cal := range p.Value {
			if c.mine(cal) {
				ids = append(ids, cal.ID)
			}
		}
		if p.NextLink == "" {
			break
		}
		path, q = p.NextLink, nil
	}
	if len(ids) == 0 {
		return []string{calendar.Primary}, nil
	}
	if len(ids) > calendar.MaxCalendars {
		ids = ids[:calendar.MaxCalendars]
	}
	return ids, nil
}

func (c *Client) listCalendar(ctx context.Context, calendarID string, o calendar.ListOptions, checkOwner bool) ([]packet.CalendarEvent, error) {
	base := "/me/calendar"
	if calendarID != calendar.Primary {
		if strings.ContainsAny(calendarID, "/?#") {
			return nil, &calendar.InvalidError{Reason: fmt.Sprintf("calendar id %q is not an Outlook calendar id", calendarID)}
		}
		base = "/me/calendars/" + calendarID
		if checkOwner {
			var cal ownedCalendar
			if err := c.call(ctx, http.MethodGet, base, url.Values{"$select": {"id,owner"}}, nil, &cal); err != nil {
				return nil, err
			}
			if !c.mine(cal) {
				owner := "another owner"
				if cal.Owner != nil && cal.Owner.Address != "" {
					owner = "owned by " + cal.Owner.Address
				}
				return nil, &calendar.NotOwnedError{CalendarID: calendarID, Role: owner}
			}
		}
	}
	sel := eventSelect
	prefer := []string{preferUTC}
	if o.IncludeDescription {
		sel += ",body"
		prefer = append(prefer, preferText)
	}
	path := base + "/calendarView"
	q := url.Values{
		"startDateTime": {o.Start.UTC().Format(time.RFC3339)},
		"endDateTime":   {o.End.UTC().Format(time.RFC3339)},
		"$select":       {sel},
		"$orderby":      {"start/dateTime"},
		"$top":          {strconv.Itoa(viewPage)},
	}
	var out []packet.CalendarEvent
	for {
		var p struct {
			Value    []listedEvent `json:"value"`
			NextLink string        `json:"@odata.nextLink"`
		}
		if err := c.call(ctx, http.MethodGet, path, q, nil, &p, prefer...); err != nil {
			return nil, err
		}
		for i := range p.Value {
			ev, ok, err := p.Value[i].packet(calendarID, o.Zone)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			o.Tidy(&ev, c.acct.Address)
			out = append(out, ev)
		}
		if p.NextLink == "" || o.MaxEvents > 0 && len(out) > o.MaxEvents {
			return out, nil
		}
		path, q = p.NextLink, nil
	}
}

func (e *listedEvent) packet(calendarID string, loc *time.Location) (packet.CalendarEvent, bool, error) {
	if e.IsCancelled {
		return packet.CalendarEvent{}, false, nil
	}
	out := packet.CalendarEvent{
		EventID:       e.ID,
		CalendarID:    calendarID,
		Private:       e.Sensitivity == "private" || e.Sensitivity == "confidential",
		Title:         e.Subject,
		WebLink:       e.WebLink,
		OnlineMeeting: e.IsOnlineMeeting,
		Recurring:     e.Type == "occurrence" || e.Type == "exception",
		SeriesID:      e.SeriesMasterID,
	}
	start, err := fromGraph(e.Start)
	if err != nil {
		return packet.CalendarEvent{}, false, err
	}
	end, err := fromGraph(e.End)
	if err != nil {
		return packet.CalendarEvent{}, false, err
	}
	if e.IsAllDay {
		// Graph sends an all-day event's days as instants in the Prefer
		// zone: name the days nearest to them in the range's zone.
		if err := calendar.AllDayTimes(&out, calendar.NearestDay(start, loc), calendar.NearestDay(end, loc), loc); err != nil {
			return packet.CalendarEvent{}, false, err
		}
	} else {
		out.Start, out.End = start, end
	}
	if e.Location != nil {
		out.Location = e.Location.DisplayName
	}
	if e.Body != nil {
		out.Description = e.Body.Content
	}
	if e.Organizer != nil && e.Organizer.EmailAddress.Address != "" {
		out.Organizer = &packet.Address{Name: e.Organizer.EmailAddress.Name, Address: e.Organizer.EmailAddress.Address}
	}
	out.MyResponse = "none"
	if e.ResponseStatus != nil {
		out.MyResponse = graphResponse(e.ResponseStatus.Response)
	}
	if e.IsOrganizer {
		out.MyResponse = "organizer"
	}
	for _, a := range e.Attendees {
		if a.Type == "resource" {
			continue // a room or equipment, not a person
		}
		r := "none"
		if a.Status != nil {
			r = graphResponse(a.Status.Response)
			if r == "organizer" {
				r = "accepted"
			}
		}
		out.Attendees = append(out.Attendees, packet.Attendee{Name: a.EmailAddress.Name, Address: a.EmailAddress.Address, Response: r, Optional: a.Type == "optional"})
	}
	out.ShowAs = map[string]string{
		"free": "free", "tentative": "tentative", "busy": "busy", "oof": "outOfOffice", "workingElsewhere": "workingElsewhere",
	}[e.ShowAs]
	if out.ShowAs == "" {
		out.ShowAs = "busy" // unknown
	}
	return out, true, nil
}

func graphResponse(s string) string {
	switch s {
	case "organizer":
		return "organizer"
	case "accepted":
		return "accepted"
	case "tentativelyAccepted":
		return "tentative"
	case "declined":
		return "declined"
	}
	return "none" // none, notResponded
}
