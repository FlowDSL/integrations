package msgraph

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestTeamsListing(t *testing.T) {
	f := newFake(t)
	f.on("GET", "/me/joinedTeams", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if r.URL.Query().Get("$select") != "id,displayName" {
			t.Errorf("select %q", r.URL.RawQuery)
		}
		reply(w, 200, map[string]any{"value": []map[string]any{{"id": "team-1", "displayName": "Support"}}})
	})
	f.on("GET", "/teams/team-1/channels", ok(map[string]any{"value": []map[string]any{
		{"id": "19:general@thread.tacv2", "displayName": "General", "membershipType": "standard"},
		{"id": "19:alerts@thread.tacv2", "displayName": "Alerts", "membershipType": "private"},
	}}))
	f.on("GET", "/me/chats", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if r.URL.Query().Get("page") == "" {
			reply(w, 200, map[string]any{
				"value":           []map[string]any{{"id": "19:g1@thread.v2", "topic": "Ops", "chatType": "group"}, {"id": "19:1on1@unq.gbl.spaces", "chatType": "oneOnOne"}},
				"@odata.nextLink": f.srv.URL + "/v1.0/me/chats?page=2",
			})
			return
		}
		reply(w, 200, map[string]any{"value": []map[string]any{{"id": "19:m1@thread.v2", "chatType": "meeting"}, {"id": "19:g2@thread.v2", "topic": "", "chatType": "group"}}})
	})
	c := client(t, f)
	teams, err := c.JoinedTeams(ctx)
	if err != nil || len(teams) != 1 || teams[0].DisplayName != "Support" {
		t.Fatalf("teams %v %v", teams, err)
	}
	chans, err := c.Channels(ctx, "team-1")
	if err != nil || len(chans) != 2 || chans[1].MembershipType != "private" {
		t.Fatalf("channels %v %v", chans, err)
	}
	chats, err := c.GroupChats(ctx)
	if err != nil || len(chats) != 2 || chats[0].Topic != "Ops" || chats[1].ID != "19:g2@thread.v2" {
		t.Fatalf("group chats %v %v", chats, err)
	}
}

func TestTeamsHTML(t *testing.T) {
	body, truncated, err := TeamsHTML(ChatText{Title: "coded.ai alert", Body: "New email in <My boss>\nFrom: Ann & Co", LinkURL: "https://coded.ai/app/automations/inst_1?a=1&b=2", LinkText: "Open in coded.ai"})
	if err != nil || truncated {
		t.Fatal(err)
	}
	want := `<p><strong>coded.ai alert</strong></p><p>New email in &lt;My boss&gt;<br>From: Ann &amp; Co</p><p><a href="https://coded.ai/app/automations/inst_1?a=1&amp;b=2">Open in coded.ai</a></p>`
	if body != want {
		t.Fatalf("html\n%s\nwant\n%s", body, want)
	}
	if _, _, err := TeamsHTML(ChatText{Body: " "}); err != ErrEmpty {
		t.Fatalf("empty: %v", err)
	}
	if _, _, err := TeamsHTML(ChatText{Body: "x", LinkURL: "javascript:x"}); err != ErrBadLink {
		t.Fatalf("link: %v", err)
	}
	if _, truncated, _ := TeamsHTML(ChatText{Body: strings.Repeat("a", MaxTeamsBody+5)}); !truncated {
		t.Fatal("not truncated")
	}
}

func TestTeamsPost(t *testing.T) {
	f := newFake(t)
	var got []map[string]any
	f.on("POST", "/teams/team-1/channels/19:alerts@thread.tacv2/messages", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		got = append(got, body)
		reply(w, 201, map[string]any{"id": "1700000000001"})
	})
	f.on("POST", "/chats/19:g1@thread.v2/messages", ok(map[string]any{"id": "1700000000002"}))
	f.on("POST", "/chats/19:gone@thread.v2/messages", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		reply(w, 404, map[string]any{"error": map[string]any{"code": "NotFound", "message": "chat not found"}})
	})
	f.on("POST", "/chats/19:left@thread.v2/messages", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		reply(w, 403, map[string]any{"error": map[string]any{"code": "Forbidden", "message": "not a member"}})
	})
	f.on("POST", "/chats/19:busy@thread.v2/messages", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.Header().Set("Retry-After", "30")
		reply(w, 429, map[string]any{"error": map[string]any{"code": "TooManyRequests"}})
	})
	c := client(t, f)
	p, err := c.PostChannelMessage(ctx, "team-1", "19:alerts@thread.tacv2", ChatText{Title: "coded.ai alert", Body: "New email"})
	if err != nil || p.ID != "1700000000001" {
		t.Fatalf("channel: %v %v", p, err)
	}
	b := got[0]["body"].(map[string]any)
	if b["contentType"] != "html" || !strings.Contains(b["content"].(string), "<strong>coded.ai alert</strong>") {
		t.Fatalf("body %v", b)
	}
	if p, err := c.PostChatMessage(ctx, "19:g1@thread.v2", ChatText{Body: "hi"}); err != nil || p.ID == "" {
		t.Fatalf("chat: %v %v", p, err)
	}
	if _, err := c.PostChatMessage(ctx, "19:gone@thread.v2", ChatText{Body: "hi"}); !TargetGone(err) {
		t.Fatalf("404: %v", err)
	}
	if _, err := c.PostChatMessage(ctx, "19:left@thread.v2", ChatText{Body: "hi"}); !TargetGone(err) {
		t.Fatalf("403: %v", err)
	}
	_, err = c.PostChatMessage(ctx, "19:busy@thread.v2", ChatText{Body: "hi"})
	var ge *Error
	if !errors.As(err, &ge) || !ge.RateLimited() || ge.RetryAfter != 30*time.Second || TargetGone(err) {
		t.Fatalf("429: %v", err)
	}
	if n := f.count("POST /chats/19:busy@thread.v2/messages"); n != 1 {
		t.Fatalf("a 30 s Retry-After over the 1 s limit is not waited: %d calls", n)
	}
}
