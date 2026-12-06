package msgraph

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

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
	ID             string     `json:"id"`
	Start          dateTimeTZ `json:"start"`
	End            dateTimeTZ `json:"end"`
	WebLink        string     `json:"webLink"`
	ResponseStatus *struct {
		Response string    `json:"response"`
		Time     time.Time `json:"time"`
	} `json:"responseStatus"`
}

func (e *event) created() (packet.EventCreated, error) {
	start, err := fromGraph(e.Start)
	if err != nil {
		return packet.EventCreated{}, err
	}
	end, err := fromGraph(e.End)
	if err != nil {
		return packet.EventCreated{}, err
	}
	return packet.EventCreated{EventID: e.ID, Start: start, End: end, WebLink: e.WebLink}, nil
}

// CreateEvent adds an event to the owner's calendar (the default one when
// calendarID is empty). It sends no invitations: Graph emails everyone in an
// event's attendees, so attendees are written into the event's notes
// instead. A retry with the same idempotency key returns the first event.
func (c *Client) CreateEvent(ctx context.Context, calendarID string, req packet.EventRequested) (packet.EventCreated, error) {
	if req.IdempotencyKey == "" {
		return packet.EventCreated{}, errors.New("msgraph: idempotencyKey is required")
	}
	if !req.End.After(req.Start) {
		return packet.EventCreated{}, errors.New("msgraph: event end must be after start")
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
		"$select": {"id,start,end,webLink"},
		"$top":    {"1"},
	}
	if err := c.call(ctx, http.MethodGet, "/me/events", q, nil, &found, preferUTC); err != nil {
		return packet.EventCreated{}, err
	}
	if len(found.Value) > 0 {
		return found.Value[0].created()
	}
	notes := req.Notes
	if len(req.Attendees) > 0 {
		var b strings.Builder
		b.WriteString(notes)
		if notes != "" {
			b.WriteString("\n\n")
		}
		b.WriteString("Attendees (not invited):")
		for _, a := range req.Attendees {
			b.WriteString("\n- ")
			if a.Name != "" {
				b.WriteString(a.Name + " <" + a.Address + ">")
			} else {
				b.WriteString(a.Address)
			}
		}
		notes = b.String()
	}
	body := map[string]any{
		"subject":                       req.Title,
		"start":                         toGraph(req.Start),
		"end":                           toGraph(req.End),
		"body":                          itemBody{ContentType: "Text", Content: notes},
		"transactionId":                 req.IdempotencyKey,
		"singleValueExtendedProperties": stamp(req.IdempotencyKey),
	}
	if req.Location != "" {
		body["location"] = map[string]string{"displayName": req.Location}
	}
	var e event
	if err := c.call(ctx, http.MethodPost, base, nil, body, &e, preferUTC); err != nil {
		return packet.EventCreated{}, err
	}
	return e.created()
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
