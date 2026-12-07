// Package edgecache implements the edge's HTTP cache layer. It deliberately
// owns the request/response policy rather than wrapping zerohttp's cache
// middleware, because an edge cache must follow the origin's Cache-Control
// semantics rather than a static TTL.
package edgecache

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alexferl/zerohttp/httpx"
	zl "github.com/alexferl/zerohttp/log"
	"github.com/alexferl/zerohttp/metrics"
	zhcache "github.com/alexferl/zerohttp/middleware/cache"
	"github.com/alexferl/zerohttp/trace"
)

// Request header names used by the policy.
const (
	headerAuthorization = httpx.HeaderAuthorization
	headerCacheControl  = httpx.HeaderCacheControl
	headerCookie        = httpx.HeaderCookie
	headerRange         = httpx.HeaderRange
	headerUpgrade       = httpx.HeaderUpgrade
)

// Cache status values used for metrics and span attributes. The HTTP header
// itself follows RFC 9211.
const (
	StatusHit         = httpx.XCacheHit
	StatusMiss        = httpx.XCacheMiss
	StatusBypass      = "BYPASS"
	StatusStale       = httpx.XCacheStale
	StatusRevalidated = "REVALIDATED"
)

const (
	// DefaultCacheStatusHeader is the RFC 9211 cache diagnostic header.
	DefaultCacheStatusHeader = "Cache-Status"
	cacheStatusName          = "edge-cache"
)

// Config configures the edge cache middleware.
type Config struct {
	// TTL is the default freshness lifetime for responses that do not carry
	// explicit freshness information (Cache-Control max-age/s-maxage or
	// Expires). It is also the revalidation horizon for entries that can be
	// validated but never served fresh.
	TTL time.Duration
	// MaxObjectBytes is the largest response body that may be stored.
	MaxObjectBytes int64
	// CacheStatusHeader is the response header that reports cache status.
	CacheStatusHeader string
	// CacheControl is the Cache-Control header used when the origin does not
	// provide one. When empty it is derived from TTL.
	CacheControl string
	// BypassRequestHeaders contains request headers that make a request
	// ineligible for the cache (for example Authorization and Cookie).
	BypassRequestHeaders []string
	// Vary contains request headers always included in the cache key, in
	// addition to the headers named by the origin's Vary response header.
	Vary []string
	// RefreshTimeout bounds background stale-while-revalidate refreshes.
	RefreshTimeout time.Duration
	// TagIndex records Surrogate-Key tags so they can be purged without
	// scanning the store. When nil, tags are ignored.
	TagIndex TagIndex
	// TagsHeader is the response header carrying space-separated tags.
	// Default: "Surrogate-Key".
	TagsHeader string
}

// Middleware is the edge cache middleware.
type Middleware struct {
	store      zhcache.Store
	cfg        Config
	refreshing sync.Map
}

// New creates the edge cache middleware.
func New(store zhcache.Store, cfg Config) func(http.Handler) http.Handler {
	return NewMiddleware(store, cfg).Handle
}

// NewMiddleware creates the edge cache middleware. The returned value can
// also purge entries at runtime.
func NewMiddleware(store zhcache.Store, cfg Config) *Middleware {
	if cfg.CacheStatusHeader == "" {
		cfg.CacheStatusHeader = DefaultCacheStatusHeader
	}
	if cfg.TTL <= 0 {
		cfg.TTL = time.Minute
	}
	if cfg.MaxObjectBytes <= 0 {
		cfg.MaxObjectBytes = 10 << 20
	}
	if cfg.RefreshTimeout <= 0 {
		cfg.RefreshTimeout = 30 * time.Second
	}
	if cfg.TagsHeader == "" {
		cfg.TagsHeader = DefaultTagsHeader
	}
	return &Middleware{store: store, cfg: cfg}
}

// Handle returns the middleware handler.
func (m *Middleware) Handle(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if invalidates(r.Method) {
			m.serveInvalidating(w, r, next)
			return
		}
		if !m.cacheableRequest(r) {
			m.setCacheStatus(w, formatCacheStatus("fwd=bypass"))
			m.record(r, StatusBypass)
			next.ServeHTTP(w, r)
			return
		}
		m.serveCacheable(w, r, next)
	})
}

// invalidates reports whether a method invalidates the target URI on success,
// as required for unsafe methods by RFC 9111 §4.4.
func invalidates(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

func (m *Middleware) cacheableRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if r.Header.Get(headerUpgrade) != "" || r.Header.Get(headerRange) != "" {
		return false
	}
	for _, header := range m.cfg.BypassRequestHeaders {
		if r.Header.Get(header) != "" {
			return false
		}
	}
	// A request no-store forbids reading or writing the cache. no-cache is
	// handled later as "revalidate before use".
	return !zhcache.ParseCacheControl(r.Header.Values(headerCacheControl)).NoStore
}

func (m *Middleware) serveCacheable(w http.ResponseWriter, r *http.Request, next http.Handler) {
	reqCC := zhcache.ParseCacheControl(r.Header.Values(headerCacheControl))
	forceRevalidate := reqCC.NoCache ||
		(reqCC.MaxAge != nil && *reqCC.MaxAge == 0) ||
		strings.EqualFold(strings.TrimSpace(r.Header.Get(httpx.HeaderPragma)), httpx.CacheControlNoCache)

	urlKey := urlKeyFor(r)
	metaKey := urlKey + metaSuffix
	gen, originVary := m.meta(r, metaKey)
	vary := zhcache.UnionFields(m.cfg.Vary, originVary)
	key := variantKey(urlKey, gen, vary, r)

	record, found, err := m.store.Get(r.Context(), key)
	if err != nil {
		zl.GetGlobalLogger().Error("edge cache get failed",
			zl.E(err), zl.F("method", r.Method), zl.F("path", r.URL.Path))
		found = false
	}

	now := time.Now()
	if found {
		headers := http.Header(record.Headers)
		d := zhcache.ParseCacheControl(headers.Values(headerCacheControl))
		age := zhcache.CurrentAge(record, now)
		freshness := d.FreshnessLifetime(headers, m.cfg.TTL, now)
		fresh := age < freshness

		if fresh && !forceRevalidate {
			m.serveRecord(w, r, record, StatusHit,
				formatCacheStatus("hit", ttlParam(freshness-age)), age)
			return
		}
		if reqCC.OnlyIfCached {
			m.gatewayTimeout(w, r)
			return
		}

		// Serve stale immediately while refreshing in the background.
		if !forceRevalidate && !fresh && !d.NoCache &&
			!d.MustRevalidate && !d.ProxyRevalidate &&
			staleWithin(d.StaleWhileRevalidate, age, freshness) {
			m.serveRecord(w, r, record, StatusStale,
				formatCacheStatus("hit", staleTTLParam(age-freshness), "detail=stale-while-revalidate"), age)
			m.refresh(next, urlKey, metaKey, gen, key, r, record)
			return
		}

		if hasValidators(record) {
			m.revalidate(w, r, next, urlKey, metaKey, gen, key, record, d, age, freshness, forceRevalidate)
			return
		}

		allowFallback := !forceRevalidate && !d.NoCache &&
			!d.MustRevalidate && !d.ProxyRevalidate &&
			staleWithin(d.StaleIfError, age, freshness)
		m.fetch(w, r, next, urlKey, metaKey, gen, &record, allowFallback)
		return
	}

	if reqCC.OnlyIfCached {
		m.gatewayTimeout(w, r)
		return
	}
	m.fetch(w, r, next, urlKey, metaKey, gen, nil, false)
}

func (m *Middleware) meta(r *http.Request, metaKey string) (string, []string) {
	record, found, err := m.store.Get(r.Context(), metaKey)
	if err != nil {
		zl.GetGlobalLogger().Error("edge cache meta get failed",
			zl.E(err), zl.F("path", r.URL.Path))
		return "", nil
	}
	if !found {
		return "", nil
	}
	return metaGeneration(record), metaVary(record)
}

// fetch sends a cache miss (or a stale entry without validators) to the
// origin. When allowFallback is set, a 5xx response may be replaced by stale.
func (m *Middleware) fetch(w http.ResponseWriter, r *http.Request, next http.Handler,
	urlKey, metaKey, gen string, stale *zhcache.Record, allowFallback bool,
) {
	m.setCacheStatus(w, formatCacheStatus("fwd=miss"))
	m.record(r, StatusMiss)
	rec := newRecorder(w, m.cfg.MaxObjectBytes, allowFallback)
	next.ServeHTTP(rec, r)
	response, committed := rec.finish()
	if committed {
		return
	}
	if allowFallback && stale != nil && response.ok && response.status >= http.StatusInternalServerError {
		rec.restoreHeaders()
		staleHeaders := http.Header(stale.Headers)
		staleD := zhcache.ParseCacheControl(staleHeaders.Values(headerCacheControl))
		now := time.Now()
		staleAge := zhcache.CurrentAge(*stale, now)
		staleFreshness := staleD.FreshnessLifetime(staleHeaders, m.cfg.TTL, now)
		m.serveRecord(w, r, *stale, StatusStale, formatCacheStatus(
			"fwd=stale",
			"fwd-status="+strconv.Itoa(response.status),
			staleTTLParam(staleAge-staleFreshness),
			"detail=stale-if-error",
		), staleAge)
		return
	}
	stored := false
	if response.ok && r.Method != http.MethodHead {
		_, stored = m.storeCaptured(r, &response, urlKey, metaKey, gen)
	}
	params := []string{"fwd=miss"}
	if response.ok {
		params = append(params, "fwd-status="+strconv.Itoa(response.status))
	}
	if stored {
		params = append(params, "stored")
	}
	m.writeCaptured(w, response, formatCacheStatus(params...))
}

// revalidate performs a conditional request using the stored validators and
// either refreshes the entry (304), replaces it (2xx), or falls back to stale
// (5xx within stale-if-error).
func (m *Middleware) revalidate(w http.ResponseWriter, r *http.Request, next http.Handler,
	urlKey, metaKey, gen, key string, record zhcache.Record, d zhcache.Directives,
	age, freshness time.Duration, force bool,
) {
	reason := "fwd=stale"
	if force {
		reason = "fwd=request"
	}
	m.setCacheStatus(w, formatCacheStatus(reason))

	req := r.Clone(r.Context())
	req.Method = http.MethodGet
	req.Body = nil
	req.Header.Del(httpx.HeaderIfNoneMatch)
	req.Header.Del(httpx.HeaderIfModifiedSince)
	if etag := recordETag(record); etag != "" {
		req.Header.Set(httpx.HeaderIfNoneMatch, etag)
	}
	if lastModified := recordLastModified(record); !lastModified.IsZero() {
		req.Header.Set(httpx.HeaderIfModifiedSince, lastModified.UTC().Format(http.TimeFormat))
	}

	rec := newRecorder(w, m.cfg.MaxObjectBytes, true)
	next.ServeHTTP(rec, req)
	response, committed := rec.finish()
	if committed || !response.ok {
		return
	}

	switch {
	case response.status == http.StatusNotModified:
		merged := mergeNotModified(http.Header(record.Headers), response.headers, m.cfg.CacheStatusHeader)
		if hasContentEncoding(merged) {
			ensureVary(merged, httpx.HeaderAcceptEncoding)
		}
		record.Headers = merged
		record.StoredAt = time.Now()
		record.ETag = merged.Get(httpx.HeaderETag)
		record.LastModified = lastModifiedFrom(merged)

		newD := zhcache.ParseCacheControl(merged.Values(headerCacheControl))
		_, varyStar := zhcache.ParseVary(merged.Values(httpx.HeaderVary))
		newFresh := newD.FreshnessLifetime(merged, m.cfg.TTL, record.StoredAt)
		remaining := max(newFresh-zhcache.CurrentAge(record, record.StoredAt), 0)
		switch {
		case newD.NoStore || newD.Private || varyStar:
			m.delete(r, key)
		default:
			if ttl := newD.StorableTTL(remaining, hasValidators(record), m.cfg.TTL); ttl > 0 {
				m.set(r, key, record, ttl)
			}
		}
		m.serveRecord(w, r, record, StatusRevalidated,
			formatCacheStatus(reason, "fwd-status=304", ttlParam(remaining)), zhcache.CurrentAge(record, time.Now()))

	case response.status >= http.StatusInternalServerError:
		if !force && !d.NoCache && !d.MustRevalidate && !d.ProxyRevalidate &&
			staleWithin(d.StaleIfError, age, freshness) {
			rec.restoreHeaders()
			staleAge := zhcache.CurrentAge(record, time.Now())
			m.serveRecord(w, r, record, StatusStale, formatCacheStatus(
				reason,
				"fwd-status="+strconv.Itoa(response.status),
				staleTTLParam(staleAge-freshness),
				"detail=stale-if-error",
			), staleAge)
			return
		}
		m.record(r, StatusMiss)
		m.writeCaptured(w, response, formatCacheStatus(
			reason, "fwd-status="+strconv.Itoa(response.status)))

	default:
		_, stored := m.storeCaptured(r, &response, urlKey, metaKey, gen)
		if !stored {
			// The origin says this replacement is not cacheable; drop the
			// stale entry so it cannot be served again.
			m.delete(r, key)
		}
		params := []string{reason, "fwd-status=" + strconv.Itoa(response.status)}
		if stored {
			params = append(params, "stored")
		}
		m.record(r, StatusMiss)
		m.writeCaptured(w, response, formatCacheStatus(params...))
	}
}

// refresh revalidates or refetches a stale entry in the background. At most
// one refresh per cache key runs at a time.
func (m *Middleware) refresh(next http.Handler, urlKey, metaKey, gen, key string,
	r *http.Request, record zhcache.Record,
) {
	if _, loaded := m.refreshing.LoadOrStore(key, struct{}{}); loaded {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), m.cfg.RefreshTimeout)
	req := r.Clone(ctx)
	req.Method = http.MethodGet
	req.Body = nil
	req.Header.Del(httpx.HeaderIfNoneMatch)
	req.Header.Del(httpx.HeaderIfModifiedSince)
	if etag := recordETag(record); etag != "" {
		req.Header.Set(httpx.HeaderIfNoneMatch, etag)
	}
	if lastModified := recordLastModified(record); !lastModified.IsZero() {
		req.Header.Set(httpx.HeaderIfModifiedSince, lastModified.UTC().Format(http.TimeFormat))
	}

	go func() {
		defer m.refreshing.Delete(key)
		defer cancel()

		rec := newRecorder(nil, m.cfg.MaxObjectBytes, true)
		next.ServeHTTP(rec, req)
		response, _ := rec.finish()
		if !response.ok {
			return
		}

		switch {
		case response.status == http.StatusNotModified:
			merged := mergeNotModified(http.Header(record.Headers), response.headers, m.cfg.CacheStatusHeader)
			if hasContentEncoding(merged) {
				ensureVary(merged, httpx.HeaderAcceptEncoding)
			}
			record.Headers = merged
			record.StoredAt = time.Now()
			record.ETag = merged.Get(httpx.HeaderETag)
			record.LastModified = lastModifiedFrom(merged)

			newD := zhcache.ParseCacheControl(merged.Values(headerCacheControl))
			_, varyStar := zhcache.ParseVary(merged.Values(httpx.HeaderVary))
			newFresh := newD.FreshnessLifetime(merged, m.cfg.TTL, record.StoredAt)
			remaining := max(newFresh-zhcache.CurrentAge(record, record.StoredAt), 0)
			switch {
			case newD.NoStore || newD.Private || varyStar:
				m.delete(req, key)
			default:
				if ttl := newD.StorableTTL(remaining, hasValidators(record), m.cfg.TTL); ttl > 0 {
					m.set(req, key, record, ttl)
				}
			}
		case response.status >= http.StatusInternalServerError:
			// Keep the stale entry; stale-if-error may still serve it.
		default:
			if _, stored := m.storeCaptured(req, &response, urlKey, metaKey, gen); !stored {
				m.delete(req, key)
			}
		}
	}()
}

func (m *Middleware) serveRecord(w http.ResponseWriter, r *http.Request,
	record zhcache.Record, outcome, statusValue string, age time.Duration,
) {
	m.setCacheStatus(w, statusValue)
	m.record(r, outcome)

	headers := http.Header(record.Headers)
	notModified := conditionalNotModified(r, record)

	for key, values := range headers {
		if skipReplayHeader(key, m.cfg.CacheStatusHeader) {
			continue
		}
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	if headers.Get(headerCacheControl) == "" && headers.Get(httpx.HeaderExpires) == "" {
		w.Header().Set(headerCacheControl, m.fallbackCacheControl())
	}
	w.Header().Set(httpx.HeaderAge, strconv.FormatInt(int64(max(age.Seconds(), 0)), 10))

	if notModified {
		w.Header().Del(httpx.HeaderContentLength)
		w.WriteHeader(http.StatusNotModified)
		return
	}

	w.WriteHeader(record.StatusCode)
	if r.Method == http.MethodHead || record.StatusCode == http.StatusNoContent || len(record.Body) == 0 {
		return
	}
	_, _ = w.Write(record.Body)
	metrics.SafeRegistry(metrics.GetRegistry(r.Context())).
		Counter("edge_cache_bytes_served_total").
		Add(float64(len(record.Body)))
}

// writeCaptured sends a buffered origin response to the client.
func (m *Middleware) writeCaptured(w http.ResponseWriter, response captured, statusValue string) {
	if !response.ok {
		return
	}
	replaceHeaders(w.Header(), response.headers)
	m.setCacheStatus(w, statusValue)
	w.WriteHeader(response.status)
	if len(response.body) > 0 {
		_, _ = w.Write(response.body)
	}
}

// storeCaptured stores a fetched response when the origin's headers allow it.
func (m *Middleware) storeCaptured(r *http.Request, response *captured,
	urlKey, metaKey, gen string,
) (zhcache.Record, bool) {
	if !response.ok || r.Method == http.MethodHead {
		return zhcache.Record{}, false
	}

	headers := filterStoredHeaders(response.headers, m.cfg.CacheStatusHeader)
	if !responseStorable(response.status, headers) {
		return zhcache.Record{}, false
	}
	tags := parseTags(response.headers.Values(m.cfg.TagsHeader))
	if m.cfg.TagsHeader != "" {
		headers.Del(m.cfg.TagsHeader)
	}
	originVary, star := zhcache.ParseVary(headers.Values(httpx.HeaderVary))
	if star {
		return zhcache.Record{}, false
	}
	// A content-coded response always varies by Accept-Encoding. Enforce it
	// even when the origin forgot, so encoded bodies are never served to
	// clients that did not negotiate the coding.
	if hasContentEncoding(headers) {
		ensureVary(headers, httpx.HeaderAcceptEncoding)
		ensureVary(response.headers, httpx.HeaderAcceptEncoding)
		if !slices.Contains(originVary, httpx.HeaderAcceptEncoding) {
			originVary = append(originVary, httpx.HeaderAcceptEncoding)
		}
	}

	// Advertise the fallback policy downstream when the origin gave neither
	// Cache-Control nor Expires.
	if headers.Get(headerCacheControl) == "" && headers.Get(httpx.HeaderExpires) == "" {
		fallback := m.fallbackCacheControl()
		headers.Set(headerCacheControl, fallback)
		response.headers.Set(headerCacheControl, fallback)
	}

	d := zhcache.ParseCacheControl(headers.Values(headerCacheControl))
	now := time.Now()
	fresh := d.FreshnessLifetime(headers, m.cfg.TTL, now)
	record := zhcache.Record{
		StatusCode:   response.status,
		Headers:      headers,
		Body:         bytes.Clone(response.body),
		StoredAt:     now,
		ETag:         headers.Get(httpx.HeaderETag),
		LastModified: lastModifiedFrom(headers),
	}

	remaining := max(fresh-zhcache.CurrentAge(record, now), 0)
	ttl := d.StorableTTL(remaining, hasValidators(record), m.cfg.TTL)
	if ttl <= 0 {
		return zhcache.Record{}, false
	}

	vary := zhcache.UnionFields(m.cfg.Vary, originVary)
	key := variantKey(urlKey, gen, vary, r)
	m.set(r, key, record, ttl)
	m.set(r, metaKey, metaRecord(originVary, gen), metaTTL)
	m.addTags(r, key, tags, ttl)
	return record, true
}

func (m *Middleware) serveInvalidating(w http.ResponseWriter, r *http.Request, next http.Handler) {
	m.setCacheStatus(w, formatCacheStatus("fwd=method"))
	m.record(r, StatusBypass)

	sw := &statusWriter{ResponseWriter: w}
	next.ServeHTTP(sw, r)

	status := sw.status
	if status == 0 {
		status = http.StatusOK
	}
	if status >= http.StatusOK && status < http.StatusBadRequest {
		m.invalidate(r)
	}
}

// invalidate bumps the URL's generation token, making every stored variant
// unreachable. Old entries expire on their own.
func (m *Middleware) invalidate(r *http.Request) {
	record := zhcache.Record{
		Headers:  http.Header{metaGenerationHeader: []string{newGeneration()}},
		StoredAt: time.Now(),
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
	defer cancel()
	if err := m.store.Set(ctx, metaKeyFor(r), record, metaTTL); err != nil {
		zl.GetGlobalLogger().Error("edge cache invalidate failed",
			zl.E(err), zl.F("path", r.URL.Path))
		return
	}
	metrics.SafeRegistry(metrics.GetRegistry(r.Context())).
		Counter("edge_cache_invalidations_total").
		Inc()
}

// PurgeURL invalidates every stored variant of an absolute URL by bumping the
// URL's generation token.
func (m *Middleware) PurgeURL(ctx context.Context, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("parse purge URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("purge URL must be absolute")
	}
	record := zhcache.Record{
		Headers:  http.Header{metaGenerationHeader: []string{newGeneration()}},
		StoredAt: time.Now(),
	}
	return m.store.Set(ctx, metaKeyForURL(u), record, metaTTL)
}

// PurgeTag deletes every cache entry tagged with tag. It returns the number of
// entries removed.
func (m *Middleware) PurgeTag(ctx context.Context, tag string) (int, error) {
	if m.cfg.TagIndex == nil {
		return 0, errors.New("tag purging is not configured")
	}
	keys, err := m.cfg.TagIndex.Keys(ctx, tag)
	if err != nil {
		return 0, fmt.Errorf("list tag keys: %w", err)
	}
	for _, key := range keys {
		if err := m.store.Delete(ctx, key); err != nil {
			return 0, fmt.Errorf("delete tag key: %w", err)
		}
	}
	if err := m.cfg.TagIndex.Remove(ctx, tag); err != nil {
		return 0, fmt.Errorf("remove tag: %w", err)
	}
	return len(keys), nil
}

func (m *Middleware) set(r *http.Request, key string, record zhcache.Record, ttl time.Duration) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
	defer cancel()
	if err := m.store.Set(ctx, key, record, ttl); err != nil {
		zl.GetGlobalLogger().Error("edge cache set failed",
			zl.E(err), zl.F("path", r.URL.Path))
	}
}

func (m *Middleware) addTags(r *http.Request, key string, tags []string, ttl time.Duration) {
	if m.cfg.TagIndex == nil || len(tags) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
	defer cancel()
	if err := m.cfg.TagIndex.Add(ctx, key, tags, ttl); err != nil {
		zl.GetGlobalLogger().Error("edge cache tag index failed",
			zl.E(err), zl.F("path", r.URL.Path))
	}
}

func (m *Middleware) delete(r *http.Request, key string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
	defer cancel()
	if err := m.store.Delete(ctx, key); err != nil {
		zl.GetGlobalLogger().Error("edge cache delete failed",
			zl.E(err), zl.F("path", r.URL.Path))
	}
}

func (m *Middleware) gatewayTimeout(w http.ResponseWriter, r *http.Request) {
	m.record(r, StatusMiss)
	w.WriteHeader(http.StatusGatewayTimeout)
}

func (m *Middleware) setCacheStatus(w http.ResponseWriter, value string) {
	if m.cfg.CacheStatusHeader != "" {
		w.Header().Set(m.cfg.CacheStatusHeader, value)
	}
}

// formatCacheStatus builds an RFC 9211 Cache-Status value.
func formatCacheStatus(params ...string) string {
	parts := make([]string, 0, len(params)+1)
	parts = append(parts, cacheStatusName)
	parts = append(parts, params...)
	return strings.Join(parts, "; ")
}

func ttlParam(ttl time.Duration) string {
	return "ttl=" + strconv.FormatInt(int64(ttl/time.Second), 10)
}

// staleTTLParam reports a negative ttl, with a minimum of -1 so a response
// that has just crossed its freshness lifetime is still marked stale.
func staleTTLParam(staleAge time.Duration) string {
	seconds := int64(staleAge / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return "ttl=-" + strconv.FormatInt(seconds, 10)
}

func (m *Middleware) record(r *http.Request, status string) {
	if span := trace.SpanFromContext(r.Context()); span != nil {
		span.SetAttributes(trace.String("cache.status", strings.ToLower(status)))
	}
	metrics.SafeRegistry(metrics.GetRegistry(r.Context())).
		Counter("edge_cache_requests_total", "result").
		WithLabelValues(strings.ToLower(status)).
		Inc()
}

func (m *Middleware) fallbackCacheControl() string {
	if m.cfg.CacheControl != "" {
		return m.cfg.CacheControl
	}
	return fmt.Sprintf("%s, %s=%d", httpx.CacheControlPublic, httpx.CacheControlMaxAge, int64(m.cfg.TTL.Seconds()))
}

func newGeneration() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b[:])
}

// statusWriter records the response status while passing it through.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
