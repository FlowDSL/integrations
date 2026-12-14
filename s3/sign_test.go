package s3

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The examples in Amazon's Signature Version 4 documentation for S3
// (sig-v4-header-based-auth.html, "Examples: Signature Calculations").
func TestSignMatchesAWSExamples(t *testing.T) {
	const (
		access = "AKIAIOSFODNN7EXAMPLE"
		secret = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	)
	at := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name, path, query, rng, want string
	}{
		{"GET object", "/test.txt", "", "bytes=0-9", "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"},
		{"GET bucket (list objects)", "/", "max-keys=2&prefix=J", "", "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"},
	}
	for _, c := range cases {
		u := &url.URL{Scheme: "https", Host: "examplebucket.s3.amazonaws.com", Path: c.path, RawQuery: c.query}
		r, _ := http.NewRequest(http.MethodGet, u.String(), nil)
		if c.rng != "" {
			r.Header.Set("Range", c.rng)
		}
		sign(r, access, secret, "us-east-1", emptySHA256, at)
		got := r.Header.Get("Authorization")
		if !strings.HasSuffix(got, "Signature="+c.want) {
			t.Errorf("%s: Authorization = %s, want signature %s", c.name, got, c.want)
		}
	}
}

func TestEscape(t *testing.T) {
	if got := escape("a b/ü+c~_-.", true); got != "a%20b/%C3%BC%2Bc~_-." {
		t.Errorf("escape = %q", got)
	}
	if got := escape("a/b", false); got != "a%2Fb" {
		t.Errorf("escape = %q", got)
	}
}
