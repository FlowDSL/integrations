package prestashop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/flowdsl/integrations/connect"
)

// testKey is a made-up Webservice key (32 letters and digits).
const testKey = "TESTKEY0000000000000000000000001"

// fakeWS is a PrestaShop Webservice at https://shop.example.com serving
// testdata/shop.json with the list rules PrestaShop documents: filter
// ([a|b], [a,b], >[n]), display (full or [fields]), sort, limit, date=1 for
// date filters, and id_shop.
type fakeWS struct {
	mu       sync.Mutex
	data     map[string][]map[string]any
	requests []*http.Request

	allowed   map[string]bool            // resources the key may GET; nil = all in data
	writable  map[string]bool            // resources the key may also change
	shops     map[string]bool            // shops the key covers; nil = all
	noRewrite bool                       // friendly URLs off: /api/ is the shop's 404 page
	noReturns bool                       // the version has no order_returns resource
	disabled  bool                       // Webservice switched off
	methods   map[string]map[string]bool // per resource, the write methods the key may use; nil: writable
	writes    []sentWrite
	refuse    map[string]bool // product ids whose price the shop refuses (400, code 85)
	status    int             // when set, every answer has this status
	version   string
}

func newFake(t *testing.T) *fakeWS {
	t.Helper()
	b, err := os.ReadFile("testdata/shop.json")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeWS{version: "8.2.9"}
	if err := json.Unmarshal(b, &f.data); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fakeWS) may(res string) bool {
	if f.allowed == nil {
		_, ok := f.data[res]
		return ok
	}
	return f.allowed[res]
}

func wsError(w http.ResponseWriter, status, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]any{{"code": code, "message": msg}}})
}

func (f *fakeWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r)
	f.mu.Unlock()
	q := r.URL.Query()
	var path string
	switch {
	case r.URL.Path == "/webservice/dispatcher.php":
		path = q.Get("url")
	case strings.HasPrefix(r.URL.Path, "/api/") && !f.noRewrite:
		path = strings.TrimPrefix(r.URL.Path, "/api/")
	default:
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(404)
		fmt.Fprint(w, "<html><body>Page not found</body></html>")
		return
	}
	w.Header().Set("Psws-Version", f.version)
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	if f.disabled {
		wsError(w, 503, 22, "The PrestaShop webservice is disabled. Please activate it in the PrestaShop Back Office")
		return
	}
	if user, pass, ok := r.BasicAuth(); !ok || user != testKey || pass != "" {
		w.Header().Set("WWW-Authenticate", `Basic realm="Welcome to PrestaShop Webservice"`)
		wsError(w, 401, 17, "Invalid authentication key")
		return
	}
	shopID := q.Get("id_shop")
	if shopID == "" {
		shopID = "1"
	}
	if f.shops != nil && !f.shops[shopID] {
		wsError(w, 403, 132, "No permission for this shop")
		return
	}
	if r.Method != http.MethodGet {
		f.write(w, r, path, shopID)
		return
	}
	if path == "" {
		f.listing(w)
		return
	}
	res := path
	if res == "order_returns" && f.noReturns {
		wsError(w, 400, 27, `Resource of type "order_returns" does not exists`)
		return
	}
	if _, ok := f.data[res]; !ok {
		wsError(w, 400, 27, fmt.Sprintf("Resource of type %q does not exists", res))
		return
	}
	if !f.may(res) {
		wsError(w, 401, 26, fmt.Sprintf("Resource of type %q is not allowed with this authentication key", res))
		return
	}
	rows, err := f.query(res, shopID, q)
	if err != nil {
		wsError(w, 400, 33, err.Error())
		return
	}
	if q.Get("output_format") != "JSON" {
		f.xmlList(w, res, rows)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if len(rows) == 0 {
		fmt.Fprint(w, "[]")
		return
	}
	json.NewEncoder(w).Encode(map[string]any{res: rows})
}

func (f *fakeWS) listing(w http.ResponseWriter) {
	var names []string
	for res := range f.data {
		if f.may(res) && !(res == "order_returns" && f.noReturns) {
			names = append(names, res)
		}
	}
	sort.Strings(names)
	w.Header().Set("Content-Type", "text/xml")
	fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>`+"\n"+`<prestashop xmlns:xlink="http://www.w3.org/1999/xlink">`+"\n"+`<api shopName="Atelier Exemple">`+"\n")
	for _, n := range names {
		wr := strconv.FormatBool(f.writable[n])
		fmt.Fprintf(w, `<%s xlink:href="https://shop.example.com/api/%s" get="true" put="%s" post="%s" patch="%s" delete="%s" head="true"><description xlink:href="https://shop.example.com/api/%s" get="true" put="%s" post="%s" patch="%s" delete="%s" head="true">The %s</description></%s>`+"\n",
			n, n, wr, wr, wr, wr, n, wr, wr, wr, wr, n, n)
	}
	fmt.Fprint(w, "</api>\n</prestashop>\n")
}

func (f *fakeWS) query(res, shopID string, q map[string][]string) ([]map[string]any, error) {
	date := first(q["date"]) == "1"
	var rows []map[string]any
	for _, rec := range f.data[res] {
		if s, ok := rec["_shop"].(string); ok && s != shopID {
			continue
		}
		keep := true
		for k, vs := range q {
			if !strings.HasPrefix(k, "filter[") {
				continue
			}
			field := strings.TrimSuffix(strings.TrimPrefix(k, "filter["), "]")
			if strings.HasPrefix(field, "date_") && !date {
				return nil, fmt.Errorf("date filter without date=1")
			}
			ok, err := match(fmt.Sprint(rec[field]), vs[0])
			if err != nil {
				return nil, err
			}
			keep = keep && ok
		}
		if keep {
			rows = append(rows, rec)
		}
	}
	if s := first(q["sort"]); s != "" {
		s = strings.Trim(s, "[]")
		i := strings.LastIndex(s, "_")
		field, dir := s[:i], s[i+1:]
		sort.SliceStable(rows, func(a, b int) bool {
			x, y := fmt.Sprint(rows[a][field]), fmt.Sprint(rows[b][field])
			less := x < y
			if xf, err1 := strconv.ParseFloat(x, 64); err1 == nil {
				if yf, err2 := strconv.ParseFloat(y, 64); err2 == nil {
					less = xf < yf
				}
			}
			if dir == "DESC" {
				return !less && x != y
			}
			return less
		})
	}
	if l := first(q["limit"]); l != "" {
		off, n := 0, 0
		parts := strings.Split(l, ",")
		if len(parts) == 2 {
			off, _ = strconv.Atoi(parts[0])
			n, _ = strconv.Atoi(parts[1])
		} else {
			n, _ = strconv.Atoi(parts[0])
		}
		if off > len(rows) {
			off = len(rows)
		}
		rows = rows[off:]
		if n < len(rows) {
			rows = rows[:n]
		}
	}
	display := first(q["display"])
	out := make([]map[string]any, 0, len(rows))
	for _, rec := range rows {
		m := map[string]any{}
		switch {
		case display == "full":
			for k, v := range rec {
				if k != "_shop" {
					m[k] = v
				}
			}
		case strings.HasPrefix(display, "["):
			for _, fld := range strings.Split(strings.Trim(display, "[]"), ",") {
				if v, ok := rec[fld]; ok {
					m[fld] = v
				}
			}
		default:
			m["id"] = rec["id"]
		}
		out = append(out, m)
	}
	return out, nil
}

// match applies one filter value: [a|b] any of (case-insensitive), [a,b] an
// interval (numbers, or dates as text, end excluded), >[n] greater than.
func match(v, f string) (bool, error) {
	switch {
	case strings.HasPrefix(f, ">[") && strings.HasSuffix(f, "]"):
		a, err1 := strconv.ParseFloat(v, 64)
		b, err2 := strconv.ParseFloat(f[2:len(f)-1], 64)
		return err1 == nil && err2 == nil && a > b, nil
	case strings.HasPrefix(f, "[") && strings.HasSuffix(f, "]"):
		in := f[1 : len(f)-1]
		if strings.ContainsAny(in, "[]%") {
			return false, fmt.Errorf("bad filter %q", f)
		}
		if lo, hi, ok := strings.Cut(in, ","); ok {
			a, err1 := strconv.ParseFloat(v, 64)
			l, err2 := strconv.ParseFloat(lo, 64)
			h, err3 := strconv.ParseFloat(hi, 64)
			if err1 == nil && err2 == nil && err3 == nil {
				return a >= l && a <= h, nil
			}
			return v >= lo && v < hi, nil
		}
		for _, alt := range strings.Split(in, "|") {
			if strings.EqualFold(v, alt) {
				return true, nil
			}
		}
		return false, nil
	}
	return strings.EqualFold(v, f), nil
}

func first(vs []string) string {
	if len(vs) == 0 {
		return ""
	}
	return vs[0]
}

// client connects to f as https://shop.example.com with a, keeping TLS
// verification on (the test certificate is for example.com).
func client(t *testing.T, f *fakeWS, a connect.Account, opts ...Option) *Client {
	t.Helper()
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	tr.TLSClientConfig.ServerName = "example.com"
	hc := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	a.Provider = connect.PrestaShop
	if a.StoreURL == "" {
		a.StoreURL = "https://shop.example.com/"
	}
	if a.APIKey == "" {
		a.APIKey = testKey
	}
	c, err := New(a, append([]Option{WithHTTPClient(hc)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func basicUser(r *http.Request) string {
	h := r.Header.Get("Authorization")
	b, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(h, "Basic "))
	return string(b)
}
