package nodes

import (
	"context"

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

// CalendarCreateEvent is flowdsl/calendar-create-event: EventRequested →
// EventCreated. Sends no invitations.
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
	req, err := decode[packet.EventRequested](in, "EventRequested")
	if err != nil {
		return node.NodeOutput{}, err
	}
	if err := required("EventRequested", map[string]string{"title": req.Title, "idempotencyKey": req.IdempotencyKey}); err != nil {
		return node.NodeOutput{}, err
	}
	if !req.End.After(req.Start) {
		return node.NodeOutput{}, node.NewNodeError(node.ErrCodeValidation, "input EventRequested: end must be after start", nil)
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
