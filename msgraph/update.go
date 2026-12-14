package msgraph

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/flowdsl/integrations/calendar"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

var _ calendar.EventUpdater = (*Client)(nil)

// Fields asked for when finding a flow's events. Never body (the
// description): FoundEvent doesn't carry it.
const foundSelect = "id,subject,start,end,isAllDay,location,showAs,attendees,webLink,originalStartTimeZone,isCancelled"

type foundEvent struct {
	ID                    string     `json:"id"`
	Subject               string     `json:"subject"`
	Start                 dateTimeTZ `json:"start"`
	End                   dateTimeTZ `json:"end"`
	IsAllDay              bool       `json:"isAllDay"`
	OriginalStartTimeZone string     `json:"originalStartTimeZone"`
	ShowAs                string     `json:"showAs"`
	WebLink               string     `json:"webLink"`
	IsCancelled           bool       `json:"isCancelled"`
	Location              *struct {
		DisplayName string `json:"displayName"`
	} `json:"location"`
	Attendees []struct {
		EmailAddress emailAddress `json:"emailAddress"`
	} `json:"attendees"`
	Props []extendedProperty `json:"singleValueExtendedProperties"`
}

func (e *foundEvent) prop(id string) string {
	for _, p := range e.Props {
		if p.ID == id {
			return p.Value
		}
	}
	return ""
}

func (c *Client) guests(e *foundEvent) bool {
	addrs := make([]string, 0, len(e.Attendees))
	for _, a := range e.Attendees {
		addrs = append(addrs, a.EmailAddress.Address)
	}
	return calendar.HasGuests(addrs, c.acct.Address)
}

// eventsBase is the events collection of a calendar: the default one when
// calendarID is empty (as CreateEvent).
func eventsBase(calendarID string) string {
	if calendarID == "" {
		return "/me/events"
	}
	return "/me/calendars/" + url.PathEscape(calendarID) + "/events"
}

// stampFilter matches events whose extended property id has the value v.
func stampFilter(id, v string) string {
	return fmt.Sprintf("singleValueExtendedProperties/Any(ep: ep/id eq %s and ep/value eq %s)", odataString(id), odataString(v))
}

// FindEvents returns the events of the calendar (the default one when
// calendarID is empty) stamped with one of the group keys, earliest first,
// at most calendar.MaxPerGroup per key. Only events carrying GroupProperty
// are asked for, and each answer is checked for it again: events no flow
// made are never read. An event without an idempotency stamp can't be
// changed by UpdateEvent and is left out. Graph doesn't return deleted
// events; one marked cancelled is reported as removed.
func (c *Client) FindEvents(ctx context.Context, calendarID string, groupKeys []string) ([]packet.FoundEvent, error) {
	keys, err := calendar.GroupKeys(groupKeys)
	if err != nil {
		return nil, err
	}
	base := eventsBase(calendarID)
	var out []packet.FoundEvent
	for _, k := range keys {
		q := url.Values{
			"$filter": {stampFilter(GroupProperty, k)},
			"$expand": {fmt.Sprintf("singleValueExtendedProperties($filter=id eq %s or id eq %s)", odataString(IdempotencyProperty), odataString(GroupProperty))},
			"$select": {foundSelect},
			"$top":    {strconv.Itoa(calendar.MaxPerGroup)},
		}
		var p struct {
			Value []foundEvent `json:"value"`
		}
		if err := c.call(ctx, http.MethodGet, base, q, nil, &p, preferUTC); err != nil {
			return nil, err
		}
		var group []packet.FoundEvent
		for i := range p.Value {
			e := &p.Value[i]
			key := e.prop(IdempotencyProperty)
			if e.prop(GroupProperty) != k || key == "" {
				continue
			}
			f, err := c.found(e, k, key)
			if err != nil {
				return nil, err
			}
			group = append(group, f)
		}
		out = append(out, calendar.Earliest(group)...)
	}
	return calendar.Found(out), nil
}

func (c *Client) found(e *foundEvent, group, key string) (packet.FoundEvent, error) {
	out := packet.FoundEvent{
		EventID: e.ID, EventKey: key, GroupKey: group, Title: e.Subject,
		WebLink: e.WebLink, HasGuests: c.guests(e), Removed: e.IsCancelled,
	}
	if e.Location != nil {
		out.Location = e.Location.DisplayName
	}
	out.ShowAs = map[string]string{
		"free": "free", "tentative": "tentative", "busy": "busy", "oof": "outOfOffice", "workingElsewhere": "workingElsewhere",
	}[e.ShowAs]
	if out.ShowAs == "" {
		out.ShowAs = "busy" // unknown
	}
	// The zone the event was made in, when it is an IANA name (CreateEvent
	// sends IANA names; Outlook's own events may carry Windows names).
	loc := time.UTC
	if z := e.OriginalStartTimeZone; z != "" && z != "Local" {
		if l, err := time.LoadLocation(z); err == nil {
			loc, out.TimeZone = l, z
		}
	}
	start, err := fromGraph(e.Start)
	if err != nil {
		return packet.FoundEvent{}, err
	}
	end, err := fromGraph(e.End)
	if err != nil {
		return packet.FoundEvent{}, err
	}
	if !e.IsAllDay {
		out.Start, out.End = start, end
		return out, nil
	}
	// Graph sends an all-day event's days as instants in the Prefer zone:
	// name the days nearest to them in the event's own zone (as ListEvents).
	var days packet.CalendarEvent
	if err := calendar.AllDayTimes(&days, calendar.NearestDay(start, loc), calendar.NearestDay(end, loc), loc); err != nil {
		return packet.FoundEvent{}, err
	}
	out.Start, out.End, out.AllDay = days.Start, days.End, true
	return out, nil
}

// UpdateEvent changes the event whose idempotency stamp is req.EventKey on
// the calendar (the default one when calendarID is empty): subject, body,
// start, end, all-day, location and showAs. It refuses without an approval
// before calling Graph, refuses an event with guests (calendar.ErrHasGuests)
// and never sends attendees. No event with the stamp: Updated false, nothing
// written. The same change twice leaves the same event.
func (c *Client) UpdateEvent(ctx context.Context, calendarID string, req packet.EventUpdateApproved) (packet.EventUpdated, error) {
	if !approved(req.Approval) {
		return packet.EventUpdated{}, connect.ErrNotApproved
	}
	u, err := calendar.CheckUpdate(req)
	if err != nil {
		return packet.EventUpdated{}, err
	}
	base := eventsBase(calendarID)
	var p struct {
		Value []foundEvent `json:"value"`
	}
	q := url.Values{
		"$filter": {stampFilter(IdempotencyProperty, req.EventKey)},
		"$select": {"id,isAllDay,start,end,webLink,attendees,isCancelled"},
		"$top":    {"1"},
	}
	if err := c.call(ctx, http.MethodGet, base, q, nil, &p, preferUTC); err != nil {
		return packet.EventUpdated{}, err
	}
	if len(p.Value) == 0 || p.Value[0].IsCancelled {
		return packet.EventUpdated{Updated: false}, nil
	}
	found := &p.Value[0]
	if c.guests(found) {
		return packet.EventUpdated{}, calendar.ErrHasGuests
	}
	body := map[string]any{
		"subject":  u.Title,
		"body":     itemBody{ContentType: "Text", Content: u.Notes},
		"location": map[string]string{"displayName": u.Location},
		"showAs":   u.ShowAs, // busy or free: Graph's own words
		"isAllDay": u.AllDay,
	}
	if u.AllDay {
		body["start"] = dateTimeTZ{DateTime: u.StartDate + "T00:00:00", TimeZone: u.Zone}
		body["end"] = dateTimeTZ{DateTime: u.EndDate + "T00:00:00", TimeZone: u.Zone}
	} else {
		body["start"], body["end"] = eventTime(u.Start, u.Times), eventTime(u.End, u.Times)
	}
	var e event
	if err := c.call(ctx, http.MethodPatch, base+"/"+url.PathEscape(found.ID), nil, body, &e, preferUTC); err != nil {
		return packet.EventUpdated{}, err
	}
	if e.ID == "" {
		e.ID = found.ID
	}
	done, err := e.created(u.Times)
	if err != nil {
		return packet.EventUpdated{}, err
	}
	return packet.EventUpdated{EventID: done.EventID, Updated: true, Start: &done.Start, End: &done.End, AllDay: done.AllDay, WebLink: done.WebLink}, nil
}
