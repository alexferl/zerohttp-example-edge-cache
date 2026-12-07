package edgecache

import (
	"net/http"
	"strings"
	"time"

	"github.com/alexferl/zerohttp/httpx"
	zhcache "github.com/alexferl/zerohttp/middleware/cache"
)

// statusCacheable reports whether a response status may be stored. Statuses
// outside the heuristically cacheable set require explicit freshness.
func statusCacheable(status int, d zhcache.Directives) bool {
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
		return d.MaxAge != nil || d.SMaxAge != nil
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
	d := zhcache.ParseCacheControl(headers.Values(httpx.HeaderCacheControl))
	if d.NoStore || d.Private {
		return false
	}
	if _, star := zhcache.ParseVary(headers.Values(httpx.HeaderVary)); star {
		return false
	}
	return statusCacheable(status, d)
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
