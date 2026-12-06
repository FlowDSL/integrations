package oauth

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // x5t is defined as a SHA-1 thumbprint (RFC 7515 §4.1.7); not used for security
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"time"
)

// ClientAuth authenticates the client at the token endpoint by adding its
// parameters to the form. Implement it for other methods (mTLS, a key in a
// cloud KMS, a federated workload token).
type ClientAuth interface {
	Apply(form url.Values, tokenURL string, now time.Time) error
}

// ClientSecret authenticates with a shared secret (client_secret_post).
// Fine for development; production should prefer Certificate.
type ClientSecret string

func (s ClientSecret) Apply(form url.Values, _ string, _ time.Time) error {
	if s == "" {
		return errors.New("empty client secret")
	}
	form.Set("client_secret", string(s))
	return nil
}

// Certificate authenticates with a JWT client assertion signed by the
// client's private key (private_key_jwt, RFC 7523). Only the certificate is
// registered with the provider; the key stays with the host. This is
// Microsoft's "certificate credential".
type Certificate struct {
	Key  *rsa.PrivateKey
	Cert *x509.Certificate
	// Lifetime of each assertion. Defaults to 5 minutes.
	Lifetime time.Duration
}

// LoadCertificate reads a PEM certificate and its PEM private key (PKCS#1 or
// PKCS#8, RSA).
func LoadCertificate(certPEM, keyPEM []byte) (*Certificate, error) {
	cb, _ := pem.Decode(certPEM)
	if cb == nil || cb.Type != "CERTIFICATE" {
		return nil, errors.New("oauth: no PEM certificate")
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, fmt.Errorf("oauth: certificate: %w", err)
	}
	kb, _ := pem.Decode(keyPEM)
	if kb == nil {
		return nil, errors.New("oauth: no PEM private key")
	}
	var key *rsa.PrivateKey
	if k, err := x509.ParsePKCS1PrivateKey(kb.Bytes); err == nil {
		key = k
	} else if k8, err := x509.ParsePKCS8PrivateKey(kb.Bytes); err == nil {
		rk, ok := k8.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("oauth: private key is not RSA")
		}
		key = rk
	} else {
		return nil, fmt.Errorf("oauth: private key: %w", err)
	}
	pub, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok || pub.N.Cmp(key.N) != 0 {
		return nil, errors.New("oauth: private key does not match the certificate")
	}
	return &Certificate{Key: key, Cert: cert}, nil
}

// Thumbprint is the certificate's SHA-1 thumbprint in hex, as the Entra
// portal shows it.
func (c *Certificate) Thumbprint() string {
	sum := sha1.Sum(c.Cert.Raw) //nolint:gosec // identifier, not security
	return fmt.Sprintf("%X", sum)
}

func (c *Certificate) Apply(form url.Values, tokenURL string, now time.Time) error {
	if c == nil || c.Key == nil || c.Cert == nil {
		return errors.New("certificate and key are required")
	}
	assertion, err := c.assertion(form.Get("client_id"), tokenURL, now)
	if err != nil {
		return err
	}
	form.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
	form.Set("client_assertion", assertion)
	return nil
}

func (c *Certificate) assertion(clientID, tokenURL string, now time.Time) (string, error) {
	if clientID == "" {
		return "", errors.New("client_id is required for a client assertion")
	}
	life := c.Lifetime
	if life <= 0 {
		life = 5 * time.Minute
	}
	s1 := sha1.Sum(c.Cert.Raw) //nolint:gosec // x5t identifier
	s256 := sha256.Sum256(c.Cert.Raw)
	header := map[string]string{
		"alg":      "RS256",
		"typ":      "JWT",
		"x5t":      base64.RawURLEncoding.EncodeToString(s1[:]),
		"x5t#S256": base64.RawURLEncoding.EncodeToString(s256[:]),
	}
	jti, err := random(16)
	if err != nil {
		return "", err
	}
	claims := map[string]any{
		"aud": tokenURL,
		"iss": clientID,
		"sub": clientID,
		"jti": jti,
		"nbf": now.Unix(),
		"iat": now.Unix(),
		"exp": now.Add(life).Unix(),
	}
	h, _ := json.Marshal(header)
	p, _ := json.Marshal(claims)
	signing := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, c.Key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign client assertion: %w", err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}
