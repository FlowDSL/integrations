package nodes

import (
	"context"
	"errors"
	"strings"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/calendar"
	"github.com/flowdsl/integrations/packet"
)

func openCalendar(ctx context.Context, d Deps, profileID string) (calendar.Calendar, error) {
	a, err := resolve(ctx, d, profileID)
	if err != nil {
		return nil, err
	}
	c, err := calendar.Open(ctx, a)
	if err != nil {
		return nil, classify(ctx, d, profileID, err)
	}
	return c, nil
}

// CalendarFreeBusy is flowdsl/calendar-freebusy: TimeRange → BusySlots.
type CalendarFreeBusy struct {
	deps    Deps
	account string
}

func (*CalendarFreeBusy) NodeID() string      { return "flowdsl/calendar-freebusy" }
func (*CalendarFreeBusy) OperationID() string { return "calendar_freebusy" }

func (h *CalendarFreeBusy) Init(s node.Settings) (err error) {
	h.account, err = account(s)
	return err
}

func (h *CalendarFreeBusy) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	r, err := decode[packet.TimeRange](in, "TimeRange")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if !r.End.After(r.Start) {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input TimeRange: end must be after start", nil)
	}
	c, err := openCalendar(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	busy, err := c.FreeBusy(ctx, r)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("BusySlots", busy)
}

// CalendarCreateEvent is flowdsl/calendar-create-event: EventApproved →
// EventCreated. It refuses without the owner's approval, and invites the
// attendees.
type CalendarCreateEvent struct {
	deps       Deps
	account    string
	calendarID string
}

func (*CalendarCreateEvent) NodeID() string      { return "flowdsl/calendar-create-event" }
func (*CalendarCreateEvent) OperationID() string { return "calendar_create_event" }

func (h *CalendarCreateEvent) Init(s node.Settings) (err error) {
	h.calendarID = s.GetStringOr("calendarId", "")
	h.account, err = account(s)
	return err
}

func (h *CalendarCreateEvent) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.EventApproved](in, "EventApproved")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if err := approvedBy("EventApproved", req.Approval); err != nil {
		return node.NodeOutput{}, err
	}
	if err := required("EventApproved", map[string]string{"title": strings.TrimSpace(req.Title), "idempotencyKey": req.IdempotencyKey}); err != nil {
		return node.NodeOutput{}, err
	}
	if _, err := calendar.TimesOf(req.Start, req.End, req.TimeZone, req.AllDay); err != nil {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input EventApproved: "+reason(err), err)
	}
	if req.GroupKey != "" {
		if err := calendar.CheckKey("groupKey", req.GroupKey); err != nil {
			return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input EventApproved: "+reason(err), err)
		}
	}
	if _, err := calendar.Guests(req.Attendees, ""); err != nil {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input EventApproved: "+reason(err), err)
	}
	c, err := openCalendar(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	ev, err := c.CreateEvent(ctx, h.calendarID, req)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("EventCreated", ev)
}

func reason(err error) string {
	var ie *calendar.InvalidError
	if errors.As(err, &ie) {
		return ie.Reason
	}
	return err.Error()
}

// CalendarRespond is flowdsl/calendar-respond: EventResponseApproved →
// EventResponded. Refuses without the owner's approval.
type CalendarRespond struct {
	deps    Deps
	account string
}

func (*CalendarRespond) NodeID() string      { return "flowdsl/calendar-respond" }
func (*CalendarRespond) OperationID() string { return "calendar_respond" }

func (h *CalendarRespond) Init(s node.Settings) (err error) {
	h.account, err = account(s)
	return err
}

func (h *CalendarRespond) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.EventResponseApproved](in, "EventResponseApproved")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if err := approvedBy("EventResponseApproved", req.Approval); err != nil {
		return node.NodeOutput{}, err
	}
	if err := required("EventResponseApproved", map[string]string{"eventId": req.EventID, "response": req.Response, "idempotencyKey": req.IdempotencyKey}); err != nil {
		return node.NodeOutput{}, err
	}
	c, err := openCalendar(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	res, err := c.Respond(ctx, req)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("EventResponded", res)
}

// CalendarListEvents is flowdsl/calendar-list-events: TimeRange →
// CalendarEvents. It reads the owner's own calendars only, never changes
// them, and returns private events as times only. Event text (titles,
// places, guests, descriptions) is written by other people: the host
// screens it before a model sees it.
type CalendarListEvents struct {
	deps    Deps
	account string
	opt     calendar.ListOptions
}

func (*CalendarListEvents) NodeID() string      { return "flowdsl/calendar-list-events" }
func (*CalendarListEvents) OperationID() string { return "calendar_list_events" }

func (h *CalendarListEvents) Init(s node.Settings) (err error) {
	if h.account, err = account(s); err != nil {
		return err
	}
	h.opt = calendar.ListOptions{}
	if s.Has("calendars") {
		ids, ok := s.GetStringSlice("calendars")
		if !ok {
			return node.NewNodeError(node.ErrCodeValidation, `setting "calendars" must be a list of calendar ids`, nil)
		}
		h.opt.Calendars = ids
		if _, err := h.opt.CalendarIDs(); err != nil {
			return node.NewNodeError(node.ErrCodeValidation, "setting \"calendars\": "+reason(err), err)
		}
	}
	h.opt.AllOwned = boolSetting(s, "allOwnedCalendars", false)
	h.opt.IncludeDescription = boolSetting(s, "includeDescription", false)
	if h.opt.MaxDescription, err = intSetting(s, "maxDescriptionChars", 2000, 0, calendar.MaxDescriptionCap); err != nil {
		return err
	}
	h.opt.MaxEvents, err = intSetting(s, "maxEvents", 250, 1, calendar.MaxEventsCap)
	return err
}

func (h *CalendarListEvents) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	r, err := decode[packet.TimeRange](in, "TimeRange")
	if err != nil {
		return node.NodeOutput{}, err
	}
	o := h.opt
	if err := o.Range(r.Start, r.End, r.TimeZone); err != nil {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input TimeRange: "+reason(err), err)
	}
	c, err := openCalendar(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	l, ok := c.(calendar.EventLister)
	if !ok {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodePermanent, "this calendar provider can't list events", nil)
	}
	evs, err := l.ListEvents(ctx, o)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("CalendarEvents", evs)
}

// updater opens the calendar as a calendar.EventUpdater. A provider
// without it can't find or change a flow's events: the flow asks for
// something this calendar doesn't do, so retrying can't help.
func updater(ctx context.Context, d Deps, profileID string) (calendar.EventUpdater, error) {
	c, err := openCalendar(ctx, d, profileID)
	if err != nil {
		return nil, err
	}
	u, ok := c.(calendar.EventUpdater)
	if !ok {
		return nil, node.NewNodeError(node.ErrCodeValidation, "this calendar provider can't find or change the events a flow made", nil)
	}
	return u, nil
}

// CalendarFindEvents is flowdsl/calendar-find-events: EventGroupsRequested
// → EventsFound. It finds the events a flow made with these group keys
// (EventApproved.groupKey), earliest first, so the flow can change them
// instead of adding them twice. Events without a group stamp are never
// read; descriptions and guests' addresses are never returned.
type CalendarFindEvents struct {
	deps       Deps
	account    string
	calendarID string
}

func (*CalendarFindEvents) NodeID() string      { return "flowdsl/calendar-find-events" }
func (*CalendarFindEvents) OperationID() string { return "calendar_find_events" }

func (h *CalendarFindEvents) Init(s node.Settings) (err error) {
	h.calendarID = s.GetStringOr("calendarId", "")
	h.account, err = account(s)
	return err
}

func (h *CalendarFindEvents) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.EventGroupsRequested](in, "EventGroupsRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	keys, err := calendar.GroupKeys(req.GroupKeys)
	if err != nil {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input EventGroupsRequested: "+reason(err), err)
	}
	u, err := updater(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	evs, err := u.FindEvents(ctx, h.calendarID, keys)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("EventsFound", packet.EventsFound{Events: calendar.Found(evs)})
}

// CalendarUpdateEvent is flowdsl/calendar-update-event: EventUpdateApproved
// → EventUpdated. It changes an event a flow made (found by its idempotency
// stamp), only with the owner's approval. It never deletes, never touches
// guests, and refuses an event that has any.
type CalendarUpdateEvent struct {
	deps       Deps
	account    string
	calendarID string
}

func (*CalendarUpdateEvent) NodeID() string      { return "flowdsl/calendar-update-event" }
func (*CalendarUpdateEvent) OperationID() string { return "calendar_update_event" }

func (h *CalendarUpdateEvent) Init(s node.Settings) (err error) {
	h.calendarID = s.GetStringOr("calendarId", "")
	h.account, err = account(s)
	return err
}

func (h *CalendarUpdateEvent) Handle(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
	req, err := decode[packet.EventUpdateApproved](in, "EventUpdateApproved")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if err := approvedBy("EventUpdateApproved", req.Approval); err != nil {
		return node.NodeOutput{}, err
	}
	if err := required("EventUpdateApproved", map[string]string{"eventKey": req.EventKey, "title": strings.TrimSpace(req.Title), "idempotencyKey": req.IdempotencyKey}); err != nil {
		return node.NodeOutput{}, err
	}
	if _, err := calendar.CheckUpdate(req); err != nil {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input EventUpdateApproved: "+reason(err), err)
	}
	u, err := updater(ctx, h.deps, h.account)
	if err != nil {
		return node.NodeOutput{}, err
	}
	res, err := u.UpdateEvent(ctx, h.calendarID, req)
	if err != nil {
		return node.NodeOutput{}, classify(ctx, h.deps, h.account, err)
	}
	return emit("EventUpdated", res)
}
