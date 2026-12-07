// Package edgecache adapts zerohttp's cache middleware for the edge example.
//
// The cache policy, revalidation, stale handling, and key generation live in
// middleware/cache. This package adds the edge-specific pieces: Surrogate-Key
// tag indexing and purge by tag or URL.
package edgecache

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/alexferl/zerohttp/httpx"
	zl "github.com/alexferl/zerohttp/log"
	"github.com/alexferl/zerohttp/metrics"
	zhcache "github.com/alexferl/zerohttp/middleware/cache"
	"github.com/alexferl/zerohttp/trace"
)

// Cache status values used for metrics and span attributes. The HTTP header
// itself follows RFC 9211 and is written by the core cache middleware.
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
	cacheName                = "edge-cache"

	// urlTagPrefix marks the internal tag used to index cache keys by URL.
	// It contains a NUL byte, which cannot appear in an origin's tags.
	urlTagPrefix = "\x00url:"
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
	// TagIndex records Surrogate-Key tags and URL index tags so entries can be
	// purged without scanning the store. PurgeURL and PurgeTag require it.
	// When nil, tags are ignored and purging returns an error.
	TagIndex TagIndex
	// TagsHeader is the response header carrying space-separated tags.
	// Default: "Surrogate-Key".
	TagsHeader string
}

// Middleware is the edge cache middleware.
type Middleware struct {
	cache      func(http.Handler) http.Handler
	store      zhcache.Store
	tagIndex   TagIndex
	header     string
	tagsHeader string
}

// New creates the edge cache middleware.
func New(store zhcache.Store, cfg Config) func(http.Handler) http.Handler {
	return NewMiddleware(store, cfg).Handle
}

// NewMiddleware creates the edge cache middleware. The returned value can
// also purge entries at runtime.
func NewMiddleware(store zhcache.Store, cfg Config) *Middleware {
	cfg = normalizeConfig(cfg)

	tagged := &taggingStore{
		Store:      store,
		index:      cfg.TagIndex,
		tagsHeader: cfg.TagsHeader,
	}

	statusHeader := cfg.CacheStatusHeader
	cache := zhcache.New(zhcache.Config{
		CacheControl:         cfg.CacheControl,
		DefaultTTL:           cfg.TTL,
		RefreshTimeout:       cfg.RefreshTimeout,
		MaxBodySize:          cfg.MaxObjectBytes,
		Vary:                 cfg.Vary,
		BypassRequestHeaders: cfg.BypassRequestHeaders,
		Store:                tagged,
		CacheName:            cacheName,
		CacheStatusHeader:    &statusHeader,
		// The edge stores origin validators but does not invent new ones.
		ETag:         new(false),
		LastModified: new(false),
	})

	return &Middleware{
		cache:      cache,
		store:      store,
		tagIndex:   cfg.TagIndex,
		header:     cfg.CacheStatusHeader,
		tagsHeader: cfg.TagsHeader,
	}
}

// Handle returns the middleware handler.
func (m *Middleware) Handle(next http.Handler) http.Handler {
	inner := m.cache(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), urlTagKey{}, urlTagForRequest(r))
		r = r.Clone(ctx)
		if encoding := r.Header.Get(httpx.HeaderAcceptEncoding); encoding != "" {
			r.Header.Set(httpx.HeaderAcceptEncoding, normalizeAcceptEncoding(encoding))
		}

		response := &tagsResponseWriter{ResponseWriter: w, tagsHeader: m.tagsHeader}
		inner.ServeHTTP(response, r)
		if !response.wroteHeader && !response.hijacked {
			response.WriteHeader(http.StatusOK)
		}
		m.record(r, response)
	})
}

// tagsResponseWriter hides the internal Surrogate-Key header from clients.
// The header is still captured by the core cache for tag indexing.
type tagsResponseWriter struct {
	http.ResponseWriter
	tagsHeader  string
	wroteHeader bool
	hijacked    bool
}

func (w *tagsResponseWriter) WriteHeader(code int) {
	w.wroteHeader = true
	w.Header().Del(w.tagsHeader)
	w.ResponseWriter.WriteHeader(code)
}

func (w *tagsResponseWriter) Write(p []byte) (int, error) {
	w.wroteHeader = true
	w.Header().Del(w.tagsHeader)
	return w.ResponseWriter.Write(p)
}

func (w *tagsResponseWriter) Flush() {
	w.wroteHeader = true
	w.Header().Del(w.tagsHeader)
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *tagsResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *tagsResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("response writer does not support hijacking")
	}
	w.hijacked = true
	return hijacker.Hijack()
}

func (w *tagsResponseWriter) Push(target string, opts *http.PushOptions) error {
	if pusher, ok := w.ResponseWriter.(http.Pusher); ok {
		return pusher.Push(target, opts)
	}
	return errors.New("response writer does not support push")
}

// PurgeURL invalidates every stored variant of an absolute URL by deleting the
// keys indexed for that URL.
func (m *Middleware) PurgeURL(ctx context.Context, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("parse purge URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("purge URL must be absolute")
	}
	if m.tagIndex == nil {
		return errors.New("url purging is not configured")
	}
	_, err = m.purgeTag(ctx, urlTagForURL(u))
	return err
}

// PurgeTag deletes every cache entry tagged with tag. It returns the number of
// entries removed.
func (m *Middleware) PurgeTag(ctx context.Context, tag string) (int, error) {
	if m.tagIndex == nil {
		return 0, errors.New("tag purging is not configured")
	}
	return m.purgeTag(ctx, tag)
}

func (m *Middleware) purgeTag(ctx context.Context, tag string) (int, error) {
	keys, err := m.tagIndex.Keys(ctx, tag)
	if err != nil {
		return 0, fmt.Errorf("list tag keys: %w", err)
	}
	for _, key := range keys {
		if err := m.store.Delete(ctx, key); err != nil {
			return 0, fmt.Errorf("delete tag key: %w", err)
		}
	}
	if err := m.tagIndex.Remove(ctx, tag); err != nil {
		return 0, fmt.Errorf("remove tag: %w", err)
	}
	return len(keys), nil
}

func (m *Middleware) record(r *http.Request, w http.ResponseWriter) {
	outcome := cacheStatusOutcome(w.Header().Get(m.header))
	if outcome == "" {
		return
	}

	if span := trace.SpanFromContext(r.Context()); span != nil {
		span.SetAttributes(trace.String("cache.status", outcome))
	}
	metrics.SafeRegistry(metrics.GetRegistry(r.Context())).
		Counter("edge_cache_requests_total", "result").
		WithLabelValues(outcome).
		Inc()
}

// taggingStore indexes stored keys by Surrogate-Key tag and by URL.
type taggingStore struct {
	zhcache.Store
	index      TagIndex
	tagsHeader string
}

func (s *taggingStore) Set(ctx context.Context, key string, record zhcache.Record, ttl time.Duration) error {
	if err := s.Store.Set(ctx, key, record, ttl); err != nil {
		return err
	}
	if s.index == nil {
		return nil
	}

	tags := make([]string, 0, 4)
	if tag, ok := ctx.Value(urlTagKey{}).(string); ok && tag != "" {
		tags = append(tags, tag)
	}
	tags = append(tags, parseTags(http.Header(record.Headers).Values(s.tagsHeader))...)
	if len(tags) == 0 {
		return nil
	}

	indexCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := s.index.Add(indexCtx, key, tags, ttl); err != nil {
		zl.GetGlobalLogger().Error("edge cache tag index failed", zl.E(err))
	}
	return nil
}

type urlTagKey struct{}

func urlTagForRequest(r *http.Request) string {
	return urlTagFor(r.Host, r.URL.EscapedPath(), r.URL.RawQuery)
}

func urlTagForURL(u *url.URL) string {
	return urlTagFor(u.Host, u.EscapedPath(), u.RawQuery)
}

func urlTagFor(host, path, rawQuery string) string {
	if path == "" {
		path = "/"
	}
	return urlTagPrefix + strings.ToLower(host) + path + "?" + rawQuery
}

func normalizeConfig(cfg Config) Config {
	if cfg.TTL <= 0 {
		cfg.TTL = time.Minute
	}
	if cfg.MaxObjectBytes <= 0 {
		cfg.MaxObjectBytes = 10 << 20
	}
	if cfg.CacheStatusHeader == "" {
		cfg.CacheStatusHeader = DefaultCacheStatusHeader
	}
	if cfg.CacheControl == "" {
		cfg.CacheControl = fmt.Sprintf("%s, %s=%d",
			httpx.CacheControlPublic, httpx.CacheControlMaxAge, int64(cfg.TTL/time.Second))
	}
	if cfg.RefreshTimeout <= 0 {
		cfg.RefreshTimeout = 30 * time.Second
	}
	if cfg.TagsHeader == "" {
		cfg.TagsHeader = DefaultTagsHeader
	}
	return cfg
}

// normalizeAcceptEncoding lowercases, sorts, and deduplicates the codings so
// parameter order does not fragment the cache.
func normalizeAcceptEncoding(value string) string {
	if value == "" {
		return ""
	}
	parts := make([]string, 0, len(value))
	for part := range strings.SplitSeq(value, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if part != "" {
			parts = append(parts, part)
		}
	}
	slices.Sort(parts)
	return strings.Join(slices.Compact(parts), ",")
}

func cacheStatusOutcome(value string) string {
	switch {
	case value == "":
		return ""
	case strings.Contains(value, "fwd=bypass"), strings.Contains(value, "fwd=method"):
		return "bypass"
	case strings.Contains(value, "fwd-status=304"):
		return "revalidated"
	case strings.Contains(value, "hit") && !strings.Contains(value, "ttl=-"):
		return "hit"
	case strings.Contains(value, "detail=stale"), strings.Contains(value, "fwd=stale"):
		return "stale"
	case strings.Contains(value, "fwd=miss"), strings.Contains(value, "fwd=request"):
		return "miss"
	}
	return ""
}
