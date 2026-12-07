package edgecache

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/alexferl/zerohttp/httpx"
	zhcache "github.com/alexferl/zerohttp/middleware/cache"
)

const (
	// keySeparator is an ASCII unit separator; it cannot appear in a URL or a
	// header value, so cache keys stay unambiguous.
	keySeparator = "\x1f"
	metaSuffix   = "\x1fmeta"

	// metaVaryHeader and metaGenerationHeader are internal fields stored in
	// the meta record. They are not replayed to clients.
	metaVaryHeader       = httpx.HeaderVary
	metaGenerationHeader = "X-Edge-Generation"

	// metaTTL keeps URL metadata (origin Vary and the generation token)
	// around far longer than any object.
	metaTTL = 24 * time.Hour
)

// urlKeyFor identifies the resource being requested. Only GET responses are
// cached; HEAD shares GET entries and unsafe methods invalidate the GET
// representation.
func urlKeyFor(r *http.Request) string {
	return urlKey(r.Host, r.URL.EscapedPath(), r.URL.RawQuery)
}

func urlKey(host, path, rawQuery string) string {
	var b strings.Builder
	b.WriteString(strings.ToLower(host))
	b.WriteByte(keySeparator[0])
	b.WriteString(http.MethodGet)
	b.WriteByte(keySeparator[0])
	b.WriteString(path)
	b.WriteByte(keySeparator[0])
	b.WriteString(rawQuery)
	return b.String()
}

func metaKeyFor(r *http.Request) string {
	return urlKeyFor(r) + metaSuffix
}

func metaKeyForURL(u *url.URL) string {
	return urlKey(u.Host, u.EscapedPath(), u.RawQuery) + metaSuffix
}

// variantKey includes the generation token (which changes when the resource
// is invalidated) and the request headers named by the configured and origin
// Vary lists.
func variantKey(urlKey, generation string, vary []string, r *http.Request) string {
	var b strings.Builder
	b.WriteString(urlKey)
	b.WriteByte(keySeparator[0])
	b.WriteString(generation)
	for _, name := range vary {
		b.WriteByte(keySeparator[0])
		b.WriteString(http.CanonicalHeaderKey(name))
		b.WriteByte('=')
		b.WriteString(varyValue(r, name))
	}
	return b.String()
}

// varyValue returns the request value for a Vary header. Accept-Encoding is
// normalized (lowercased, sorted, deduplicated) so parameter order does not
// fragment the cache.
func varyValue(r *http.Request, name string) string {
	value := r.Header.Get(name)
	if http.CanonicalHeaderKey(name) == httpx.HeaderAcceptEncoding {
		return normalizeAcceptEncoding(value)
	}
	return value
}

func normalizeAcceptEncoding(value string) string {
	if value == "" {
		return ""
	}
	parts := make([]string, 0, len(value))
	for _, part := range strings.Split(value, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if part != "" {
			parts = append(parts, part)
		}
	}
	slices.Sort(parts)
	return strings.Join(slices.Compact(parts), ",")
}

func metaRecord(vary []string, generation string) zhcache.Record {
	headers := make(http.Header, 2)
	headers.Set(metaVaryHeader, strings.Join(vary, ", "))
	if generation != "" {
		headers.Set(metaGenerationHeader, generation)
	}
	return zhcache.Record{Headers: headers, StoredAt: time.Now()}
}

func metaGeneration(record zhcache.Record) string {
	return http.Header(record.Headers).Get(metaGenerationHeader)
}

func metaVary(record zhcache.Record) []string {
	fields, star := zhcache.ParseVary(http.Header(record.Headers).Values(metaVaryHeader))
	if star {
		return nil
	}
	return fields
}
