package gmail

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/mail"
)

const testTopic = "projects/coded-test/topics/gmail-push"

// watchServer answers users.watch and users.stop, and records what it saw.
func watchServer(t *testing.T, expires time.Time, got *map[string]any, stops *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /gmail/v1/users/me/watch":
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, got)
			_ = json.NewEncoder(w).Encode(map[string]any{"historyId": "1234", "expiration": strconv.FormatInt(expires.UnixMilli(), 10)})
		case "POST /gmail/v1/users/me/stop":
			*stops++
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
		}
	}))
}

func watchClient(t *testing.T, srv *httptest.Server, now time.Time) *Client {
	t.Helper()
	c, err := New(connect.Account{Provider: connect.Google, AccessToken: "tok"},
		WithBaseURL(srv.URL+"/gmail/v1/users/me"), WithClock(func() time.Time { return now }), WithRetry(0, time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestWatchAsksForTheFoldersLabelOnly(t *testing.T) {
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	var got map[string]any
	var stops int
	srv := watchServer(t, now.Add(7*24*time.Hour), &got, &stops)
	defer srv.Close()
	w, err := watchClient(t, srv, now).Watch(bg, mail.WatchOptions{Topic: testTopic, Folder: "Inbox"})
	if err != nil {
		t.Fatal(err)
	}
	if got["topicName"] != testTopic || got["labelFilterBehavior"] != "INCLUDE" {
		t.Errorf("request: %v", got)
	}
	if ids, _ := got["labelIds"].([]any); len(ids) != 1 || ids[0] != "INBOX" {
		t.Errorf("labelIds: %v", got["labelIds"])
	}
	if !w.ExpiresAt.Equal(now.Add(7*24*time.Hour)) || !w.RenewAfter.Equal(now.Add(WatchRenewEvery)) {
		t.Errorf("watch: %+v", w)
	}
}

func TestWatchRenewsAtOnceWhenAboutToExpire(t *testing.T) {
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	var got map[string]any
	var stops int
	srv := watchServer(t, now.Add(time.Hour), &got, &stops)
	defer srv.Close()
	w, err := watchClient(t, srv, now).Watch(bg, mail.WatchOptions{Topic: testTopic})
	if err != nil {
		t.Fatal(err)
	}
	if !w.RenewAfter.Equal(now) {
		t.Errorf("RenewAfter %v, want now", w.RenewAfter)
	}
}

func TestWatchRefusesABadTopicWithoutCalling(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer srv.Close()
	c := watchClient(t, srv, time.Now())
	for _, topic := range []string{"", "gmail-push", "projects//topics/x", "projects/p/subscriptions/s", "projects/p/topics/x/y"} {
		if _, err := c.Watch(bg, mail.WatchOptions{Topic: topic}); err == nil {
			t.Errorf("topic %q accepted", topic)
		}
	}
	if calls != 0 {
		t.Errorf("%d calls for bad topics", calls)
	}
}

func TestWatchErrorsAreGmailErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Invalid topicName does not match projects/p/topics/*","errors":[{"reason":"forbidden"}]}}`))
	}))
	defer srv.Close()
	_, err := watchClient(t, srv, time.Now()).Watch(bg, mail.WatchOptions{Topic: testTopic})
	ge, ok := err.(*Error)
	if !ok || ge.Status != 403 {
		t.Fatalf("want a 403 *Error, got %v", err)
	}
}

func TestUnwatch(t *testing.T) {
	var got map[string]any
	var stops int
	srv := watchServer(t, time.Now(), &got, &stops)
	defer srv.Close()
	if err := watchClient(t, srv, time.Now()).Unwatch(bg); err != nil || stops != 1 {
		t.Fatalf("Unwatch: %v, stops %d", err, stops)
	}
}

func TestParsePush(t *testing.T) {
	data := base64.StdEncoding.EncodeToString([]byte(`{"emailAddress":"me@gmail.example","historyId":9876543210}`))
	body := `{"message":{"data":"` + data + `","messageId":"1","publishTime":"2026-12-20T09:00:00Z"},"subscription":"projects/p/subscriptions/s"}`
	n, err := ParsePush([]byte(body))
	if err != nil || n.EmailAddress != "me@gmail.example" || n.HistoryID != 9876543210 {
		t.Fatalf("ParsePush: %+v %v", n, err)
	}
	for name, bad := range map[string]string{
		"not json":     `x`,
		"no data":      `{"message":{}}`,
		"not base64":   `{"message":{"data":"@@@"}}`,
		"not gmail":    `{"message":{"data":"` + base64.StdEncoding.EncodeToString([]byte(`{"a":1}`)) + `"}}`,
		"data not obj": `{"message":{"data":"` + base64.StdEncoding.EncodeToString([]byte(`[1]`)) + `"}}`,
	} {
		if _, err := ParsePush([]byte(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
