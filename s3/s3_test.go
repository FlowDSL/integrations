package s3

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/egress"
	"github.com/flowdsl/integrations/files"
)

// The container tests run against a throwaway S3 server, with credentials
// made up here. Nothing real is reached. By default MinIO from the registry
// mirror; CI on GitHub-hosted runners (which can't reach the mirror, and
// MinIO no longer publishes public images) uses rclone's S3 server from its
// public image, pinned by digest.
//
//	S3_TEST_IMAGE    image to run (default: the mirror's MinIO)
//	S3_TEST_SERVER   minio (default) or rclone: which server the image is
//	S3_TEST_REQUIRE  1: fail instead of skipping when Docker or the image is missing
const defaultImage = "hel:5000/mirror/minio/minio:latest-69b2ec208575"

const bucket = "coded-test"

type minio struct {
	endpoint, key, secret string
}

var (
	mOnce sync.Once
	m     *minio
	mErr  error
	mStop func()
)

func TestMain(t *testing.M) {
	code := t.Run()
	if mStop != nil {
		mStop()
	}
	os.Exit(code)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func startMinIO(t *testing.T) *minio {
	t.Helper()
	mOnce.Do(func() { m, mErr = runMinIO() })
	if mErr != nil {
		if os.Getenv("S3_TEST_REQUIRE") == "1" {
			t.Fatalf("MinIO: %v", mErr)
		}
		t.Skipf("MinIO not available: %v", mErr)
	}
	return m
}

func runMinIO() (*minio, error) {
	if _, err := exec.LookPath("docker"); err != nil {
		return nil, err
	}
	image := os.Getenv("S3_TEST_IMAGE")
	if image == "" {
		image = defaultImage
	}
	mm := &minio{key: "test" + randomHex(8), secret: randomHex(20)}
	name := fmt.Sprintf("s3-test-%d", time.Now().UnixNano())
	rclone := os.Getenv("S3_TEST_SERVER") == "rclone"
	args := []string{"run", "-d", "--rm", "--name", name, "-p", "127.0.0.1::9000"}
	if rclone {
		// rclone serves the folders under /data as buckets.
		args = append(args, "--entrypoint", "sh", image, "-c",
			"mkdir -p /data/"+bucket+" && exec rclone serve s3 /data --addr :9000 --auth-key "+mm.key+","+mm.secret)
	} else {
		args = append(args, "-e", "MINIO_ROOT_USER="+mm.key, "-e", "MINIO_ROOT_PASSWORD="+mm.secret, image, "server", "/data")
	}
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("docker run %s: %v: %s", image, err, bytes.TrimSpace(out))
	}
	mStop = func() { _ = exec.Command("docker", "rm", "-f", name).Run() }
	hp, err := dockerPort(name, "9000/tcp")
	if err != nil {
		return nil, err
	}
	mm.endpoint = "http://" + hp
	// Ready when a signed request is answered: a listing of the bucket for
	// rclone (it exists), any answer to one for MinIO (it doesn't yet).
	deadline := time.Now().Add(2 * time.Minute)
	for {
		err := Check(context.Background(), mm.account(""), local()...)
		var se *Error
		if err == nil || (!rclone && (errors.Is(err, files.ErrNotFound) || errors.As(err, &se))) {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the S3 server did not start: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	// Make the bucket with a signed PUT, and put a few objects in it.
	st, err := Open(context.Background(), mm.account(""), local()...)
	if err != nil {
		return nil, err
	}
	if !rclone {
		r, _ := st.request(context.Background(), http.MethodPut, "", nil, []byte{}, nil)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			return nil, err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("make bucket: %d", resp.StatusCode)
		}
	}
	for k, v := range map[string]string{
		"drop/in/a.csv": "id,total\n1,9.50\n", "drop/in/b c.txt": "notes", "drop/in/sub/c.csv": "deeper",
		"drop/in/big.bin": strings.Repeat("x", 3000), "drop/in/": "", "other/secret.txt": "outside",
	} {
		if _, err := st.Write(context.Background(), k, []byte(v), files.Replace); err != nil && !strings.HasSuffix(k, "/") {
			return nil, fmt.Errorf("put %s: %w", k, err)
		}
	}
	return mm, nil
}

func (mm *minio) account(root string) connect.Account {
	return connect.Account{Kind: connect.KindFileStore, Provider: connect.S3, Endpoint: mm.endpoint, Bucket: bucket,
		PathStyle: true, APIKey: mm.key, APISecret: mm.secret, Root: root}
}

func local() []Option {
	return []Option{WithHTTPClient(&http.Client{Timeout: 10 * time.Second}), AllowInsecureHTTP(), AllowPrivateHosts()}
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestMinIOListReadWrite(t *testing.T) {
	mm := startMinIO(t)
	c := ctx(t)
	if err := Check(c, mm.account("drop"), local()...); err != nil {
		t.Fatalf("Check: %v", err)
	}
	st, err := Open(c, mm.account("drop"), local()...)
	if err != nil {
		t.Fatal(err)
	}
	list, err := st.List(c, "in")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range list {
		got = append(got, e.Path)
		if e.ModifiedAt.IsZero() {
			t.Errorf("%s has no time", e.Path)
		}
	}
	// One level: not sub/c.csv, not the folder marker.
	if strings.Join(got, ",") != "in/a.csv,in/b c.txt,in/big.bin" {
		t.Fatalf("List(in) = %q", got)
	}
	b, e, err := st.Read(c, "in/b c.txt", 100)
	if err != nil || string(b) != "notes" || e.ModifiedAt.IsZero() {
		t.Fatalf("Read = %q %+v %v", b, e, err)
	}
	if _, _, err := st.Read(c, "in/big.bin", 1000); !errors.Is(err, files.ErrTooLarge) {
		t.Fatalf("big: %v", err)
	}
	if _, _, err := st.Read(c, "in/missing", 100); !errors.Is(err, files.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	var inv *files.InvalidError
	for _, p := range []string{"../other/secret.txt", "/other/secret.txt", "in/../../other/secret.txt"} {
		if _, _, err := st.Read(c, p, 100); !errors.As(err, &inv) {
			t.Errorf("Read(%q) = %v, want InvalidError", p, err)
		}
	}

	name := "out/r-" + randomHex(4) + ".txt"
	if _, err := files.Save(c, st, name, []byte("first"), files.Create); err != nil {
		t.Fatal(err)
	}
	sv, err := files.Save(c, st, name, []byte("first"), files.Create)
	if err != nil || !sv.Already {
		t.Fatalf("retry: %+v %v", sv, err)
	}
	if _, err := files.Save(c, st, name, []byte("other"), files.Create); !errors.Is(err, files.ErrExists) {
		t.Fatalf("other content (If-None-Match): %v", err)
	}
	if b, _, _ := st.Read(c, name, 100); string(b) != "first" {
		t.Fatalf("replaced without replace: %q", b)
	}
	if _, err := files.Save(c, st, name, []byte("second"), files.Replace); err != nil {
		t.Fatal(err)
	}
	if b, _, _ := st.Read(c, name, 100); string(b) != "second" {
		t.Fatalf("after replace: %q", b)
	}
	// The object went under the root prefix, and nothing outside it moved.
	whole, _ := Open(c, mm.account(""), local()...)
	if b, _, err := whole.Read(c, "drop/"+name, 100); err != nil || string(b) != "second" {
		t.Fatalf("under the prefix: %q %v", b, err)
	}
	if b, _, _ := whole.Read(c, "other/secret.txt", 100); string(b) != "outside" {
		t.Fatalf("outside changed: %q", b)
	}
}

func TestMinIOWrongKey(t *testing.T) {
	mm := startMinIO(t)
	a := mm.account("drop")
	a.APISecret = "wrong" + mm.secret
	if err := Check(ctx(t), a, local()...); !errors.Is(err, connect.ErrNeedsReconnect) {
		t.Fatalf("wrong secret = %v, want ErrNeedsReconnect", err)
	}
	a = mm.account("drop")
	a.Bucket = "no-such-bucket"
	if err := Check(ctx(t), a, local()...); !errors.Is(err, files.ErrNotFound) {
		t.Fatalf("missing bucket = %v", err)
	}
}

// The egress rule applies to S3 endpoints: https only, and no local,
// private or metadata address, before anything is sent.
func TestEndpointRefusals(t *testing.T) {
	base := connect.Account{Kind: connect.KindFileStore, Provider: connect.S3, Bucket: bucket, APIKey: "k", APISecret: "s"}
	for _, ep := range []string{"https://localhost:9000", "https://minio.local", "https://metadata.google.internal",
		"https://169.254.169.254", "https://10.0.0.5", "https://[::1]", "https://[fd00:ec2::254]"} {
		a := base
		a.Endpoint = ep
		if _, err := Open(context.Background(), a); !errors.Is(err, egress.ErrBlockedHost) {
			t.Errorf("Open(%s) = %v, want ErrBlockedHost", ep, err)
		}
	}
	for _, ep := range []string{"http://s3.example.com", "https://s3.example.com:9000", "https://93.184.216.34"} {
		a := base
		a.Endpoint = ep
		if _, err := Open(context.Background(), a); err == nil {
			t.Errorf("Open(%s) accepted", ep)
		}
	}
	a := base
	a.Endpoint = "https://s3.eu-central-1.amazonaws.com"
	if _, err := Open(context.Background(), a); err != nil {
		t.Errorf("a public endpoint: %v", err)
	}
	// A name that passes but resolves to a private address is refused when
	// dialled (egress.Client). 127.0.0.1 stands for it here.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("request reached the server") }))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	st := &Store{http: egress.Client(egress.Options{}), scheme: "https", host: "127.0.0.1:" + port, bucket: bucket, region: DefaultRegion,
		pathStyle: true, accessKey: "k", secret: "s", now: time.Now}
	if _, err := st.List(context.Background(), ""); !errors.Is(err, egress.ErrBlockedHost) {
		t.Errorf("dial to loopback = %v, want ErrBlockedHost", err)
	}
	// The rebinding case: a name that resolves to a private address is
	// refused on the address dialled, whatever checked the name before.
	st.host = "localhost:" + port
	if _, err := st.List(context.Background(), ""); !errors.Is(err, egress.ErrBlockedHost) {
		t.Errorf("dial to a name that resolves to loopback = %v, want ErrBlockedHost", err)
	}
	for _, b := range []string{"UPPER", "a", "has_underscore", "a..b", strings.Repeat("a", 64)} {
		a := base
		a.Endpoint, a.Bucket = "https://s3.example.com", b
		if _, err := Open(context.Background(), a); err == nil {
			t.Errorf("bucket %q accepted", b)
		}
	}
}

// Answers from a fake service: redirects are not followed, error codes map
// onto the files errors, sizes are bounded.
func TestAnswers(t *testing.T) {
	var answer func(w http.ResponseWriter, r *http.Request)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { answer(w, r) }))
	defer srv.Close()
	a := connect.Account{Kind: connect.KindFileStore, Provider: connect.S3, Endpoint: srv.URL, Bucket: bucket, PathStyle: true, APIKey: "k", APISecret: "s"}
	st, err := Open(context.Background(), a, WithHTTPClient(srv.Client()), AllowInsecureHTTP(), AllowPrivateHosts())
	if err != nil {
		t.Fatal(err)
	}
	xmlErr := func(status int, code string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			fmt.Fprintf(w, "<Error><Code>%s</Code><Message>echo %s</Message></Error>", code, r.URL.Path)
		}
	}
	cases := []struct {
		h    func(http.ResponseWriter, *http.Request)
		want func(error) bool
	}{
		{xmlErr(403, "InvalidAccessKeyId"), func(e error) bool { return errors.Is(e, connect.ErrNeedsReconnect) }},
		{xmlErr(403, "SignatureDoesNotMatch"), func(e error) bool { return errors.Is(e, connect.ErrNeedsReconnect) }},
		{xmlErr(403, "AccessDenied"), func(e error) bool { return errors.Is(e, files.ErrDenied) }},
		{xmlErr(404, "NoSuchKey"), func(e error) bool { return errors.Is(e, files.ErrNotFound) }},
		{xmlErr(503, "SlowDown"), func(e error) bool { var se *Error; return errors.As(e, &se) && se.RateLimited() && se.Temporary() }},
		{xmlErr(500, "InternalError"), func(e error) bool { var se *Error; return errors.As(e, &se) && se.Temporary() && !se.RateLimited() }},
		{func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/?token=x", http.StatusMovedPermanently)
		}, func(e error) bool {
			var re *egress.RedirectError
			return errors.As(e, &re) && !strings.Contains(re.Location, "token")
		}},
		{func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "5000")
			w.Write(bytes.Repeat([]byte("x"), 5000))
		}, func(e error) bool { return errors.Is(e, files.ErrTooLarge) }},
	}
	for i, c := range cases {
		answer = c.h
		_, _, err := st.Read(context.Background(), "a.txt", 100)
		if !c.want(err) {
			t.Errorf("case %d: %v", i, err)
		}
		if err != nil && strings.Contains(err.Error(), "echo") {
			t.Errorf("case %d: the service's message reached the error: %v", i, err)
		}
	}
	// A listing larger than MaxEntries is refused, not cut.
	page := 0
	answer = func(w http.ResponseWriter, r *http.Request) {
		page++
		var b strings.Builder
		b.WriteString("<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>t</NextContinuationToken>")
		for i := 0; i < pageSize; i++ {
			fmt.Fprintf(&b, "<Contents><Key>f%d-%d</Key><LastModified>2026-12-14T10:00:00.000Z</LastModified><Size>1</Size></Contents>", page, i)
		}
		b.WriteString("</ListBucketResult>")
		w.Write([]byte(b.String()))
	}
	if _, err := st.List(context.Background(), ""); !errors.Is(err, files.ErrFolderTooLarge) || page > files.MaxEntries/pageSize+1 {
		t.Errorf("huge folder: %v after %d pages", err, page)
	}
	// Create sends If-None-Match: *; a 412 is ErrExists.
	answer = func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("If-None-Match") != "*" || !strings.Contains(r.Header.Get("Authorization"), "if-none-match") {
			t.Errorf("If-None-Match not sent or not signed: %v", r.Header)
		}
		xmlErr(412, "PreconditionFailed")(w, r)
	}
	if _, err := st.Write(context.Background(), "a.txt", []byte("x"), files.Create); !errors.Is(err, files.ErrExists) {
		t.Errorf("412 = %v", err)
	}
	// A service that ignores If-None-Match: the HEAD before the write finds
	// the object, and nothing is sent.
	puts := 0
	answer = func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			puts++
		}
		w.WriteHeader(http.StatusOK)
	}
	if _, err := st.Write(context.Background(), "a.txt", []byte("x"), files.Create); !errors.Is(err, files.ErrExists) || puts != 0 {
		t.Errorf("existing object = %v, %d PUTs", err, puts)
	}
}

// dockerPort waits for the container's published host:port (docker port
// can answer empty for a moment after docker run).
func dockerPort(name, port string) (string, error) {
	var last error
	for i := 0; i < 60; i++ {
		out, err := exec.Command("docker", "port", name, port).Output()
		if hp := strings.TrimSpace(strings.Split(string(out), "\n")[0]); err == nil && strings.Contains(hp, ":") {
			return hp, nil
		}
		last = err
		time.Sleep(500 * time.Millisecond)
	}
	return "", fmt.Errorf("docker port %s %s: no address (%v)", name, port, last)
}
