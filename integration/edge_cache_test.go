//go:build integration
// +build integration

package integration

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	zcstorage "github.com/alexferl/zerohttp-contrib/storage"
	"github.com/alexferl/zerohttp/httpx"
	zhcache "github.com/alexferl/zerohttp/middleware/cache"
	"github.com/alexferl/zerohttp/middleware/reverseproxy"
	"github.com/alexferl/zerohttp/zhtest"
	goredis "github.com/redis/go-redis/v9"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"

	"github.com/alexferl/zerohttp-example-edge-cache/internal/edgecache"
	"github.com/alexferl/zerohttp-example-edge-cache/internal/tagindex"
)

const (
	cacheControl60  = httpx.CacheControlPublic + ", " + httpx.CacheControlMaxAge + "=60"
	cacheControlSWR = httpx.CacheControlPublic + ", " + httpx.CacheControlMaxAge + "=1, " +
		httpx.CacheControlStaleWhileRevalidate + "=60"
	cacheControlSIE = httpx.CacheControlPublic + ", " + httpx.CacheControlMaxAge + "=0, " +
		httpx.CacheControlStaleIfError + "=60"
)

func TestEdgeCacheWithRedis(t *testing.T) {
	ctx := context.Background()

	redisContainer, err := tcredis.Run(ctx, "redis:8-alpine")
	zhtest.AssertNoError(t, err)
	t.Cleanup(func() { _ = redisContainer.Terminate(ctx) })

	endpoint, err := redisContainer.Endpoint(ctx, "")
	zhtest.AssertNoError(t, err)

	redisClient := goredis.NewClient(&goredis.Options{Addr: endpoint})
	t.Cleanup(func() { _ = redisClient.Close() })
	zhtest.AssertNoError(t, redisClient.Ping(ctx).Err())

	storage := zcstorage.NewRedisStorage(redisClient, zcstorage.RedisStorageConfig{
		KeyPrefix: "test:edge:",
		LockTTL:   30 * time.Second,
	})
	store := zhcache.NewStorageAdapter(storage, zhcache.StorageAdapterConfig{KeyPrefix: "cache:"})

	var originHits atomic.Int32
	var failStaleIfError atomic.Bool
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		w.Header().Set(edgecache.DefaultTagsHeader, "group pages")

		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("updated"))
			return
		}

		switch {
		case r.URL.RawQuery == "revalidate=1":
			// Stored but never fresh; every use must be revalidated.
			w.Header().Set(httpx.HeaderCacheControl, httpx.CacheControlNoCache)
			w.Header().Set(httpx.HeaderETag, `"redis-v1"`)
			if r.Header.Get(httpx.HeaderIfNoneMatch) == `"redis-v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			_, _ = fmt.Fprintf(w, "origin-%d", originHits.Load())
		case r.URL.Path == "/swr":
			w.Header().Set(httpx.HeaderCacheControl, cacheControlSWR)
			_, _ = fmt.Fprintf(w, "swr-%d", originHits.Load())
		case r.URL.Path == "/sie":
			if failStaleIfError.Load() {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			w.Header().Set(httpx.HeaderCacheControl, cacheControlSIE)
			w.Header().Set(httpx.HeaderETag, `"sie-v1"`)
			_, _ = fmt.Fprintf(w, "sie-%d", originHits.Load())
		case r.URL.Path == "/etag":
			w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
			w.Header().Set(httpx.HeaderETag, `"redis-v1"`)
			_, _ = w.Write([]byte("etag-body"))
		case r.URL.Path == "/vary":
			w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
			w.Header().Set(httpx.HeaderVary, httpx.HeaderAcceptLanguage)
			_, _ = fmt.Fprintf(w, "lang-%s", r.Header.Get(httpx.HeaderAcceptLanguage))
		case r.URL.Path == "/gzip":
			w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
			w.Header().Set(httpx.HeaderContentEncoding, httpx.ContentEncodingGzip)
			_, _ = w.Write([]byte("encoded-body"))
		default:
			w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
			_, _ = fmt.Fprintf(w, "origin-%d", originHits.Load())
		}
	}))
	t.Cleanup(origin.Close)

	proxy, cleanupProxy := reverseproxy.New(reverseproxy.Config{Target: origin.URL})
	t.Cleanup(cleanupProxy)

	index := tagindex.NewRedis(redisClient, "test:edge:")
	mw := edgecache.NewMiddleware(store, edgecache.Config{
		TTL:                  time.Minute,
		MaxObjectBytes:       1 << 20,
		CacheStatusHeader:    edgecache.DefaultCacheStatusHeader,
		CacheControl:         cacheControl60,
		BypassRequestHeaders: []string{httpx.HeaderAuthorization},
		Vary:                 []string{httpx.HeaderAcceptEncoding},
		TagIndex:             index,
	})
	handler := mw.Handle(proxy(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})))

	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	do := func(method, path string, headers map[string]string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, nil)
		zhtest.AssertNoError(t, err)
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		resp, err := http.DefaultClient.Do(req)
		zhtest.AssertNoError(t, err)
		body, err := io.ReadAll(resp.Body)
		zhtest.AssertNoError(t, err)
		_ = resp.Body.Close()
		return resp, string(body)
	}
	fetch := func(path string) (*http.Response, string) {
		t.Helper()
		return do(http.MethodGet, path, nil)
	}

	t.Run("miss then hit", func(t *testing.T) {
		resp, body := fetch("/asset")
		zhtest.AssertEqual(t, http.StatusOK, resp.StatusCode)
		assertOutcome(t, resp, edgecache.StatusMiss)
		zhtest.AssertEqual(t, "origin-1", body)

		resp, body = fetch("/asset")
		assertOutcome(t, resp, edgecache.StatusHit)
		zhtest.AssertEqual(t, "origin-1", body)
		zhtest.AssertEqual(t, int32(1), originHits.Load())
	})

	t.Run("revalidate 304", func(t *testing.T) {
		resp, body := fetch("/asset?revalidate=1")
		assertOutcome(t, resp, edgecache.StatusMiss)
		firstBody := body

		resp, body = fetch("/asset?revalidate=1")
		assertOutcome(t, resp, edgecache.StatusRevalidated)
		zhtest.AssertEqual(t, firstBody, body)
	})

	t.Run("client conditional 304", func(t *testing.T) {
		resp, _ := fetch("/etag")
		assertOutcome(t, resp, edgecache.StatusMiss)

		resp, body := do(http.MethodGet, "/etag", map[string]string{httpx.HeaderIfNoneMatch: `"redis-v1"`})
		zhtest.AssertEqual(t, http.StatusNotModified, resp.StatusCode)
		assertOutcome(t, resp, edgecache.StatusHit)
		zhtest.AssertEqual(t, 0, len(body))
	})

	t.Run("bypass", func(t *testing.T) {
		before := originHits.Load()

		for _, headers := range []map[string]string{
			{httpx.HeaderAuthorization: "Bearer token"},
			{httpx.HeaderRange: "bytes=0-10"},
			{httpx.HeaderCacheControl: httpx.CacheControlNoStore},
		} {
			for i := 0; i < 2; i++ {
				resp, _ := do(http.MethodGet, "/bypass", headers)
				assertOutcome(t, resp, edgecache.StatusBypass)
			}
		}
		// Every bypass request reached the origin.
		zhtest.AssertEqual(t, before+6, originHits.Load())

		resp, _ := do(http.MethodPost, "/asset", nil)
		assertOutcome(t, resp, edgecache.StatusBypass)
	})

	t.Run("origin vary", func(t *testing.T) {
		resp, body := do(http.MethodGet, "/vary", map[string]string{httpx.HeaderAcceptLanguage: "en"})
		assertOutcome(t, resp, edgecache.StatusMiss)
		zhtest.AssertEqual(t, "lang-en", body)

		resp, body = do(http.MethodGet, "/vary", map[string]string{httpx.HeaderAcceptLanguage: "fr"})
		assertOutcome(t, resp, edgecache.StatusMiss)
		zhtest.AssertEqual(t, "lang-fr", body)

		resp, body = do(http.MethodGet, "/vary", map[string]string{httpx.HeaderAcceptLanguage: "en"})
		assertOutcome(t, resp, edgecache.StatusHit)
		zhtest.AssertEqual(t, "lang-en", body)
	})

	t.Run("compression variant", func(t *testing.T) {
		headers := map[string]string{httpx.HeaderAcceptEncoding: httpx.ContentEncodingGzip}
		resp, body := do(http.MethodGet, "/gzip", headers)
		assertOutcome(t, resp, edgecache.StatusMiss)
		zhtest.AssertEqual(t, "encoded-body", body)
		zhtest.AssertEqual(t, httpx.ContentEncodingGzip, resp.Header.Get(httpx.HeaderContentEncoding))
		zhtest.AssertContains(t, resp.Header.Get(httpx.HeaderVary), httpx.HeaderAcceptEncoding)

		resp, body = do(http.MethodGet, "/gzip", headers)
		assertOutcome(t, resp, edgecache.StatusHit)
		zhtest.AssertEqual(t, "encoded-body", body)

		// A different content coding is a different variant.
		resp, _ = do(http.MethodGet, "/gzip", map[string]string{httpx.HeaderAcceptEncoding: httpx.ContentEncodingBrotli})
		assertOutcome(t, resp, edgecache.StatusMiss)
	})

	t.Run("stale-if-error", func(t *testing.T) {
		resp, body := fetch("/sie")
		assertOutcome(t, resp, edgecache.StatusMiss)
		firstBody := body

		failStaleIfError.Store(true)
		defer failStaleIfError.Store(false)

		resp, body = fetch("/sie")
		zhtest.AssertEqual(t, http.StatusOK, resp.StatusCode)
		assertOutcome(t, resp, edgecache.StatusStale)
		zhtest.AssertEqual(t, firstBody, body)
	})

	t.Run("stale-while-revalidate", func(t *testing.T) {
		resp, body := fetch("/swr")
		assertOutcome(t, resp, edgecache.StatusMiss)
		zhtest.AssertNotEmpty(t, body)

		time.Sleep(1100 * time.Millisecond)
		resp, _ = fetch("/swr")
		assertOutcome(t, resp, edgecache.StatusStale)

		// The background refresh replaces the entry.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			resp, body = fetch("/swr")
			if cacheStatusHas(resp.Header.Get(edgecache.DefaultCacheStatusHeader), edgecache.StatusHit) && strings.HasPrefix(body, "swr-") {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		assertOutcome(t, resp, edgecache.StatusHit)
	})

	t.Run("unsafe method invalidation", func(t *testing.T) {
		resp, _ := fetch("/invalidate")
		assertOutcome(t, resp, edgecache.StatusMiss)
		resp, _ = fetch("/invalidate")
		assertOutcome(t, resp, edgecache.StatusHit)

		resp, _ = do(http.MethodPost, "/invalidate", nil)
		zhtest.AssertEqual(t, http.StatusOK, resp.StatusCode)

		resp, _ = fetch("/invalidate")
		assertOutcome(t, resp, edgecache.StatusMiss)
	})

	t.Run("redis keys and purge", func(t *testing.T) {
		keys, err := redisClient.Keys(ctx, "test:edge:*").Result()
		zhtest.AssertNoError(t, err)
		zhtest.AssertGreater(t, len(keys), 0)

		// Stored variants are indexed under the origin's Surrogate-Key.
		tagged, err := index.Keys(ctx, "group")
		zhtest.AssertNoError(t, err)
		zhtest.AssertGreater(t, len(tagged), 1)

		// Tag purge removes the indexed variants; the next requests refetch.
		purged, err := mw.PurgeTag(ctx, "group")
		zhtest.AssertNoError(t, err)
		zhtest.AssertGreater(t, purged, 1)

		for _, tc := range []struct {
			path    string
			headers map[string]string
		}{
			{"/asset", nil},
			{"/etag", nil},
			// The gzip variant must not be transparently decoded by the client.
			{"/gzip", map[string]string{httpx.HeaderAcceptEncoding: httpx.ContentEncodingGzip}},
		} {
			resp, _ := do(http.MethodGet, tc.path, tc.headers)
			assertOutcome(t, resp, edgecache.StatusMiss)
		}

		// URL purge deletes every indexed variant without scanning the store.
		zhtest.AssertNoError(t, mw.PurgeURL(ctx, ts.URL+"/asset"))
		resp, _ := fetch("/asset")
		assertOutcome(t, resp, edgecache.StatusMiss)
	})
}

// assertOutcome checks the RFC 9211 Cache-Status parameters for an outcome.
func assertOutcome(t *testing.T, resp *http.Response, outcome string) {
	t.Helper()
	value := resp.Header.Get(edgecache.DefaultCacheStatusHeader)
	if !cacheStatusHas(value, outcome) {
		t.Fatalf("expected cache status %q, got %q", outcome, value)
	}
}

func cacheStatusHas(value, outcome string) bool {
	switch outcome {
	case edgecache.StatusHit:
		return strings.Contains(value, "hit") && !strings.Contains(value, "ttl=-")
	case edgecache.StatusMiss:
		return strings.Contains(value, "fwd=miss")
	case edgecache.StatusBypass:
		return strings.Contains(value, "fwd=bypass") || strings.Contains(value, "fwd=method")
	case edgecache.StatusStale:
		return strings.Contains(value, "detail=stale-while-revalidate") ||
			strings.Contains(value, "detail=stale-if-error") ||
			strings.Contains(value, "fwd=stale")
	case edgecache.StatusRevalidated:
		return strings.Contains(value, "fwd-status=304")
	}
	return false
}
