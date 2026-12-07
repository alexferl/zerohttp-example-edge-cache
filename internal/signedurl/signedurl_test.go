package signedurl

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/alexferl/zerohttp/zhtest"
)

var secret = []byte("test-secret")

func TestSignVerifyRoundTrip(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	signed, err := Sign("http://edge.example/asset?b=2&a=1", secret, now.Add(time.Minute))
	zhtest.AssertNoError(t, err)

	zhtest.AssertNoError(t, Verify(signed, secret, now))

	u, err := url.Parse(signed)
	zhtest.AssertNoError(t, err)
	zhtest.AssertNotEmpty(t, u.Query().Get(DefaultSignatureParam))
	zhtest.AssertEqual(t, "1800000060", u.Query().Get(DefaultExpiresParam))
}

func TestVerifyRejects(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	signed, err := Sign("http://edge.example/asset", secret, now.Add(time.Minute))
	zhtest.AssertNoError(t, err)

	u, err := url.Parse(signed)
	zhtest.AssertNoError(t, err)

	tests := []struct {
		name   string
		mutate func(*url.URL)
		want   error
	}{
		{
			name: "expired",
			mutate: func(u *url.URL) {
				u.RawQuery = DefaultExpiresParam + "=1799999999&" + DefaultSignatureParam + "=" + u.Query().Get(DefaultSignatureParam)
			},
			want: ErrExpired,
		},
		{
			name: "missing sig",
			mutate: func(u *url.URL) {
				q := u.Query()
				q.Del(DefaultSignatureParam)
				u.RawQuery = q.Encode()
			},
			want: ErrMissing,
		},
		{
			name: "tampered path",
			mutate: func(u *url.URL) {
				u.Path = "/other"
			},
			want: ErrInvalid,
		},
		{
			name: "tampered query",
			mutate: func(u *url.URL) {
				q := u.Query()
				q.Set("a", "1")
				u.RawQuery = q.Encode()
			},
			want: ErrInvalid,
		},
		{
			name: "bad expiry",
			mutate: func(u *url.URL) {
				q := u.Query()
				q.Set(DefaultExpiresParam, "not-a-number")
				u.RawQuery = q.Encode()
			},
			want: ErrInvalid,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clone := *u
			tt.mutate(&clone)
			zhtest.AssertErrorIs(t, Verify(clone.String(), secret, now), tt.want)
		})
	}

	zhtest.AssertErrorIs(t, Verify(signed, []byte("wrong-secret"), now), ErrInvalid)
}

func TestMiddleware(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)

	var seenQuery string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
	})
	handler := New(Config{Enabled: true, Secret: secret, Now: func() time.Time { return now }})(next)

	signed, err := Sign("http://edge.example/asset?b=2&a=1", secret, now.Add(time.Minute))
	zhtest.AssertNoError(t, err)
	u, err := url.Parse(signed)
	zhtest.AssertNoError(t, err)

	req := httptest.NewRequest(http.MethodGet, u.String(), nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	zhtest.AssertEqual(t, http.StatusOK, rec.Code)
	// The signature parameters must not reach the cache or origin.
	zhtest.AssertEqual(t, "a=1&b=2", seenQuery)

	for _, target := range []string{
		"http://edge.example/asset",
		"http://edge.example/asset?" + DefaultExpiresParam + "=1800000060&" + DefaultSignatureParam + "=wrong",
		"http://edge.example/asset?" + DefaultExpiresParam + "=1&" + DefaultSignatureParam + "=wrong",
	} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		zhtest.AssertEqual(t, http.StatusForbidden, rec.Code)
	}
}

func TestMiddlewareDisabled(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := New(Config{Enabled: false})(next)

	req := httptest.NewRequest(http.MethodGet, "http://edge.example/asset", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	zhtest.AssertEqual(t, http.StatusOK, rec.Code)
}

func TestMiddlewareEnabledWithoutSecretFailsClosed(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := New(Config{Enabled: true})(next)

	req := httptest.NewRequest(http.MethodGet, "http://edge.example/asset", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	zhtest.AssertEqual(t, http.StatusForbidden, rec.Code)
}
