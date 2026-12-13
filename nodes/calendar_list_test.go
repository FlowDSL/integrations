package nodes

import (
	"context"
	"testing"
	"time"

	"github.com/flowdsl/flowdsl-go/pkg/node"
	"github.com/flowdsl/integrations/calendar"
	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/packet"
)

// What fakeBox.ListEvents was last asked.
var listed struct {
	o     calendar.ListOptions
	calls int
}

func (b *fakeBox) ListEvents(_ context.Context, o calendar.ListOptions) (packet.CalendarEvents, error) {
	listed.o, listed.calls = o, listed.calls+1
	return o.Result([]string{calendar.Primary}, []packet.CalendarEvent{{EventID: "e1", CalendarID: calendar.Primary, Start: o.Start, End: o.Start.Add(time.Hour), ShowAs: "busy", MyResponse: "accepted"}}), b.err
}

func TestListEventsDefaultsMatchTheManifest(t *testing.T) {
	_, hs := setup(t)
	var def map[string]any
	for _, m := range manifests(t) {
		if m.ID == "flowdsl/calendar-list-events" {
			def = map[string]any{}
			for k, p := range m.SettingsSchema.Properties {
				def[k] = p.Default
			}
		}
	}
	h := initH(t, hs["flowdsl/calendar-list-events"], nil).(*CalendarListEvents)
	if h.opt.IncludeDescription != def["includeDescription"] || h.opt.AllOwned != def["allOwnedCalendars"] ||
		float64(h.opt.MaxDescription) != def["maxDescriptionChars"] || float64(h.opt.MaxEvents) != def["maxEvents"] {
		t.Errorf("defaults %+v, manifest %v", h.opt, def)
	}
	if ids, _ := h.opt.CalendarIDs(); len(ids) != 1 || ids[0] != calendar.Primary {
		t.Errorf("default calendars %v, manifest %v", ids, def["calendars"])
	}
}

func TestListEventsPassesSettingsAndRange(t *testing.T) {
	_, hs := setup(t)
	listed.calls = 0
	h := initH(t, hs["flowdsl/calendar-list-events"], node.Settings{
		"calendars": []any{"primary", "work"}, "includeDescription": true, "maxDescriptionChars": 500, "maxEvents": 20,
	})
	r := asMap(t, packet.TimeRange{Start: now, End: now.Add(24 * time.Hour), TimeZone: "Europe/Warsaw"})
	out, err := h.Handle(ctx, node.NewMockInput("TimeRange", r))
	if err != nil {
		t.Fatal(err)
	}
	o := listed.o
	if len(o.Calendars) != 2 || !o.IncludeDescription || o.MaxDescription != 500 || o.MaxEvents != 20 || o.ZoneName != "Europe/Warsaw" || !o.Start.Equal(now) {
		t.Errorf("options %+v", o)
	}
	p := out.Packet("CalendarEvents")
	if p == nil || p.GetStringOr("timeZone", "") != "Europe/Warsaw" {
		t.Errorf("out %v", out.Packets())
	}
}

func TestListEventsRefusesBadInputBeforeTheProvider(t *testing.T) {
	_, hs := setup(t)
	listed.calls = 0
	h := initH(t, hs["flowdsl/calendar-list-events"], nil)
	for _, r := range []packet.TimeRange{
		{Start: now, End: now},
		{Start: now, End: now.Add(calendar.MaxRange + time.Hour)},
		{Start: now, End: now.Add(time.Hour), TimeZone: "Nowhere/Town"},
	} {
		if _, err := h.Handle(ctx, node.NewMockInput("TimeRange", asMap(t, r))); code(err) != node.ErrCodeValidation {
			t.Errorf("%+v: %v", r, err)
		}
	}
	if listed.calls != 0 {
		t.Errorf("provider called %d times", listed.calls)
	}
	for _, s := range []node.Settings{
		{"account": "p", "calendars": "primary"},
		{"account": "p", "calendars": []any{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"}},
	} {
		if err := hs["flowdsl/calendar-list-events"].Init(s); code(err) != node.ErrCodeValidation {
			t.Errorf("settings %v: %v", s, err)
		}
	}
}

// A calendar provider that can't list events.
type freeBusyOnly struct{ calendar.Calendar }

type otherCreds struct{ fakeCreds }

func (*otherCreds) Account(_ context.Context, id string) (connect.Account, error) {
	return connect.Account{ProfileID: id, Provider: "fake-freebusy-only", AccessToken: "tok"}, nil
}

func init() {
	calendar.Register("fake-freebusy-only", func(context.Context, connect.Account) (calendar.Calendar, error) { return freeBusyOnly{}, nil })
}

func TestListEventsOnAProviderWithoutIt(t *testing.T) {
	h := New(Deps{Credentials: &otherCreds{}})["flowdsl/calendar-list-events"]
	if err := h.Init(node.Settings{"account": "p"}); err != nil {
		t.Fatal(err)
	}
	r := asMap(t, packet.TimeRange{Start: now, End: now.Add(time.Hour)})
	if _, err := h.Handle(ctx, node.NewMockInput("TimeRange", r)); code(err) != node.ErrCodePermanent {
		t.Errorf("no lister: %v", err)
	}
}
