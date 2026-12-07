package edgecache

import (
	"net/http"
	"slices"
	"strings"

	"github.com/alexferl/zerohttp/httpx"
	zhcache "github.com/alexferl/zerohttp/middleware/cache"
)

func skipHopByHop(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case httpx.HeaderConnection, httpx.HeaderKeepAlive, httpx.HeaderProxyAuthenticate,
		httpx.HeaderProxyAuthorization, httpx.HeaderTE, httpx.HeaderTrailer,
		httpx.HeaderTransferEncoding, httpx.HeaderUpgrade:
		return true
	}
	return false
}

// skipStoredHeader drops headers that must never be stored or replayed:
// hop-by-hop fields, cookies, and diagnostics.
func skipStoredHeader(name, statusHeader string) bool {
	if name == "" {
		return true
	}
	if statusHeader != "" && strings.EqualFold(name, statusHeader) {
		return true
	}
	if skipHopByHop(name) {
		return true
	}
	return strings.EqualFold(name, httpx.HeaderSetCookie)
}

// skipReplayHeader drops stored headers that the edge recomputes on replay.
func skipReplayHeader(name, statusHeader string) bool {
	if skipStoredHeader(name, statusHeader) {
		return true
	}
	return strings.EqualFold(name, httpx.HeaderAge)
}

func filterStoredHeaders(headers http.Header, statusHeader string) http.Header {
	out := make(http.Header, len(headers))
	for key, values := range headers {
		if skipStoredHeader(key, statusHeader) {
			continue
		}
		out[key] = slices.Clone(values)
	}
	return out
}

// mergeStoredHeaders applies headers from a 304 response to a stored record,
// as required by RFC 9111 §4.3.4.
func mergeStoredHeaders(dst, update http.Header, statusHeader string) {
	for key, values := range update {
		if skipStoredHeader(key, statusHeader) {
			continue
		}
		// The stored body is authoritative for its own framing.
		if strings.EqualFold(key, httpx.HeaderContentLength) {
			continue
		}
		dst[key] = slices.Clone(values)
	}
}

// mergeNotModified updates stored headers from a 304 response. Age is reset
// because the origin just confirmed the representation as current.
func mergeNotModified(stored, update http.Header, statusHeader string) http.Header {
	merged := cloneHeader(stored)
	merged.Del(httpx.HeaderAge)
	mergeStoredHeaders(merged, update, statusHeader)
	return merged
}

func cloneHeader(src http.Header) http.Header {
	out := make(http.Header, len(src))
	for key, values := range src {
		out[key] = slices.Clone(values)
	}
	return out
}

// hasContentEncoding reports whether a response carries a non-identity
// content coding.
func hasContentEncoding(headers http.Header) bool {
	value := strings.TrimSpace(headers.Get(httpx.HeaderContentEncoding))
	return value != "" && !strings.EqualFold(value, "identity")
}

// ensureVary adds field to the Vary header unless it is already listed (or the
// response varies on everything). It returns whether the header changed.
func ensureVary(headers http.Header, field string) bool {
	fields, star := zhcache.ParseVary(headers.Values(httpx.HeaderVary))
	if star || slices.Contains(fields, field) {
		return false
	}
	value := strings.Join(headers.Values(httpx.HeaderVary), ", ")
	if value = strings.TrimSpace(value); value != "" {
		value += ", "
	}
	headers.Set(httpx.HeaderVary, value+field)
	return true
}

func replaceHeaders(dst, src http.Header) {
	for key := range dst {
		delete(dst, key)
	}
	for key, values := range src {
		dst[key] = slices.Clone(values)
	}
}
