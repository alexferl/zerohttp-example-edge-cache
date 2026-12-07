package edgecache

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alexferl/zerohttp/httpx"
	zhcache "github.com/alexferl/zerohttp/middleware/cache"
	"github.com/alexferl/zerohttp/zhtest"
)

func TestParseCacheControl(t *testing.T) {
	d := parseCacheControl([]string{
		httpx.CacheControlPublic + ", " + httpx.CacheControlMaxAge + `=30, S-MaxAge="60"`,
		DirectiveStaleWhileRevalidate + "=10, " + DirectiveStaleIfError + "=20, " + httpx.CacheControlMustRevalidate,
		httpx.CacheControlNoStore + ", " + httpx.CacheControlNoCache + ", " + httpx.CacheControlPrivate +
			", " + DirectiveProxyRevalidate + ", " + DirectiveImmutable + ", " + DirectiveOnlyIfCached,
		httpx.CacheControlMaxAge + "=not-a-number",
	})

	zhtest.AssertTrue(t, d.noStore)
	zhtest.AssertTrue(t, d.noCache)
	zhtest.AssertTrue(t, d.private)
	zhtest.AssertTrue(t, d.mustRevalidate)
	zhtest.AssertTrue(t, d.proxyRevalidate)
	zhtest.AssertTrue(t, d.immutable)
	zhtest.AssertTrue(t, d.onlyIfCached)
	zhtest.AssertNotNil(t, d.maxAge)
	zhtest.AssertEqual(t, 30*time.Second, *d.maxAge)
	zhtest.AssertNotNil(t, d.sMaxAge)
	zhtest.AssertEqual(t, 60*time.Second, *d.sMaxAge)
	zhtest.AssertNotNil(t, d.staleWhileRevalidate)
	zhtest.AssertEqual(t, 10*time.Second, *d.staleWhileRevalidate)
	zhtest.AssertNotNil(t, d.staleIfError)
	zhtest.AssertEqual(t, 20*time.Second, *d.staleIfError)
}

func TestParseCacheControlDefaults(t *testing.T) {
	d := parseCacheControl(nil)
	zhtest.AssertFalse(t, d.noStore)
	zhtest.AssertNil(t, d.maxAge)
	zhtest.AssertNil(t, d.sMaxAge)
	zhtest.AssertNil(t, d.staleWhileRevalidate)
	zhtest.AssertNil(t, d.staleIfError)

	d = parseCacheControl([]string{httpx.CacheControlMaxAge + "=-5"})
	zhtest.AssertNotNil(t, d.maxAge)
	zhtest.AssertEqual(t, time.Duration(0), *d.maxAge)
}

func TestFreshnessLifetime(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	defaultTTL := time.Minute

	tests := []struct {
		name       string
		headers    http.Header
		directives directives
		want       time.Duration
	}{
		{
			name:    "default when nothing is present",
			headers: http.Header{},
			want:    defaultTTL,
		},
		{
			name: "s-maxage wins",
			headers: http.Header{
				httpx.HeaderCacheControl: {
					httpx.CacheControlPublic + ", " + httpx.CacheControlMaxAge + "=10, " + DirectiveSMaxAge + "=30",
				},
			},
			want: 30 * time.Second,
		},
		{
			name: "max-age",
			headers: http.Header{
				httpx.HeaderCacheControl: {httpx.CacheControlPublic + ", " + httpx.CacheControlMaxAge + "=15"},
			},
			want: 15 * time.Second,
		},
		{
			name:       "no-cache forces revalidation",
			directives: directives{noCache: true},
			want:       0,
		},
		{
			name: "expires relative to date",
			headers: http.Header{
				httpx.HeaderDate:    {now.Format(http.TimeFormat)},
				httpx.HeaderExpires: {now.Add(45 * time.Second).Format(http.TimeFormat)},
			},
			want: 45 * time.Second,
		},
		{
			name: "expired expires",
			headers: http.Header{
				httpx.HeaderDate:    {now.Format(http.TimeFormat)},
				httpx.HeaderExpires: {now.Add(-45 * time.Second).Format(http.TimeFormat)},
			},
			want: 0,
		},
		{
			name:    "invalid expires means expired",
			headers: http.Header{httpx.HeaderExpires: {"not a date"}},
			want:    0,
		},
		{
			name: "expires without date uses storedAt",
			headers: http.Header{
				httpx.HeaderExpires: {now.Add(45 * time.Second).Format(http.TimeFormat)},
			},
			want: 45 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := tt.directives
			if len(tt.headers) > 0 {
				d = parseCacheControl(tt.headers.Values(httpx.HeaderCacheControl))
			}
			got := freshnessLifetime(tt.headers, d, defaultTTL, now)
			zhtest.AssertEqual(t, tt.want, got)
		})
	}
}

func TestStorableTTL(t *testing.T) {
	second := time.Second
	ttl := func(d directives, fresh time.Duration, validators bool) time.Duration {
		return storableTTL(fresh, d, validators, time.Minute)
	}

	zhtest.AssertEqual(t, 60*second, ttl(directives{}, time.Minute, false))
	zhtest.AssertEqual(t, time.Duration(0), ttl(directives{}, 0, false))
	zhtest.AssertEqual(t, 60*second, ttl(directives{}, 0, true))

	swr := 30 * second
	zhtest.AssertEqual(t, 90*second, ttl(directives{staleWhileRevalidate: &swr}, time.Minute, false))

	sie := 45 * second
	zhtest.AssertEqual(t, 105*second, ttl(directives{staleIfError: &sie}, time.Minute, false))

	// Both stale windows run from the same instant; keep the larger.
	zhtest.AssertEqual(t, 105*second, ttl(directives{
		staleWhileRevalidate: &swr,
		staleIfError:         &sie,
	}, time.Minute, false))

	// must-revalidate forbids serving stale.
	zhtest.AssertEqual(t, 60*second, ttl(directives{
		mustRevalidate:       true,
		staleWhileRevalidate: &swr,
		staleIfError:         &sie,
	}, time.Minute, false))
}

func TestStatusCacheable(t *testing.T) {
	zhtest.AssertTrue(t, statusCacheable(http.StatusOK, directives{}))
	zhtest.AssertTrue(t, statusCacheable(http.StatusNotFound, directives{}))
	zhtest.AssertTrue(t, statusCacheable(http.StatusPermanentRedirect, directives{}))
	zhtest.AssertFalse(t, statusCacheable(http.StatusInternalServerError, directives{}))
	zhtest.AssertFalse(t, statusCacheable(http.StatusFound, directives{}))
	zhtest.AssertFalse(t, statusCacheable(http.StatusTemporaryRedirect, directives{}))

	maxAge := time.Minute
	zhtest.AssertTrue(t, statusCacheable(http.StatusFound, directives{maxAge: &maxAge}))
	zhtest.AssertTrue(t, statusCacheable(http.StatusTemporaryRedirect, directives{maxAge: &maxAge}))
}

func TestCurrentAge(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	record := zhcache.Record{
		StoredAt: now.Add(-5 * time.Second),
		Headers: http.Header{
			httpx.HeaderDate: {now.Add(-10 * time.Second).Format(http.TimeFormat)},
		},
	}
	zhtest.AssertEqual(t, 10*time.Second, currentAge(record, now))

	http.Header(record.Headers).Set(httpx.HeaderAge, "30")
	zhtest.AssertEqual(t, 35*time.Second, currentAge(record, now))

	zhtest.AssertEqual(t, time.Duration(0), currentAge(zhcache.Record{}, now))
}

func TestETagMatches(t *testing.T) {
	tests := []struct {
		inm  string
		etag string
		want bool
	}{
		{`"v1"`, `"v1"`, true},
		{`W/"v1"`, `"v1"`, true},
		{`"v1"`, `W/"v1"`, true},
		{`"other", "v1"`, `"v1"`, true},
		{`*`, `"v1"`, true},
		{`"other"`, `"v1"`, false},
		{`"v1"`, "", false},
	}
	for _, tt := range tests {
		zhtest.AssertEqual(t, tt.want, etagMatches(tt.inm, tt.etag))
	}
}

func TestConditionalNotModified(t *testing.T) {
	record := zhcache.Record{
		Headers: http.Header{
			http.CanonicalHeaderKey(httpx.HeaderETag): {`"v1"`},
			httpx.HeaderLastModified:                  {"Mon, 01 Jan 2024 00:00:00 GMT"},
		},
	}

	r, err := http.NewRequest(http.MethodGet, "http://example.com/", nil)
	zhtest.AssertNoError(t, err)
	zhtest.AssertFalse(t, conditionalNotModified(r, record))

	r.Header.Set(httpx.HeaderIfNoneMatch, `"v1"`)
	zhtest.AssertTrue(t, conditionalNotModified(r, record))

	r.Header.Set(httpx.HeaderIfModifiedSince, "Mon, 01 Jan 2024 00:00:00 GMT")
	// If-None-Match takes precedence and still matches.
	zhtest.AssertTrue(t, conditionalNotModified(r, record))

	r.Header.Del(httpx.HeaderIfNoneMatch)
	zhtest.AssertTrue(t, conditionalNotModified(r, record))

	r.Header.Set(httpx.HeaderIfModifiedSince, "Sun, 31 Dec 2023 00:00:00 GMT")
	zhtest.AssertFalse(t, conditionalNotModified(r, record))
}

func TestParseVary(t *testing.T) {
	fields, star := parseVary([]string{
		httpx.HeaderAcceptLanguage + ", " + strings.ToLower(httpx.HeaderAcceptEncoding),
		httpx.HeaderAcceptLanguage,
	})
	zhtest.AssertFalse(t, star)
	zhtest.AssertEqual(t, []string{httpx.HeaderAcceptLanguage, httpx.HeaderAcceptEncoding}, fields)

	_, star = parseVary([]string{httpx.HeaderAcceptLanguage + ", *"})
	zhtest.AssertTrue(t, star)
}

func TestUnionFields(t *testing.T) {
	zhtest.AssertEqual(t,
		[]string{httpx.HeaderAcceptEncoding, httpx.HeaderAcceptLanguage},
		unionFields([]string{httpx.HeaderAcceptEncoding}, []string{strings.ToLower(httpx.HeaderAcceptLanguage)}))
}
