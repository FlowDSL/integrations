package hubspot

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
)

// fakeHub is a made-up HubSpot account behind HubSpot's CRM API, as the
// docs describe it (read 2026-12-13). Every address is on mail.example.
// It answers only the routes the client uses and records every request.
type fakeHub struct {
	mu       sync.Mutex
	token    string
	nextID   int
	contacts map[string]map[string]string // id → properties
	archived map[string]bool
	compns   map[string]map[string]string
	deals    map[string]map[string]string
	notes    map[string]map[string]string
	assoc    map[string][]string // "contacts/1/deals" → ids
	scopes   []string            // token-info answer; nil: 404 (a service key)
	region   string

	requests []string // "METHOD /path"
	bodies   []string
	fail     map[string]fakeFail // "METHOD /path-prefix" → answer once
	hideNew  bool                // search does not see records created in this test (eventual consistency)
}

type fakeFail struct {
	status int
	body   string
	header map[string]string
	times  int
}

const testToken = "pat-eu1-made-up-key-for-tests"

func newFakeHub() *fakeHub {
	f := &fakeHub{
		token: testToken, nextID: 1000, region: "eu1",
		contacts: map[string]map[string]string{
			"101": {"email": "ada@mail.example", "firstname": "Ada", "lastname": "Byron", "company": "Analytical Ltd", "jobtitle": "Engineer",
				"lifecyclestage": "lead", "hs_lead_status": "NEW", "phone": "+44 000 0000", "address": "1 Example Street"},
			"102": {"email": "grace@mail.example", "firstname": "Grace", "lifecyclestage": "customer"},
		},
		archived: map[string]bool{},
		compns: map[string]map[string]string{
			"201": {"name": "Analytical Ltd", "domain": "analytical.example", "industry": "COMPUTER_SOFTWARE", "annualrevenue": "1000000"},
			"202": {"name": "Twin A", "domain": "twins.example"},
			"203": {"name": "Twin B", "domain": "twins.example"},
		},
		deals: map[string]map[string]string{
			"301": {"dealname": "Ada: 20 licences", "dealstage": "appointmentscheduled", "pipeline": "default", "amount": "1200.50", "deal_currency_code": "EUR", "closedate": "2027-02-01T00:00:00Z", "hs_is_closed": "false", "description": "secret terms"},
			"302": {"dealname": "Ada: old renewal", "dealstage": "closedwon", "pipeline": "default", "amount": "300", "hs_is_closed": "true"},
			"303": {"dealname": "Ada: pilot", "dealstage": "123456", "pipeline": "999", "closedate": "1803859200000", "hs_is_closed": "false"},
			"304": {"dealname": "Ada: lost", "dealstage": "closedlost", "pipeline": "default"},
		},
		notes: map[string]map[string]string{"401": {"hs_note_body": "Called, all fine"}},
		assoc: map[string][]string{"contacts/101/deals": {"301", "302", "303", "304"}, "contacts/101/notes": {"401"}},
		fail:  map[string]fakeFail{},
	}
	return f
}

func (f *fakeHub) failOnce(route string, status int, body string, header map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[route] = fakeFail{status: status, body: body, header: header, times: 1}
}

func (f *fakeHub) id() string { f.nextID++; return strconv.Itoa(f.nextID) }

func (f *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	route := r.Method + " " + r.URL.EscapedPath()
	f.requests = append(f.requests, route)
	f.bodies = append(f.bodies, string(raw))
	w.Header().Set("Content-Type", "application/json")
	for prefix, fl := range f.fail {
		if strings.HasPrefix(route, prefix) && fl.times > 0 {
			fl.times--
			f.fail[prefix] = fl
			for k, v := range fl.header {
				w.Header().Set(k, v)
			}
			w.WriteHeader(fl.status)
			_, _ = io.WriteString(w, fl.body)
			return
		}
	}
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		w.WriteHeader(401)
		_, _ = io.WriteString(w, `{"status":"error","message":"Authentication credentials not found.","category":"INVALID_AUTHENTICATION"}`)
		return
	}
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	path := strings.Split(strings.Trim(r.URL.EscapedPath(), "/"), "/")
	q := r.URL.Query()
	switch {
	case route == "GET /account-info/v3/details":
		f.json(w, 200, map[string]any{"portalId": 4242, "dataHostingLocation": f.region, "uiDomain": "app-eu1.hubspot.com"})
	case route == "POST /oauth/v2/private-apps/get/access-token-info":
		if f.scopes == nil {
			f.json(w, 404, map[string]any{"status": "error", "category": "OBJECT_NOT_FOUND", "message": "not a private app token"})
			return
		}
		f.json(w, 200, map[string]any{"hubId": 4242, "userId": 7, "appId": 9, "scopes": f.scopes})
	case r.Method == "GET" && len(path) == 5 && path[0] == "crm" && path[1] == "v3" && path[3] == "contacts" && q.Get("idProperty") == "email":
		email, _ := url.PathUnescape(path[4])
		for id, p := range f.contacts {
			if strings.EqualFold(p["email"], email) && !f.archived[id] {
				f.json(w, 200, f.object(id, p, q.Get("properties")))
				return
			}
		}
		f.json(w, 404, map[string]any{"status": "error", "category": "OBJECT_NOT_FOUND", "message": "resource not found"})
	case route == "POST /crm/v3/objects/companies/search":
		v := body["filterGroups"].([]any)[0].(map[string]any)["filters"].([]any)[0].(map[string]any)["value"].(string)
		var ids []string
		for id, p := range f.compns {
			if p["domain"] == v {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		limit := int(body["limit"].(float64))
		var res []any
		for _, id := range ids {
			if len(res) < limit {
				res = append(res, f.object(id, f.compns[id], strings.Join(toStrings(body["properties"]), ",")))
			}
		}
		f.json(w, 200, map[string]any{"total": len(ids), "results": res})
	case r.Method == "GET" && len(path) == 7 && path[1] == "v4" && path[5] == "associations":
		key := path[3] + "/" + path[4] + "/" + path[6]
		if path[3] == "contacts" && f.contacts[path[4]] == nil || path[3] == "deals" && f.deals[path[4]] == nil {
			f.json(w, 404, map[string]any{"status": "error", "category": "OBJECT_NOT_FOUND"})
			return
		}
		var res []any
		for _, id := range f.assoc[key] {
			n, _ := strconv.Atoi(id)
			res = append(res, map[string]any{"toObjectId": n, "associationTypes": []any{}})
		}
		f.json(w, 200, map[string]any{"results": res})
	case r.Method == "POST" && len(path) == 6 && path[5] == "read" && path[4] == "batch":
		store := map[string]map[string]map[string]string{"deals": f.deals, "notes": f.notes}[path[3]]
		var res []any
		for _, in := range body["inputs"].([]any) {
			id := in.(map[string]any)["id"].(string)
			if p, ok := store[id]; ok {
				res = append(res, f.object(id, p, strings.Join(toStrings(body["properties"]), ",")))
			}
		}
		f.json(w, 200, map[string]any{"status": "COMPLETE", "results": res})
	case route == "GET /crm/v3/pipelines/deals":
		f.json(w, 200, map[string]any{"results": []any{map[string]any{"id": "default", "label": "Sales Pipeline", "stages": []any{
			map[string]any{"id": "appointmentscheduled", "label": "Appointment scheduled", "metadata": map[string]string{"isClosed": "false", "probability": "0.2"}},
			map[string]any{"id": "closedwon", "label": "Closed won", "metadata": map[string]string{"isClosed": "true", "probability": "1.0"}},
			map[string]any{"id": "closedlost", "label": "Closed lost", "metadata": map[string]string{"isClosed": "true", "probability": "0.0"}},
		}}}})
	case route == "POST /crm/v3/objects/contacts":
		props := toMap(body["properties"])
		for id, p := range f.contacts {
			if strings.EqualFold(p["email"], props["email"]) {
				f.json(w, 409, map[string]any{"status": "error", "message": "Contact already exists. Existing ID: " + id, "category": "CONFLICT"})
				return
			}
		}
		id := f.id()
		f.contacts[id] = props
		f.json(w, 201, f.object(id, props, ""))
	case r.Method == "PATCH" && len(path) == 5 && path[3] == "contacts":
		p := f.contacts[path[4]]
		if p == nil {
			f.json(w, 404, map[string]any{"status": "error", "category": "OBJECT_NOT_FOUND"})
			return
		}
		for k, v := range toMap(body["properties"]) {
			p[k] = v
		}
		f.json(w, 200, f.object(path[4], p, ""))
	case route == "POST /crm/v3/objects/notes":
		props := toMap(body["properties"])
		var targets []string
		for _, a := range body["associations"].([]any) {
			am := a.(map[string]any)
			to := am["to"].(map[string]any)["id"].(string)
			tid := am["types"].([]any)[0].(map[string]any)["associationTypeId"].(float64)
			typ := map[float64]string{202: "contacts", 214: "deals"}[tid]
			store := map[string]map[string]map[string]string{"contacts": f.contacts, "deals": f.deals}[typ]
			if store == nil || store[to] == nil {
				f.json(w, 400, map[string]any{"status": "error", "category": "VALIDATION_ERROR", "message": "invalid association"})
				return
			}
			targets = append(targets, typ+"/"+to+"/notes")
		}
		id := f.id()
		f.notes[id] = props
		for _, t := range targets {
			f.assoc[t] = append(f.assoc[t], id)
		}
		f.json(w, 201, f.object(id, props, ""))
	case route == "POST /crm/v3/objects/notes/search":
		v := body["filterGroups"].([]any)[0].(map[string]any)["filters"].([]any)[0].(map[string]any)["value"].(string)
		var res []any
		for id, p := range f.notes {
			n, _ := strconv.Atoi(id)
			if f.hideNew && n > 1000 {
				continue
			}
			if strings.Contains(p["hs_note_body"], v) {
				res = append(res, f.object(id, p, "hs_note_body"))
			}
		}
		f.json(w, 200, map[string]any{"total": len(res), "results": res})
	default:
		f.json(w, 404, map[string]any{"status": "error", "message": "no route " + route})
	}
}

// object answers with only the properties asked for, as HubSpot does.
func (f *fakeHub) object(id string, p map[string]string, props string) map[string]any {
	out := map[string]string{}
	if props == "" {
		for k, v := range p {
			out[k] = v
		}
	}
	for _, k := range strings.Split(props, ",") {
		if v, ok := p[k]; ok {
			out[k] = v
		}
	}
	t := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	return map[string]any{"id": id, "properties": out, "createdAt": t, "updatedAt": t, "archived": false}
}

func (f *fakeHub) json(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, fmt.Sprint(x))
	}
	return out
}

func toMap(v any) map[string]string {
	out := map[string]string{}
	for k, x := range v.(map[string]any) {
		out[k] = fmt.Sprint(x)
	}
	return out
}

// client starts the fake and returns a client for it.
func client(t *testing.T, f *fakeHub, opts ...Option) *Client {
	t.Helper()
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	opts = append([]Option{WithHTTPClient(srv.Client()), WithMaxRetryWait(0)}, opts...)
	c, err := New(connect.Account{Kind: connect.KindCRM, Provider: connect.HubSpot, AccessToken: f.token, AccountID: "4242", APIURL: srv.URL}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
