// Package s3 is the S3-compatible storage provider of file stores
// (provider "s3-storage", profile kind file-store): one bucket, and in it
// the prefix the owner picked when connecting (connect.Account.Root).
//
// It sends four kinds of request and no others: list a folder
// (ListObjectsV2 with a delimiter), read an object (GET), write an object
// (PUT) and, on a retried write, read it back. It never deletes, copies,
// or changes a bucket's settings or an object's permissions.
//
// Requests go through egress.Client: HTTPS only, public addresses only
// (checked on the address dialled, after DNS), no redirects, a time limit
// and a size limit on every answer. Requests are signed with AWS Signature
// Version 4, which Amazon S3 and the S3-compatible services accept.
package s3

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/flowdsl/integrations/connect"
	"github.com/flowdsl/integrations/egress"
	"github.com/flowdsl/integrations/files"
)

// DefaultRegion is the signing region when an account sets none.
const DefaultRegion = "us-east-1"

// maxListBody caps one page of a listing (1,000 keys).
const maxListBody = 4 << 20

// pageSize is the keys asked for per listing page.
const pageSize = 1000

func init() { files.Register(connect.S3, Opener()) }

// Option changes how the provider connects.
type Option func(*options)

type options struct {
	http         *http.Client
	allowPrivate bool
	allowHTTP    bool
	now          func() time.Time
}

// WithHTTPClient replaces the egress client (tests).
func WithHTTPClient(c *http.Client) Option { return func(o *options) { o.http = c } }

// AllowPrivateHosts lets the provider reach loopback and private addresses:
// tests and self-hosted setups only.
func AllowPrivateHosts() Option { return func(o *options) { o.allowPrivate = true } }

// AllowInsecureHTTP accepts http:// endpoints, which only a client given
// with WithHTTPClient can reach: local test stacks only, never a public
// host.
func AllowInsecureHTTP() Option { return func(o *options) { o.allowHTTP = true } }

// Opener returns the files.Opener for these options.
func Opener(opts ...Option) files.Opener {
	return func(ctx context.Context, a connect.Account) (files.Store, error) {
		return Open(ctx, a, opts...)
	}
}

var bucketRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
var regionRE = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// Store is one bucket and prefix, opened for one node call.
type Store struct {
	http              *http.Client
	scheme, host      string // the endpoint's
	basePath          string // the endpoint's own path, usually ""
	bucket            string
	root              string // key prefix without trailing slash, "" for the whole bucket
	region            string
	pathStyle         bool
	accessKey, secret string
	now               func() time.Time
}

// Endpoint checks an S3 endpoint an owner typed and returns it without a
// trailing slash.
func Endpoint(raw string, allowPrivate, allowHTTP bool) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if !allowPrivate && !allowHTTP {
		// Local-only names and non-public IP addresses are refused as such,
		// before the address rules below.
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			if _, err := egress.ServerHost(u.Hostname()); errors.Is(err, egress.ErrBlockedHost) {
				return nil, err
			}
		}
		s, err := egress.StoreURL(raw)
		if errors.Is(err, egress.ErrBlockedHost) || errors.Is(err, egress.ErrNotHTTPS) {
			return nil, err
		}
		if err != nil {
			return nil, &files.InvalidError{Reason: "the endpoint is the service's https address at its name, on the standard port, such as https://s3.eu-central-1.amazonaws.com"}
		}
		raw = s
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, &files.InvalidError{Reason: "the endpoint is a web address such as https://s3.eu-central-1.amazonaws.com"}
	}
	if u.Scheme != "https" && !(allowHTTP && u.Scheme == "http") {
		return nil, egress.ErrNotHTTPS
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u, nil
}

// Open checks the account and returns its store. It sends nothing.
func Open(_ context.Context, a connect.Account, opts ...Option) (*Store, error) {
	var o options
	for _, f := range opts {
		f(&o)
	}
	u, err := Endpoint(a.Endpoint, o.allowPrivate, o.allowHTTP)
	if err != nil {
		return nil, err
	}
	if !bucketRE.MatchString(a.Bucket) || strings.Contains(a.Bucket, "..") {
		return nil, &files.InvalidError{Reason: "the bucket name is 3 to 63 lower-case letters, digits, dots and hyphens"}
	}
	region := a.Region
	if region == "" {
		region = DefaultRegion
	}
	if !regionRE.MatchString(region) {
		return nil, &files.InvalidError{Reason: "the region is a name such as eu-central-1 (or auto)"}
	}
	if a.APIKey == "" || a.APISecret == "" || strings.ContainsAny(a.APIKey+a.APISecret, " \r\n\t") {
		return nil, &files.InvalidError{Reason: "the access key id and secret access key are both needed"}
	}
	root := strings.TrimSuffix(a.Root, "/")
	if root, err = files.CleanPath(root, true); err != nil {
		return nil, &files.InvalidError{Reason: "the folder (prefix) is a path such as invoices/2026, without a leading /"}
	}
	hc := o.http
	if hc == nil {
		hc = egress.Client(egress.Options{AllowPrivateHosts: o.allowPrivate, Timeout: 30 * time.Second})
	} else {
		// Whatever client is given, a redirect is never followed: it could
		// carry the request to another host.
		c := *hc
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		hc = &c
	}
	now := o.now
	if now == nil {
		now = time.Now
	}
	return &Store{
		http: hc, scheme: u.Scheme, host: u.Host, basePath: u.Path, bucket: a.Bucket, root: root, region: region,
		// A bucket name with dots doesn't fit a wildcard certificate as a
		// host name, so it always goes in the path.
		pathStyle: a.PathStyle || strings.Contains(a.Bucket, "."),
		accessKey: a.APIKey, secret: a.APISecret, now: now,
	}, nil
}

// Close does nothing: each request stands alone.
func (s *Store) Close() error { return nil }

// key is the object key of a path relative to the root.
func (s *Store) key(rel string) string { return files.Join(s.root, rel) }

// request builds a signed request for an object key ("" for the bucket).
func (s *Store) request(ctx context.Context, method, key string, q url.Values, body []byte, hdr http.Header) (*http.Request, error) {
	host, p := s.host, s.basePath
	if s.pathStyle {
		p += "/" + s.bucket
	} else {
		host = s.bucket + "." + s.host
	}
	if key != "" || !s.pathStyle {
		p += "/" + key
	}
	u := &url.URL{Scheme: s.scheme, Host: host, Path: p, RawPath: escape(p, true)}
	if q != nil {
		u.RawQuery = canonicalQuery(q)
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	r, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, err
	}
	// url.String may re-escape differently; keep exactly what was signed.
	r.URL = u
	for k, vs := range hdr {
		r.Header[k] = vs
	}
	if body != nil {
		r.ContentLength = int64(len(body))
	}
	hash := emptySHA256
	if body != nil {
		hash = sha256Hex(body)
	}
	sign(r, s.accessKey, s.secret, s.region, hash, s.now())
	return r, nil
}

func (s *Store) do(r *http.Request) (*http.Response, error) {
	resp, err := s.http.Do(r)
	if err != nil {
		return nil, err
	}
	if err := egress.CheckRedirect(resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

// Error is an S3 error answer. Code is S3's own (AccessDenied,
// NoSuchKey, …); the message is never kept, as some services echo the
// request in it.
type Error struct {
	Status int
	Code   string
}

func (e *Error) Error() string { return fmt.Sprintf("s3: %d %s", e.Status, e.Code) }

// RateLimited reports a throttling answer (the node retries later).
func (e *Error) RateLimited() bool {
	return e.Status == http.StatusTooManyRequests || e.Code == "SlowDown" || e.Code == "RequestLimitExceeded"
}

// Temporary reports a server-side failure worth retrying.
func (e *Error) Temporary() bool { return e.Status >= 500 || e.RateLimited() }

// failure reads an error answer and maps it onto the files errors.
func failure(resp *http.Response) error {
	b, _ := egress.ReadBody(resp, 64<<10)
	var x struct {
		Code string `xml:"Code"`
	}
	_ = xml.Unmarshal(b, &x)
	e := &Error{Status: resp.StatusCode, Code: x.Code}
	switch {
	case x.Code == "InvalidAccessKeyId" || x.Code == "SignatureDoesNotMatch" || x.Code == "AccountProblem" ||
		x.Code == "InvalidToken" || x.Code == "ExpiredToken":
		return fmt.Errorf("%w: %v", connect.ErrNeedsReconnect, e)
	case x.Code == "NoSuchKey" || x.Code == "NoSuchBucket" || (resp.StatusCode == http.StatusNotFound && x.Code == ""):
		return fmt.Errorf("%w: %v", files.ErrNotFound, e)
	case resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: %v", files.ErrDenied, e)
	case resp.StatusCode == http.StatusPreconditionFailed:
		return fmt.Errorf("%w: %v", files.ErrExists, e)
	}
	return e
}

type listResult struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		Size         int64  `xml:"Size"`
	} `xml:"Contents"`
	CommonPrefixes []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
}

// List returns the objects directly in dir (relative to the root): one
// level, so "folders" (common prefixes) and what is in them are left out,
// and so are folder markers (keys ending in /).
func (s *Store) List(ctx context.Context, dir string) ([]files.Entry, error) {
	dir, err := files.CleanPath(dir, true)
	if err != nil {
		return nil, err
	}
	prefix := s.key(dir)
	if prefix != "" {
		prefix += "/"
	}
	var out []files.Entry
	seen, token := 0, ""
	for {
		q := url.Values{"list-type": {"2"}, "delimiter": {"/"}, "max-keys": {strconv.Itoa(pageSize)}, "encoding-type": {"url"}}
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		r, err := s.request(ctx, http.MethodGet, "", q, nil, nil)
		if err != nil {
			return nil, err
		}
		resp, err := s.do(r)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, failure(resp)
		}
		b, err := egress.ReadBody(resp, maxListBody)
		if err != nil {
			return nil, err
		}
		var lr listResult
		if err := xml.Unmarshal(b, &lr); err != nil {
			return nil, fmt.Errorf("s3: the listing can't be read: %w", err)
		}
		seen += len(lr.Contents) + len(lr.CommonPrefixes)
		if seen > files.MaxEntries {
			return nil, files.ErrFolderTooLarge
		}
		for _, c := range lr.Contents {
			key, err := url.QueryUnescape(c.Key)
			if err != nil || !strings.HasPrefix(key, prefix) {
				continue
			}
			name := strings.TrimPrefix(key, prefix)
			if name == "" || files.CheckName(name) != nil {
				continue // the folder marker itself, a deeper key, or a name a flow can't use
			}
			t, err := time.Parse(time.RFC3339Nano, c.LastModified)
			if err != nil {
				continue
			}
			out = append(out, files.Entry{Path: files.Join(dir, name), Size: c.Size, ModifiedAt: t.UTC()})
		}
		if !lr.IsTruncated || lr.NextContinuationToken == "" {
			return out, nil
		}
		token = lr.NextContinuationToken
	}
}

// Read returns the object's content, at most max bytes.
func (s *Store) Read(ctx context.Context, rel string, max int64) ([]byte, files.Entry, error) {
	rel, err := files.CleanPath(rel, false)
	if err != nil {
		return nil, files.Entry{}, err
	}
	r, err := s.request(ctx, http.MethodGet, s.key(rel), nil, nil, nil)
	if err != nil {
		return nil, files.Entry{}, err
	}
	resp, err := s.do(r)
	if err != nil {
		return nil, files.Entry{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, files.Entry{}, failure(resp)
	}
	if resp.ContentLength > max {
		resp.Body.Close()
		return nil, files.Entry{}, files.ErrTooLarge
	}
	b, err := egress.ReadBody(resp, max)
	if errors.Is(err, egress.ErrTooLarge) {
		return nil, files.Entry{}, files.ErrTooLarge
	}
	if err != nil {
		return nil, files.Entry{}, err
	}
	e := files.Entry{Path: rel, Size: int64(len(b))}
	if t, err := http.ParseTime(resp.Header.Get("Last-Modified")); err == nil {
		e.ModifiedAt = t.UTC()
	}
	return b, e, nil
}

// Write puts the object. Create first asks whether the key exists (HEAD)
// and refuses if it does, then sends If-None-Match: *, so a service that
// honours it also refuses (412) a file uploaded in between. A service that
// ignores the header can still replace a file uploaded at that very moment.
func (s *Store) Write(ctx context.Context, rel string, data []byte, mode files.Mode) (files.Entry, error) {
	if int64(len(data)) > files.MaxBytes {
		return files.Entry{}, files.ErrTooLarge
	}
	rel, err := files.CleanPath(rel, false)
	if err != nil {
		return files.Entry{}, err
	}
	h := http.Header{"Content-Type": {"application/octet-stream"}}
	if mode == files.Create {
		switch exists, err := s.exists(ctx, rel); {
		case err != nil:
			return files.Entry{}, err
		case exists:
			return files.Entry{}, files.ErrExists
		}
		h.Set("If-None-Match", "*")
	}
	if data == nil {
		data = []byte{}
	}
	r, err := s.request(ctx, http.MethodPut, s.key(rel), nil, data, h)
	if err != nil {
		return files.Entry{}, err
	}
	resp, err := s.do(r)
	if err != nil {
		return files.Entry{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return files.Entry{}, failure(resp)
	}
	resp.Body.Close()
	return files.Entry{Path: rel, Size: int64(len(data)), ModifiedAt: s.now().UTC()}, nil
}

// exists asks whether an object is at rel (HEAD).
func (s *Store) exists(ctx context.Context, rel string) (bool, error) {
	r, err := s.request(ctx, http.MethodHead, s.key(rel), nil, nil, nil)
	if err != nil {
		return false, err
	}
	resp, err := s.do(r)
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
		return true, nil
	case resp.StatusCode == http.StatusNotFound:
		return false, nil
	}
	// A HEAD answer has no body: map the status alone.
	return false, failure(&http.Response{StatusCode: resp.StatusCode, Body: http.NoBody})
}

// Check is the test a host runs when the owner connects: it lists the
// connected folder once, which proves the endpoint, the bucket, the region
// and the key (that it may list). Nothing is read or written.
func Check(ctx context.Context, a connect.Account, opts ...Option) error {
	st, err := Open(ctx, a, opts...)
	if err != nil {
		return err
	}
	prefix := st.root
	if prefix != "" {
		prefix += "/"
	}
	q := url.Values{"list-type": {"2"}, "delimiter": {"/"}, "max-keys": {"1"}}
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	r, err := st.request(ctx, http.MethodGet, "", q, nil, nil)
	if err != nil {
		return err
	}
	resp, err := st.do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return failure(resp)
	}
	return nil
}
