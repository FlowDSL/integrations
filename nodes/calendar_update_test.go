package nodes

import (
	"context"
	"testing"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/component"
	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/calendar"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// What fakeBox's EventUpdater methods were last asked.
var changed struct {
	calID   string
	keys    []string
	update  packet.EventUpdateApproved
	finds   int
	updates int
}

func (b *fakeBox) FindEvents(_ context.Context, calID string, keys []string) ([]packet.FoundEvent, error) {
	changed.calID, changed.keys, changed.finds = calID, keys, changed.finds+1
	return []packet.FoundEvent{
		{EventID: "e2", EventKey: "trv_bbbbbbbb", GroupKey: keys[0], Title: "Later", Start: now.Add(2 * time.Hour), End: now.Add(3 * time.Hour), ShowAs: "busy"},
		{EventID: "e1", EventKey: "trv_aaaaaaaa", GroupKey: keys[0], Title: "Sooner", Start: now, End: now.Add(time.Hour), ShowAs: "busy"},
	}, b.err
}

func (b *fakeBox) UpdateEvent(_ context.Context, calID string, r packet.EventUpdateApproved) (packet.EventUpdated, error) {
	changed.calID, changed.update, changed.updates = calID, r, changed.updates+1
	if b.err != nil {
		return packet.EventUpdated{}, b.err
	}
	return packet.EventUpdated{EventID: "e1", Updated: true, Start: &r.Start, End: &r.End}, nil
}

func TestFindEventsChecksKeysAndSorts(t *testing.T) {
	_, hs := setup(t)
	changed.finds = 0
	h := initH(t, hs["flowdsl/calendar-find-events"], node.Settings{"calendarId": "work"})
	for _, keys := range [][]string{nil, {"short"}} {
		if _, err := h.Handle(ctx, node.NewMockInput("EventGroupsRequested", asMap(t, packet.EventGroupsRequested{GroupKeys: keys}))); code(err) != node.ErrCodeValidation {
			t.Errorf("%v: %v", keys, err)
		}
	}
	if changed.finds != 0 {
		t.Fatal("bad keys reached the calendar")
	}
	out, err := h.Handle(ctx, node.NewMockInput("EventGroupsRequested", asMap(t, packet.EventGroupsRequested{GroupKeys: []string{"trp_12345678", "trp_12345678"}})))
	if err != nil {
		t.Fatal(err)
	}
	if changed.calID != "work" || len(changed.keys) != 1 {
		t.Errorf("asked %q %v", changed.calID, changed.keys)
	}
	list, _ := out.Packet("EventsFound").GetSlice("events")
	if len(list) != 2 || list[0].(map[string]any)["eventId"] != "e1" {
		t.Errorf("events %v", list)
	}
}

func TestUpdateEventNeedsApprovalAndAValidChange(t *testing.T) {
	_, hs := setup(t)
	changed.updates = 0
	h := initH(t, hs["flowdsl/calendar-update-event"], nil)
	ok := packet.Approval{By: "owner", At: now}
	good := packet.EventUpdateApproved{EventKey: "trv_aaaaaaaa", Title: "Flight", Start: now, End: now.Add(time.Hour), TimeZone: "Europe/Warsaw", Approval: ok, IdempotencyKey: "trv_aaaaaaaa:update:1"}
	with := func(f func(*packet.EventUpdateApproved)) packet.EventUpdateApproved { r := good; f(&r); return r }
	cases := []struct {
		name string
		ev   packet.EventUpdateApproved
		want node.ErrorCode
	}{
		{"no approval", with(func(r *packet.EventUpdateApproved) { r.Approval = packet.Approval{} }), node.ErrCodePermanent},
		{"no eventKey", with(func(r *packet.EventUpdateApproved) { r.EventKey = "" }), node.ErrCodeValidation},
		{"short eventKey", with(func(r *packet.EventUpdateApproved) { r.EventKey = "k1" }), node.ErrCodeValidation},
		{"no title", with(func(r *packet.EventUpdateApproved) { r.Title = " " }), node.ErrCodeValidation},
		{"end before start", with(func(r *packet.EventUpdateApproved) { r.End = r.Start }), node.ErrCodeValidation},
		{"all day not at midnight", with(func(r *packet.EventUpdateApproved) { r.AllDay = true }), node.ErrCodeValidation},
		{"showAs", with(func(r *packet.EventUpdateApproved) { r.ShowAs = "oof" }), node.ErrCodeValidation},
	}
	for _, c := range cases {
		if _, err := h.Handle(ctx, node.NewMockInput("EventUpdateApproved", asMap(t, c.ev))); code(err) != c.want {
			t.Errorf("%s: %v, want %s", c.name, err, c.want)
		}
	}
	if changed.updates != 0 {
		t.Fatalf("a refused change reached the calendar %d times", changed.updates)
	}
	out, err := h.Handle(ctx, node.NewMockInput("EventUpdateApproved", asMap(t, good)))
	if err != nil || changed.updates != 1 || out.Packet("EventUpdated").GetStringOr("eventId", "") != "e1" {
		t.Fatalf("update: %v %v", out.Packets(), err)
	}
	// Guests: refused as a validation error, nothing to retry.
	box.err = calendar.ErrHasGuests
	if _, err := h.Handle(ctx, node.NewMockInput("EventUpdateApproved", asMap(t, good))); code(err) != node.ErrCodeValidation {
		t.Errorf("guests: %v", err)
	}
	box.err = nil
	// The proposal's extra fields are not part of the approved change.
	m := asMap(t, good)
	m["attendees"] = []any{}
	if _, err := h.Handle(ctx, node.NewMockInput("EventUpdateApproved", m)); code(err) != node.ErrCodeValidation {
		t.Errorf("unknown field: %v", err)
	}
}

func TestCreateEventChecksTheGroupKey(t *testing.T) {
	_, hs := setup(t)
	h := initH(t, hs["flowdsl/calendar-create-event"], nil)
	ev := packet.EventApproved{Title: "Flight", Start: now, End: now.Add(time.Hour), GroupKey: "trp_1", Approval: packet.Approval{By: "owner", At: now}, IdempotencyKey: "trv_aaaaaaaa"}
	if _, err := h.Handle(ctx, node.NewMockInput("EventApproved", asMap(t, ev))); code(err) != node.ErrCodeValidation || box.creates != 0 {
		t.Fatalf("short group key: %v", err)
	}
	ev.GroupKey = "trp_12345678"
	if _, err := h.Handle(ctx, node.NewMockInput("EventApproved", asMap(t, ev))); err != nil || box.event.GroupKey != ev.GroupKey {
		t.Fatalf("group key not passed on: %v %+v", err, box.event)
	}
}

func TestFindAndUpdateOnAProviderWithoutThem(t *testing.T) {
	hs := New(Deps{Credentials: &otherCreds{}})
	start := now
	inputs := map[string]map[string]any{
		"flowdsl/calendar-find-events":  asMap(t, packet.EventGroupsRequested{GroupKeys: []string{"trp_12345678"}}),
		"flowdsl/calendar-update-event": asMap(t, packet.EventUpdateApproved{EventKey: "trv_aaaaaaaa", Title: "x", Start: start, End: start.Add(time.Hour), Approval: packet.Approval{By: "o", At: now}, IdempotencyKey: "trv_aaaaaaaa:u"}),
	}
	ports := map[string]string{"flowdsl/calendar-find-events": "EventGroupsRequested", "flowdsl/calendar-update-event": "EventUpdateApproved"}
	for id, in := range inputs {
		h := hs[id]
		if err := h.Init(node.Settings{"account": "p"}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Handle(ctx, node.NewMockInput(ports[id], in)); code(err) != node.ErrCodeValidation {
			t.Errorf("%s without EventUpdater: %v", id, err)
		}
	}
}

func TestFindAndUpdateNeedWriteAndActAsThePerson(t *testing.T) {
	for _, id := range []string{"flowdsl/calendar-find-events", "flowdsl/calendar-update-event"} {
		if connect.NodeNeeds[id] != (connect.Need{Kind: connect.KindCalendar, Capability: connect.CapWrite}) {
			t.Errorf("%s needs %+v", id, connect.NodeNeeds[id])
		}
	}
	idx, err := component.NewIndex(Set())
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := idx.Node("flowdsl/calendar-update-event"); n.Effect != component.EffectActsAsPerson || n.DryRunVerb != "update_event" || n.Change != "event_updated" {
		t.Errorf("update-event %+v", n)
	}
	if n, _ := idx.Node("flowdsl/calendar-find-events"); n.Effect != component.EffectNone {
		t.Errorf("find-events effect %q", n.Effect)
	}
}
