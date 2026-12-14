package msgraph

import (
	"context"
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

// Graph's dateTimeTimeZone: a wall-clock time without offset, plus a zone.
// The client always sends and asks for UTC (Prefer: outlook.timezone="UTC").
type dateTimeTZ struct {
	DateTime string `json:"dateTime"`
	TimeZone string `json:"timeZone"`
}

const graphTime = "2006-01-02T15:04:05"

const preferUTC = `outlook.timezone="UTC"`

func toGraph(t time.Time) dateTimeTZ {
	return dateTimeTZ{DateTime: t.UTC().Format(graphTime), TimeZone: "UTC"}
}

func fromGraph(d dateTimeTZ) (time.Time, error) {
	s := d.DateTime
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s = s[:i] // Graph sends 7 fractional digits
	}
	loc := time.UTC
	if d.TimeZone != "" && d.TimeZone != "UTC" {
		l, err := time.LoadLocation(d.TimeZone)
		if err != nil {
			return time.Time{}, fmt.Errorf("msgraph: time zone %q: %w", d.TimeZone, err)
		}
		loc = l
	}
	t, err := time.ParseInLocation(graphTime, s, loc)
	if err != nil {
		return time.Time{}, fmt.Errorf("msgraph: time %q: %w", d.DateTime, err)
	}
	return t.UTC(), nil
}

// FreeBusy returns the busy times in the range from getSchedule. Only start,
// end and status are kept: subjects and locations Graph may include are
// dropped here, so they never reach a flow.
func (c *Client) FreeBusy(ctx context.Context, r packet.TimeRange) (packet.BusySlots, error) {
	if !r.End.After(r.Start) {
		return packet.BusySlots{}, errors.New("msgraph: time range end must be after start")
	}
	body := map[string]any{
		"schedules":                []string{c.acct.Address},
		"startTime":                toGraph(r.Start),
		"endTime":                  toGraph(r.End),
		"availabilityViewInterval": 15,
	}
	var resp struct {
		Value []struct {
			ScheduleItems []struct {
				Status string     `json:"status"`
				Start  dateTimeTZ `json:"start"`
				End    dateTimeTZ `json:"end"`
			} `json:"scheduleItems"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"value"`
	}
	if err := c.call(ctx, http.MethodPost, "/me/calendar/getSchedule", nil, body, &resp, preferUTC); err != nil {
		return packet.BusySlots{}, err
	}
	out := packet.BusySlots{Start: r.Start.UTC(), End: r.End.UTC(), Busy: []packet.BusySlot{}}
	for _, s := range resp.Value {
		if s.Error != nil {
			return packet.BusySlots{}, fmt.Errorf("msgraph: getSchedule: %s", s.Error.Message)
		}
		for _, it := range s.ScheduleItems {
			status, ok := map[string]string{
				"busy": "busy", "tentative": "tentative", "oof": "outOfOffice", "workingElsewhere": "workingElsewhere",
			}[it.Status]
			if !ok {
				continue // free, unknown
			}
			start, err := fromGraph(it.Start)
			if err != nil {
				return packet.BusySlots{}, err
			}
			end, err := fromGraph(it.End)
			if err != nil {
				return packet.BusySlots{}, err
			}
			out.Busy = append(out.Busy, packet.BusySlot{Start: start, End: end, Status: status})
		}
	}
	return out, nil
}

type event struct {
	ID        string     `json:"id"`
	Start     dateTimeTZ `json:"start"`
	End       dateTimeTZ `json:"end"`
	IsAllDay  bool       `json:"isAllDay"`
	WebLink   string     `json:"webLink"`
	Attendees []struct {
		EmailAddress struct {
			Address string `json:"address"`
		} `json:"emailAddress"`
	} `json:"attendees"`
	ResponseStatus *struct {
		Response string    `json:"response"`
		Time     time.Time `json:"time"`
	} `json:"responseStatus"`
}

// created reports the event. An all-day event's days are the ones asked
// for: Graph answers with them shifted into the Prefer time zone.
func (e *event) created(when calendar.Times) (packet.EventCreated, error) {
	out := packet.EventCreated{EventID: e.ID, WebLink: e.WebLink}
	for _, a := range e.Attendees {
		if a.EmailAddress.Address != "" {
			out.Invited = append(out.Invited, a.EmailAddress.Address)
		}
	}
	if e.IsAllDay && when.AllDay {
		out.Start, out.End, out.AllDay = when.Start.UTC(), when.End.UTC(), true
		return out, nil
	}
	start, err := fromGraph(e.Start)
	if err != nil {
		return packet.EventCreated{}, err
	}
	end, err := fromGraph(e.End)
	if err != nil {
		return packet.EventCreated{}, err
	}
	out.Start, out.End, out.AllDay = start, end, e.IsAllDay
	return out, nil
}

// eventTime is an event's start or end for Graph: the wall-clock time in
// the event's own zone (the IANA name; Graph takes IANA names as well as
// Windows ones), or UTC when the flow named no zone. Either way it is the
// same instant.
func eventTime(t time.Time, when calendar.Times) dateTimeTZ {
	if when.Zone == "" {
		return toGraph(t)
	}
	return dateTimeTZ{DateTime: t.In(when.Start.Location()).Format(graphTime), TimeZone: when.Zone}
}

// CreateEvent adds an approved event to the owner's calendar (the default
// one when calendarID is empty) and invites the attendees: Outlook emails
// each of them an invitation from the owner when the event is created.
//
// It refuses a packet without an approval before calling Graph. The event
// carries the idempotency key (an extended property, and transactionId);
// a retry finds the first try's event by it and returns that, so nobody is
// invited twice. A groupKey is stamped as a second extended property
// (GroupProperty), for FindEvents.
func (c *Client) CreateEvent(ctx context.Context, calendarID string, req packet.EventApproved) (packet.EventCreated, error) {
	if !approved(req.Approval) {
		return packet.EventCreated{}, connect.ErrNotApproved
	}
	if req.IdempotencyKey == "" {
		return packet.EventCreated{}, errors.New("msgraph: idempotencyKey is required")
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
	base := "/me/events"
	if calendarID != "" {
		base = "/me/calendars/" + url.PathEscape(calendarID) + "/events"
	}
	var found struct {
		Value []event `json:"value"`
	}
	q := url.Values{
		"$filter": {fmt.Sprintf("singleValueExtendedProperties/Any(ep: ep/id eq %s and ep/value eq %s)", odataString(IdempotencyProperty), odataString(req.IdempotencyKey))},
		"$select": {"id,start,end,isAllDay,webLink,attendees"},
		"$top":    {"1"},
	}
	if err := c.call(ctx, http.MethodGet, base, q, nil, &found, preferUTC); err != nil {
		return packet.EventCreated{}, err
	}
	if len(found.Value) > 0 {
		return found.Value[0].created(when)
	}
	body := map[string]any{
		"subject":                       strings.TrimSpace(req.Title),
		"body":                          itemBody{ContentType: "Text", Content: req.Notes},
		"transactionId":                 req.IdempotencyKey,
		"singleValueExtendedProperties": eventStamps(req.IdempotencyKey, req.GroupKey),
	}
	if when.AllDay {
		body["isAllDay"] = true
		body["start"] = dateTimeTZ{DateTime: when.StartDate + "T00:00:00", TimeZone: when.Zone}
		body["end"] = dateTimeTZ{DateTime: when.EndDate + "T00:00:00", TimeZone: when.Zone}
	} else {
		body["start"], body["end"] = eventTime(when.Start, when), eventTime(when.End, when)
	}
	if req.Location != "" {
		body["location"] = map[string]string{"displayName": req.Location}
	}
	if len(guests) > 0 {
		list := make([]map[string]any, 0, len(guests))
		for _, g := range guests {
			list = append(list, map[string]any{"type": "required", "emailAddress": map[string]string{"address": g.Address, "name": g.Name}})
		}
		body["attendees"] = list
	}
	var e event
	if err := c.call(ctx, http.MethodPost, base, nil, body, &e, preferUTC); err != nil {
		return packet.EventCreated{}, err
	}
	return e.created(when)
}

// eventStamps are the private properties a new event carries: its
// idempotency key, and its group key when the flow gave one.
func eventStamps(key, group string) []extendedProperty {
	s := stamp(key)
	if group != "" {
		s = append(s, extendedProperty{ID: GroupProperty, Value: group})
	}
	return s
}

// Respond answers an invitation in the owner's name. It refuses without an
// approval, and sends nothing when the owner's answer is already the one
// asked for (a retry, or answered in Outlook meanwhile).
func (c *Client) Respond(ctx context.Context, req packet.EventResponseApproved) (packet.EventResponded, error) {
	if !approved(req.Approval) {
		return packet.EventResponded{}, connect.ErrNotApproved
	}
	// packet response → Graph action, and the responseStatus it leaves behind
	answers := map[string]struct{ action, status string }{
		"accept":    {"accept", "accepted"},
		"tentative": {"tentativelyAccept", "tentativelyAccepted"},
		"decline":   {"decline", "declined"},
	}
	ans, ok := answers[req.Response]
	if !ok {
		return packet.EventResponded{}, fmt.Errorf("msgraph: unknown response %q", req.Response)
	}
	action, status := ans.action, ans.status
	path := "/me/events/" + url.PathEscape(req.EventID)
	var e event
	if err := c.call(ctx, http.MethodGet, path, url.Values{"$select": {"responseStatus"}}, nil, &e); err != nil {
		return packet.EventResponded{}, err
	}
	if e.ResponseStatus != nil && e.ResponseStatus.Response == status {
		return packet.EventResponded{EventID: req.EventID, Response: req.Response, SentAt: e.ResponseStatus.Time.UTC()}, nil
	}
	body := map[string]any{"comment": req.Comment, "sendResponse": true}
	if req.Response != "accept" && req.ProposedStart != nil && req.ProposedEnd != nil {
		body["proposedNewTime"] = map[string]any{"start": toGraph(*req.ProposedStart), "end": toGraph(*req.ProposedEnd)}
	}
	if err := c.call(ctx, http.MethodPost, path+"/"+action, nil, body, nil); err != nil {
		return packet.EventResponded{}, err
	}
	return packet.EventResponded{EventID: req.EventID, Response: req.Response, SentAt: c.now().UTC()}, nil
}
