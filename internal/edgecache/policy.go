package edgecache

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alexferl/zerohttp/httpx"
	zhcache "github.com/alexferl/zerohttp/middleware/cache"
)

// directives is the subset of Cache-Control directives the edge understands.
// Pointers distinguish "not present" from an explicit zero value.
type directives struct {
	noStore              bool
	noCache              bool
	private              bool
	mustRevalidate       bool
	proxyRevalidate      bool
	immutable            bool
	onlyIfCached         bool
	maxAge               *time.Duration
	sMaxAge              *time.Duration
	staleWhileRevalidate *time.Duration
	staleIfError         *time.Duration
}

// Cache-Control directives that zerohttp's httpx does not define.
const (
	DirectiveSMaxAge              = "s-maxage"
	DirectiveProxyRevalidate      = "proxy-revalidate"
	DirectiveImmutable            = "immutable"
	DirectiveOnlyIfCached         = "only-if-cached"
	DirectiveStaleWhileRevalidate = "stale-while-revalidate"
	DirectiveStaleIfError         = "stale-if-error"
)

func parseCacheControl(values []string) directives {
	var d directives
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			name, arg, _ := strings.Cut(part, "=")
			name = strings.ToLower(strings.TrimSpace(name))
			arg = strings.Trim(strings.TrimSpace(arg), `"`)

			switch name {
			case httpx.CacheControlNoStore:
				d.noStore = true
			case httpx.CacheControlNoCache:
				d.noCache = true
			case httpx.CacheControlPrivate:
				d.private = true
			case httpx.CacheControlMustRevalidate:
				d.mustRevalidate = true
			case DirectiveProxyRevalidate:
				d.proxyRevalidate = true
			case DirectiveImmutable:
				d.immutable = true
			case DirectiveOnlyIfCached:
				d.onlyIfCached = true
			case httpx.CacheControlMaxAge:
				if seconds, ok := parseSeconds(arg); ok {
					d.maxAge = &seconds
				}
			case DirectiveSMaxAge:
				if seconds, ok := parseSeconds(arg); ok {
					d.sMaxAge = &seconds
				}
			case DirectiveStaleWhileRevalidate:
				if seconds, ok := parseSeconds(arg); ok {
					d.staleWhileRevalidate = &seconds
				}
			case DirectiveStaleIfError:
				if seconds, ok := parseSeconds(arg); ok {
					d.staleIfError = &seconds
				}
			}
		}
	}
	return d
}

func parseSeconds(value string) (time.Duration, bool) {
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(max(seconds, 0)) * time.Second, true
}

// freshnessLifetime returns how long a stored response stays fresh.
//
// Precedence follows RFC 9111 §4.2.1 for a shared cache: s-maxage, max-age,
// Expires relative to Date, and finally the configured default TTL (heuristic
// freshness). no-cache forces revalidation before every use.
func freshnessLifetime(headers http.Header, d directives, defaultTTL time.Duration, storedAt time.Time) time.Duration {
	if d.noCache {
		return 0
	}
	if d.sMaxAge != nil {
		return *d.sMaxAge
	}
	if d.maxAge != nil {
		return *d.maxAge
	}
	if expires := headers.Get(httpx.HeaderExpires); expires != "" {
		expiresAt, err := http.ParseTime(expires)
		if err != nil {
			// An invalid Expires value means "already expired".
			return 0
		}
		date := storedAt
		if dateAt, err := http.ParseTime(headers.Get(httpx.HeaderDate)); err == nil {
			date = dateAt
		}
		if expiresAt.After(date) {
			return expiresAt.Sub(date)
		}
		return 0
	}
	return defaultTTL
}

// storableTTL returns how long the entry must be kept to serve it fresh and,
// when allowed, stale. A zero return means the response is not worth storing.
func storableTTL(fresh time.Duration, d directives, hasValidators bool, defaultTTL time.Duration) time.Duration {
	stale := time.Duration(0)
	if !d.mustRevalidate && !d.proxyRevalidate && !d.noCache {
		if d.staleWhileRevalidate != nil {
			stale = max(stale, *d.staleWhileRevalidate)
		}
		if d.staleIfError != nil {
			stale = max(stale, *d.staleIfError)
		}
	}

	ttl := fresh + stale
	if ttl <= 0 && hasValidators {
		// Keep entries that can be revalidated even when they are never fresh.
		ttl = max(defaultTTL, time.Second)
	}
	return ttl
}

// statusCacheable reports whether a response status may be stored. Statuses
// outside the heuristically cacheable set require explicit freshness.
func statusCacheable(status int, d directives) bool {
	switch status {
	case http.StatusOK, // 200
		http.StatusNonAuthoritativeInfo, // 203
		http.StatusNoContent,            // 204
		http.StatusMultipleChoices,      // 300
		http.StatusMovedPermanently,     // 301
		http.StatusPermanentRedirect,    // 308
		http.StatusNotFound,             // 404
		http.StatusMethodNotAllowed,     // 405
		http.StatusGone,                 // 410
		http.StatusRequestURITooLong,    // 414
		http.StatusNotImplemented:       // 501
		return true
	case http.StatusFound, http.StatusTemporaryRedirect: // 302, 307
		return d.maxAge != nil || d.sMaxAge != nil
	default:
		return false
	}
}

// responseStorable reports whether a fetched response may enter the shared
// cache. Authenticated requests never reach this point; cookies and explicit
// origin opt-outs are rejected here.
func responseStorable(status int, headers http.Header) bool {
	if len(headers.Values(httpx.HeaderSetCookie)) > 0 {
		return false
	}
	d := parseCacheControl(headers.Values(httpx.HeaderCacheControl))
	if d.noStore || d.private {
		return false
	}
	if _, star := parseVary(headers.Values(httpx.HeaderVary)); star {
		return false
	}
	return statusCacheable(status, d)
}

// parseVary returns the canonical header names listed in Vary. The second
// return value reports Vary: *.
func parseVary(values []string) ([]string, bool) {
	var fields []string
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			field := strings.TrimSpace(part)
			if field == "" {
				continue
			}
			if field == "*" {
				return nil, true
			}
			field = http.CanonicalHeaderKey(field)
			if !slices.Contains(fields, field) {
				fields = append(fields, field)
			}
		}
	}
	return fields, false
}

// unionFields merges header name lists, preserving order and removing
// duplicates.
func unionFields(lists ...[]string) []string {
	var out []string
	for _, list := range lists {
		for _, field := range list {
			field = http.CanonicalHeaderKey(field)
			if field == "" {
				continue
			}
			if !slices.Contains(out, field) {
				out = append(out, field)
			}
		}
	}
	return out
}

// currentAge computes the response's current age per RFC 9111 §4.2.3,
// combining the origin's Age and Date headers with time spent in the cache.
func currentAge(record zhcache.Record, now time.Time) time.Duration {
	if record.StoredAt.IsZero() {
		return 0
	}
	headers := http.Header(record.Headers)

	initial := time.Duration(0)
	if date, err := http.ParseTime(headers.Get(httpx.HeaderDate)); err == nil {
		initial = max(initial, record.StoredAt.Sub(date))
	}
	if seconds, err := strconv.ParseInt(strings.TrimSpace(headers.Get(httpx.HeaderAge)), 10, 64); err == nil {
		initial = max(initial, time.Duration(seconds)*time.Second)
	}
	initial += max(now.Sub(record.StoredAt), 0)
	return max(initial, 0)
}

func recordETag(record zhcache.Record) string {
	if record.ETag != "" {
		return record.ETag
	}
	return http.Header(record.Headers).Get(httpx.HeaderETag)
}

func recordLastModified(record zhcache.Record) time.Time {
	if !record.LastModified.IsZero() {
		return record.LastModified
	}
	return lastModifiedFrom(http.Header(record.Headers))
}

func lastModifiedFrom(headers http.Header) time.Time {
	value := headers.Get(httpx.HeaderLastModified)
	if value == "" {
		return time.Time{}
	}
	t, err := http.ParseTime(value)
	if err != nil {
		return time.Time{}
	}
	return t
}

func hasValidators(record zhcache.Record) bool {
	return recordETag(record) != "" || !recordLastModified(record).IsZero()
}

// conditionalNotModified evaluates the client's conditional request against a
// stored response. If-None-Match takes precedence over If-Modified-Since.
func conditionalNotModified(r *http.Request, record zhcache.Record) bool {
	if inm := r.Header.Get(httpx.HeaderIfNoneMatch); inm != "" {
		return etagMatches(inm, recordETag(record))
	}

	ims := r.Header.Get(httpx.HeaderIfModifiedSince)
	if ims == "" {
		return false
	}
	lastModified := recordLastModified(record)
	if lastModified.IsZero() {
		return false
	}
	since, err := http.ParseTime(ims)
	if err != nil {
		return false
	}
	return !lastModified.Truncate(time.Second).After(since)
}

// etagMatches performs the weak comparison required for If-None-Match.
func etagMatches(ifNoneMatch, etag string) bool {
	if etag == "" {
		return false
	}
	for _, candidate := range strings.Split(ifNoneMatch, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" {
			return true
		}
		if strings.TrimPrefix(candidate, "W/") == strings.TrimPrefix(etag, "W/") {
			return true
		}
	}
	return false
}

// staleWithin reports whether age is between freshness and freshness+window.
func staleWithin(window *time.Duration, age, freshness time.Duration) bool {
	if window == nil {
		return false
	}
	return age >= freshness && age-freshness <= *window
}
