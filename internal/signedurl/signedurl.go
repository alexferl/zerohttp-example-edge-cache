// Package signedurl validates HMAC-signed URLs at the edge. A signed URL
// carries an expiry and a signature over the path, the remaining query
// parameters, and the expiry. The edge strips both parameters before the
// request reaches the cache or the origin, so signatures do not fragment the
// cache.
package signedurl

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	DefaultSignatureParam = "sig"
	DefaultExpiresParam   = "exp"
)

var (
	ErrMissing = errors.New("signed URL is missing exp or sig")
	ErrExpired = errors.New("signed URL has expired")
	ErrInvalid = errors.New("signed URL signature is invalid")
)

// Config configures signed URL validation.
type Config struct {
	// Enabled requires every request to carry a valid signature.
	Enabled bool
	// Secret is the HMAC-SHA256 key. It must be non-empty when Enabled.
	Secret []byte
	// SignatureParam is the query parameter holding the signature.
	// Default: "sig".
	SignatureParam string
	// ExpiresParam is the query parameter holding the expiry (Unix seconds).
	// Default: "exp".
	ExpiresParam string
	// Now overrides the clock, for tests.
	Now func() time.Time
}

// New creates the signed URL validation middleware. Invalid or expired URLs
// receive 403 Forbidden.
func New(cfg Config) func(http.Handler) http.Handler {
	// Fail closed on a misconfiguration; config validation also rejects this.
	if cfg.Enabled && len(cfg.Secret) == 0 {
		return func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "forbidden", http.StatusForbidden)
			})
		}
	}

	sigParam := cfg.SignatureParam
	if sigParam == "" {
		sigParam = DefaultSignatureParam
	}
	expParam := cfg.ExpiresParam
	if expParam == "" {
		expParam = DefaultExpiresParam
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !cfg.Enabled {
				next.ServeHTTP(w, r)
				return
			}
			if err := verify(r.URL, cfg.Secret, now(), sigParam, expParam); err != nil {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}

			// Strip the signature so it does not reach the cache key or the origin.
			params := r.URL.Query()
			params.Del(sigParam)
			params.Del(expParam)
			r.URL.RawQuery = params.Encode()

			next.ServeHTTP(w, r)
		})
	}
}

// Sign returns rawURL with exp and sig query parameters appended.
func Sign(rawURL string, secret []byte, expires time.Time) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if u.Host == "" {
		return "", errors.New("signed URL must be absolute")
	}
	exp := strconv.FormatInt(expires.Unix(), 10)
	signature := compute(secret, payload(u, DefaultSignatureParam, DefaultExpiresParam, exp))

	params := u.Query()
	params.Set(DefaultExpiresParam, exp)
	params.Set(DefaultSignatureParam, signature)
	u.RawQuery = params.Encode()
	return u.String(), nil
}

// Verify checks a signed URL. It is used by tests and tooling; the middleware
// performs the same check without cloning the URL.
func Verify(rawURL string, secret []byte, now time.Time) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	return verify(u, secret, now, DefaultSignatureParam, DefaultExpiresParam)
}

func verify(u *url.URL, secret []byte, now time.Time, sigParam, expParam string) error {
	params := u.Query()
	expValue := params.Get(expParam)
	signature := params.Get(sigParam)
	if expValue == "" || signature == "" {
		return ErrMissing
	}

	expires, err := strconv.ParseInt(expValue, 10, 64)
	if err != nil {
		return ErrInvalid
	}
	if now.Unix() > expires {
		return ErrExpired
	}

	expected := compute(secret, payload(u, sigParam, expParam, expValue))
	if !hmac.Equal([]byte(expected), []byte(signature)) {
		return ErrInvalid
	}
	return nil
}

// payload is the canonical string that is signed. Query parameters are
// sorted by url.Values.Encode, so parameter order does not matter.
func payload(u *url.URL, sigParam, expParam, exp string) string {
	params := u.Query()
	params.Del(sigParam)
	params.Del(expParam)
	return u.EscapedPath() + "?" + params.Encode() + "|" + exp
}

func compute(secret []byte, payload string) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
