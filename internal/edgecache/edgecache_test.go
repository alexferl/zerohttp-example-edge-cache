package edgecache

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexferl/zerohttp/httpx"
	zhcache "github.com/alexferl/zerohttp/middleware/cache"
	"github.com/alexferl/zerohttp/middleware/signedurl"
	"github.com/alexferl/zerohttp/trace"
	"github.com/alexferl/zerohttp/zhtest"
)

const (
	cacheControl60                = httpx.CacheControlPublic + ", " + httpx.CacheControlMaxAge + "=60"
	cacheControlPrivate60         = httpx.CacheControlPrivate + ", " + httpx.CacheControlMaxAge + "=60"
	cacheControlMaxAge1           = httpx.CacheControlPublic + ", " + httpx.CacheControlMaxAge + "=1"
	cacheControlMaxAge10          = httpx.CacheControlPublic + ", " + httpx.CacheControlMaxAge + "=10"
	cacheControlSMaxAge           = cacheControlMaxAge1 + ", " + httpx.CacheControlSMaxAge + "=60"
	cacheControlSWR               = cacheControlMaxAge1 + ", " + httpx.CacheControlStaleWhileRevalidate + "=60"
	cacheControlSIE               = cacheControlMaxAge1 + ", " + httpx.CacheControlStaleIfError + "=60"
	cacheControlSIEMustRevalidate = cacheControlSIE + ", " + httpx.CacheControlMustRevalidate
)

type memStore struct {
	mu      sync.Mutex
	records map[string]zhcache.Record
}

func newMemStore() *memStore {
	return &memStore{records: make(map[string]zhcache.Record)}
}

func (s *memStore) Get(_ context.Context, key string) (zhcache.Record, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.records[key]
	return record, ok, nil
}

func (s *memStore) Set(_ context.Context, key string, record zhcache.Record, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[key] = record
	return nil
}

func (s *memStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.records, key)
	return nil
}

func (s *memStore) Close() error { return nil }

// objects counts stored responses, excluding URL metadata records.
func (s *memStore) objects() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for key := range s.records {
		if !strings.HasSuffix(key, "|meta") {
			n++
		}
	}
	return n
}

// rewind ages every record, simulating the passage of time without sleeping.
func (s *memStore) rewind(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, record := range s.records {
		record.StoredAt = record.StoredAt.Add(-d)
		s.records[key] = record
	}
}

func testConfig() Config {
	return Config{
		TTL:                  time.Minute,
		MaxObjectBytes:       1 << 20,
		CacheStatusHeader:    DefaultCacheStatusHeader,
		CacheControl:         cacheControl60,
		BypassRequestHeaders: []string{httpx.HeaderAuthorization, httpx.HeaderCookie},
		Vary:                 []string{httpx.HeaderAcceptEncoding, httpx.HeaderAcceptLanguage},
		RefreshTimeout:       2 * time.Second,
		TagIndex:             newMemTagIndex(),
	}
}

func newEdge(t *testing.T, origin http.Handler, cfg Config) (*httptest.Server, *memStore) {
	t.Helper()
	store := newMemStore()
	ts := httptest.NewServer(New(store, cfg)(origin))
	t.Cleanup(ts.Close)
	return ts, store
}

func request(t *testing.T, method, url string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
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

func get(t *testing.T, url string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	return request(t, http.MethodGet, url, headers)
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

// assertOutcome checks the RFC 9211 Cache-Status parameters for an outcome.
func assertOutcome(t *testing.T, resp *http.Response, outcome string) {
	t.Helper()
	value := resp.Header.Get(DefaultCacheStatusHeader)
	if !cacheStatusHas(value, outcome) {
		t.Fatalf("expected cache status %q, got %q", outcome, value)
	}
}

func cacheStatusHas(value, outcome string) bool {
	switch outcome {
	case StatusHit:
		return strings.Contains(value, "hit") && !strings.Contains(value, "ttl=-")
	case StatusMiss:
		return strings.Contains(value, "fwd=miss")
	case StatusBypass:
		return strings.Contains(value, "fwd=bypass") || strings.Contains(value, "fwd=method")
	case StatusStale:
		return strings.Contains(value, "detail=stale-while-revalidate") ||
			strings.Contains(value, "detail=stale-if-error") ||
			strings.Contains(value, "fwd=stale")
	case StatusRevalidated:
		return strings.Contains(value, "fwd-status=304")
	}
	return false
}

func TestMissThenHit(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = fmt.Fprintf(w, "body-%d", hits.Load())
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())

	resp, body := get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, "body-1", body)
	zhtest.AssertEqual(t, cacheControl60, resp.Header.Get(httpx.HeaderCacheControl))

	resp, body = get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusHit)
	zhtest.AssertEqual(t, "body-1", body)
	zhtest.AssertNotEmpty(t, resp.Header.Get(httpx.HeaderAge))
	zhtest.AssertEqual(t, int32(1), hits.Load())
	zhtest.AssertEqual(t, 1, store.objects())
}

func TestBypassRequestHeaders(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())

	for _, header := range []map[string]string{
		{httpx.HeaderAuthorization: "Bearer token"},
		{httpx.HeaderCookie: "session=abc"},
	} {
		resp, _ := get(t, ts.URL+"/private", header)
		assertOutcome(t, resp, StatusBypass)
	}

	zhtest.AssertEqual(t, int32(2), hits.Load())
	zhtest.AssertEqual(t, 0, store.objects())
}

func TestBypassRequestNoStore(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())

	for range 2 {
		resp, _ := get(t, ts.URL+"/fresh", map[string]string{httpx.HeaderCacheControl: httpx.CacheControlNoStore})
		assertOutcome(t, resp, StatusBypass)
	}

	zhtest.AssertEqual(t, int32(2), hits.Load())
	zhtest.AssertEqual(t, 0, store.objects())
}

func TestBypassNonGET(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())

	for range 2 {
		resp, err := http.Post(ts.URL+"/write", httpx.MIMEApplicationJSON, strings.NewReader("{}"))
		zhtest.AssertNoError(t, err)
		assertOutcome(t, resp, StatusBypass)
		_ = resp.Body.Close()
	}

	zhtest.AssertEqual(t, int32(2), hits.Load())
	zhtest.AssertEqual(t, 0, store.objects())
}

func TestSetCookieResponseNotCached(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "abc", Secure: true})
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())

	for range 2 {
		resp, _ := get(t, ts.URL+"/login-ish", nil)
		assertOutcome(t, resp, StatusMiss)
	}

	zhtest.AssertEqual(t, int32(2), hits.Load())
	zhtest.AssertEqual(t, 0, store.objects())
}

func TestMaxObjectBytesNotCached(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("0123456789"))
	}))
	t.Cleanup(origin.Close)

	cfg := testConfig()
	cfg.MaxObjectBytes = 4
	ts, store := newEdge(t, origin.Config.Handler, cfg)

	resp, body := get(t, ts.URL+"/large", nil)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, "0123456789", body)
	zhtest.AssertEqual(t, 0, store.objects())

	resp, _ = get(t, ts.URL+"/large", nil)
	assertOutcome(t, resp, StatusMiss)
}

func TestHEADUsesGETEntry(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello"))
	}))
	t.Cleanup(origin.Close)

	ts, _ := newEdge(t, origin.Config.Handler, testConfig())
	// Set Accept-Encoding explicitly: Go's transport only adds it to GET
	// requests automatically, and it is part of the cache key.
	headers := map[string]string{httpx.HeaderAcceptEncoding: "identity"}
	get(t, ts.URL+"/asset", headers)

	resp, body := request(t, http.MethodHead, ts.URL+"/asset", headers)
	assertOutcome(t, resp, StatusHit)
	zhtest.AssertEqual(t, http.StatusOK, resp.StatusCode)
	zhtest.AssertEqual(t, 0, len(body))
}

func TestHEADMissDoesNotPopulate(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("hello"))
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())
	headers := map[string]string{httpx.HeaderAcceptEncoding: "identity"}

	for range 2 {
		resp, body := request(t, http.MethodHead, ts.URL+"/asset", headers)
		assertOutcome(t, resp, StatusMiss)
		zhtest.AssertEqual(t, 0, len(body))
	}
	zhtest.AssertEqual(t, 0, store.objects())

	get(t, ts.URL+"/asset", headers)
	resp, body := request(t, http.MethodHead, ts.URL+"/asset", headers)
	assertOutcome(t, resp, StatusHit)
	zhtest.AssertEqual(t, 0, len(body))
	zhtest.AssertEqual(t, int32(3), hits.Load())
	zhtest.AssertEqual(t, 1, store.objects())
}

func TestQueryStringIsPartOfKey(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	t.Cleanup(origin.Close)

	ts, _ := newEdge(t, origin.Config.Handler, testConfig())
	get(t, ts.URL+"/find?q=one", nil)
	get(t, ts.URL+"/find?q=two", nil)

	zhtest.AssertEqual(t, int32(2), hits.Load())
}

func TestVarySeparatesEntries(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	t.Cleanup(origin.Close)

	ts, _ := newEdge(t, origin.Config.Handler, testConfig())
	resp, _ := get(t, ts.URL+"/vary", map[string]string{httpx.HeaderAcceptLanguage: "en"})
	assertOutcome(t, resp, StatusMiss)
	resp, _ = get(t, ts.URL+"/vary", map[string]string{httpx.HeaderAcceptLanguage: "fr"})
	assertOutcome(t, resp, StatusMiss)

	zhtest.AssertEqual(t, int32(2), hits.Load())
}

func TestOriginVarySeparatesEntries(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
		w.Header().Set(httpx.HeaderVary, httpx.HeaderAcceptLanguage)
		_, _ = fmt.Fprintf(w, "lang=%s", r.Header.Get(httpx.HeaderAcceptLanguage))
	}))
	t.Cleanup(origin.Close)

	cfg := testConfig()
	cfg.Vary = []string{httpx.HeaderAcceptEncoding}
	ts, store := newEdge(t, origin.Config.Handler, cfg)

	headers := map[string]string{httpx.HeaderAcceptLanguage: "en"}
	resp, body := get(t, ts.URL+"/page", headers)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, "lang=en", body)
	zhtest.AssertEqual(t, httpx.HeaderAcceptLanguage, resp.Header.Get(httpx.HeaderVary))

	resp, body = get(t, ts.URL+"/page", map[string]string{httpx.HeaderAcceptLanguage: "fr"})
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, "lang=fr", body)

	resp, body = get(t, ts.URL+"/page", headers)
	assertOutcome(t, resp, StatusHit)
	zhtest.AssertEqual(t, "lang=en", body)
	zhtest.AssertEqual(t, int32(2), hits.Load())
	zhtest.AssertEqual(t, 2, store.objects())
}

func TestOriginVaryStarNotCached(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
		w.Header().Set(httpx.HeaderVary, "*")
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())
	for range 2 {
		resp, _ := get(t, ts.URL+"/page", nil)
		assertOutcome(t, resp, StatusMiss)
	}
	zhtest.AssertEqual(t, int32(2), hits.Load())
	zhtest.AssertEqual(t, 0, store.objects())
}

func TestOriginOptOutNotCached(t *testing.T) {
	for _, cc := range []string{httpx.CacheControlNoStore, cacheControlPrivate60} {
		t.Run(cc, func(t *testing.T) {
			var hits atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set(httpx.HeaderCacheControl, cc)
			}))
			t.Cleanup(origin.Close)

			ts, store := newEdge(t, origin.Config.Handler, testConfig())
			for range 2 {
				resp, _ := get(t, ts.URL+"/private", nil)
				assertOutcome(t, resp, StatusMiss)
			}
			zhtest.AssertEqual(t, int32(2), hits.Load())
			zhtest.AssertEqual(t, 0, store.objects())
		})
	}
}

func TestSMaxAgeWinsOverMaxAge(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set(httpx.HeaderCacheControl, cacheControlSMaxAge)
		_, _ = w.Write([]byte("body"))
	}))
	t.Cleanup(origin.Close)

	cfg := testConfig()
	cfg.TTL = time.Second
	ts, store := newEdge(t, origin.Config.Handler, cfg)

	resp, _ := get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, cacheControlSMaxAge, resp.Header.Get(httpx.HeaderCacheControl))

	store.rewind(2 * time.Second)
	resp, _ = get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusHit)
	zhtest.AssertEqual(t, int32(1), hits.Load())
}

func TestExpiresFreshness(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		now := time.Now().UTC().Truncate(time.Second)
		w.Header().Set(httpx.HeaderDate, now.Format(http.TimeFormat))
		w.Header().Set(httpx.HeaderExpires, now.Add(2*time.Second).Format(http.TimeFormat))
		_, _ = w.Write([]byte("body"))
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())

	resp, _ := get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertNotEmpty(t, resp.Header.Get(httpx.HeaderExpires))
	zhtest.AssertEmpty(t, resp.Header.Get(httpx.HeaderCacheControl))

	resp, _ = get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusHit)

	store.rewind(3 * time.Second)
	resp, _ = get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, int32(2), hits.Load())
}

func TestClientConditional304(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
		w.Header().Set(httpx.HeaderETag, `"origin-v1"`)
		_, _ = w.Write([]byte("hello"))
	}))
	t.Cleanup(origin.Close)

	ts, _ := newEdge(t, origin.Config.Handler, testConfig())
	get(t, ts.URL+"/asset", nil)

	for _, tags := range []string{`"origin-v1"`, `W/"origin-v1"`, `"other", "origin-v1"`} {
		resp, body := get(t, ts.URL+"/asset", map[string]string{httpx.HeaderIfNoneMatch: tags})
		zhtest.AssertEqual(t, http.StatusNotModified, resp.StatusCode)
		assertOutcome(t, resp, StatusHit)
		zhtest.AssertEqual(t, `"origin-v1"`, resp.Header.Get(httpx.HeaderETag))
		zhtest.AssertEqual(t, 0, len(body))
	}
}

func TestIfModifiedSince304(t *testing.T) {
	lastModified := "Mon, 01 Jan 2024 00:00:00 GMT"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
		w.Header().Set(httpx.HeaderLastModified, lastModified)
		_, _ = w.Write([]byte("hello"))
	}))
	t.Cleanup(origin.Close)

	ts, _ := newEdge(t, origin.Config.Handler, testConfig())
	get(t, ts.URL+"/asset", nil)

	resp, body := get(t, ts.URL+"/asset", map[string]string{httpx.HeaderIfModifiedSince: lastModified})
	zhtest.AssertEqual(t, http.StatusNotModified, resp.StatusCode)
	assertOutcome(t, resp, StatusHit)
	zhtest.AssertEqual(t, 0, len(body))
}

func TestRevalidation304(t *testing.T) {
	var hits, notModified atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set(httpx.HeaderCacheControl, cacheControlMaxAge1)
		w.Header().Set(httpx.HeaderETag, `"v1"`)
		if r.Header.Get(httpx.HeaderIfNoneMatch) == `"v1"` {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set(httpx.HeaderAge, "30")
		_, _ = fmt.Fprintf(w, "body-%d", hits.Load())
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())

	resp, body := get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, "body-1", body)

	store.rewind(2 * time.Second)
	resp, body = get(t, ts.URL+"/asset", nil)
	zhtest.AssertEqual(t, http.StatusOK, resp.StatusCode)
	assertOutcome(t, resp, StatusRevalidated)
	zhtest.AssertEqual(t, "body-1", body)
	zhtest.AssertEqual(t, `"v1"`, resp.Header.Get(httpx.HeaderETag))
	// A successful validation resets the stored age.
	age, err := strconv.Atoi(resp.Header.Get(httpx.HeaderAge))
	zhtest.AssertNoError(t, err)
	zhtest.AssertTrue(t, age < 30)
	zhtest.AssertEqual(t, int32(1), notModified.Load())
	zhtest.AssertEqual(t, int32(2), hits.Load())

	resp, body = get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusHit)
	zhtest.AssertEqual(t, "body-1", body)
	zhtest.AssertEqual(t, int32(2), hits.Load())
}

func TestNoCacheResponseRevalidatesEveryTime(t *testing.T) {
	var hits, notModified atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set(httpx.HeaderCacheControl, httpx.CacheControlNoCache)
		w.Header().Set(httpx.HeaderETag, `"v1"`)
		if r.Header.Get(httpx.HeaderIfNoneMatch) == `"v1"` {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = fmt.Fprintf(w, "body-%d", hits.Load())
	}))
	t.Cleanup(origin.Close)

	ts, _ := newEdge(t, origin.Config.Handler, testConfig())

	resp, body := get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, "body-1", body)

	for range 2 {
		resp, body = get(t, ts.URL+"/asset", nil)
		assertOutcome(t, resp, StatusRevalidated)
		zhtest.AssertEqual(t, "body-1", body)
	}
	zhtest.AssertEqual(t, int32(3), hits.Load())
	zhtest.AssertEqual(t, int32(2), notModified.Load())
}

func TestRequestNoCacheRevalidates(t *testing.T) {
	var hits, notModified atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
		w.Header().Set(httpx.HeaderETag, `"v1"`)
		if r.Header.Get(httpx.HeaderIfNoneMatch) == `"v1"` {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = fmt.Fprintf(w, "body-%d", hits.Load())
	}))
	t.Cleanup(origin.Close)

	ts, _ := newEdge(t, origin.Config.Handler, testConfig())

	get(t, ts.URL+"/asset", nil)
	resp, body := get(t, ts.URL+"/asset", map[string]string{httpx.HeaderCacheControl: httpx.CacheControlNoCache})
	assertOutcome(t, resp, StatusRevalidated)
	zhtest.AssertEqual(t, "body-1", body)

	resp, _ = get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusHit)
	zhtest.AssertEqual(t, int32(1), notModified.Load())
}

func TestStaleWhileRevalidate(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set(httpx.HeaderCacheControl, cacheControlSWR)
		_, _ = fmt.Fprintf(w, "body-%d", hits.Load())
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())

	resp, body := get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, "body-1", body)

	store.rewind(2 * time.Second)
	resp, body = get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusStale)
	zhtest.AssertEqual(t, "body-1", body)

	// The background refresh replaces the entry.
	waitFor(t, 2*time.Second, func() bool {
		resp, body = get(t, ts.URL+"/asset", nil)
		return strings.Contains(resp.Header.Get(DefaultCacheStatusHeader), "hit") && body == "body-2"
	})
	zhtest.AssertEqual(t, int32(2), hits.Load())
}

func TestStaleIfErrorWithoutValidators(t *testing.T) {
	var fail atomic.Bool
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set(httpx.HeaderCacheControl, cacheControlSIE)
		_, _ = w.Write([]byte("body-1"))
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())

	get(t, ts.URL+"/asset", nil)
	store.rewind(2 * time.Second)
	fail.Store(true)

	resp, body := get(t, ts.URL+"/asset", nil)
	zhtest.AssertEqual(t, http.StatusOK, resp.StatusCode)
	assertOutcome(t, resp, StatusStale)
	zhtest.AssertEqual(t, "body-1", body)
}

func TestStaleIfErrorOnRevalidation(t *testing.T) {
	var fail atomic.Bool
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set(httpx.HeaderCacheControl, cacheControlSIE)
		w.Header().Set(httpx.HeaderETag, `"v1"`)
		_, _ = w.Write([]byte("body-1"))
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())

	get(t, ts.URL+"/asset", nil)
	store.rewind(2 * time.Second)
	fail.Store(true)

	resp, body := get(t, ts.URL+"/asset", nil)
	zhtest.AssertEqual(t, http.StatusOK, resp.StatusCode)
	assertOutcome(t, resp, StatusStale)
	zhtest.AssertEqual(t, "body-1", body)
}

func TestMustRevalidateBlocksStale(t *testing.T) {
	var fail atomic.Bool
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set(httpx.HeaderCacheControl, cacheControlSIEMustRevalidate)
		w.Header().Set(httpx.HeaderETag, `"v1"`)
		_, _ = w.Write([]byte("body-1"))
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())

	get(t, ts.URL+"/asset", nil)
	store.rewind(2 * time.Second)
	fail.Store(true)

	resp, body := get(t, ts.URL+"/asset", nil)
	zhtest.AssertEqual(t, http.StatusInternalServerError, resp.StatusCode)
	zhtest.AssertContains(t, resp.Header.Get(DefaultCacheStatusHeader), "fwd-status=500")
	zhtest.AssertNotEqual(t, "body-1", body)
}

func TestInvalidationOnUnsafeMethod(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
		_, _ = fmt.Fprintf(w, "body-%d", hits.Load())
	}))
	t.Cleanup(origin.Close)

	ts, _ := newEdge(t, origin.Config.Handler, testConfig())

	resp, body := get(t, ts.URL+"/resource", nil)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, "body-1", body)

	resp, _ = get(t, ts.URL+"/resource", nil)
	assertOutcome(t, resp, StatusHit)

	postResp, err := http.Post(ts.URL+"/resource", "text/plain", strings.NewReader("update"))
	zhtest.AssertNoError(t, err)
	zhtest.AssertEqual(t, http.StatusOK, postResp.StatusCode)
	_ = postResp.Body.Close()

	resp, body = get(t, ts.URL+"/resource", nil)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, "body-3", body)
}

func TestFailedUnsafeMethodDoesNotInvalidate(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		hits.Add(1)
		w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
		_, _ = fmt.Fprintf(w, "body-%d", hits.Load())
	}))
	t.Cleanup(origin.Close)

	ts, _ := newEdge(t, origin.Config.Handler, testConfig())

	get(t, ts.URL+"/resource", nil)
	resp, _ := get(t, ts.URL+"/resource", nil)
	assertOutcome(t, resp, StatusHit)

	postResp, err := http.Post(ts.URL+"/resource", "text/plain", strings.NewReader("update"))
	zhtest.AssertNoError(t, err)
	zhtest.AssertEqual(t, http.StatusInternalServerError, postResp.StatusCode)
	_ = postResp.Body.Close()

	resp, _ = get(t, ts.URL+"/resource", nil)
	assertOutcome(t, resp, StatusHit)
}

func TestOnlyIfCached(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
		_, _ = w.Write([]byte("body"))
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())
	headers := map[string]string{httpx.HeaderCacheControl: "only-if-cached"}

	resp, _ := get(t, ts.URL+"/asset", headers)
	zhtest.AssertEqual(t, http.StatusGatewayTimeout, resp.StatusCode)
	zhtest.AssertEqual(t, int32(0), hits.Load())

	get(t, ts.URL+"/asset", nil)
	resp, body := get(t, ts.URL+"/asset", headers)
	zhtest.AssertEqual(t, http.StatusOK, resp.StatusCode)
	assertOutcome(t, resp, StatusHit)
	zhtest.AssertEqual(t, "body", body)

	store.rewind(2 * time.Minute)
	resp, _ = get(t, ts.URL+"/asset", headers)
	zhtest.AssertEqual(t, http.StatusGatewayTimeout, resp.StatusCode)
	zhtest.AssertEqual(t, int32(1), hits.Load())
}

func TestAgeHeaderFromOrigin(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
		w.Header().Set(httpx.HeaderAge, "30")
		_, _ = w.Write([]byte("body"))
	}))
	t.Cleanup(origin.Close)

	ts, _ := newEdge(t, origin.Config.Handler, testConfig())

	resp, _ := get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusMiss)

	resp, _ = get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusHit)
	age, err := strconv.Atoi(resp.Header.Get(httpx.HeaderAge))
	zhtest.AssertNoError(t, err)
	zhtest.AssertTrue(t, age >= 30)
}

func TestOriginAgeCountsAgainstFreshness(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set(httpx.HeaderCacheControl, cacheControlMaxAge10)
		w.Header().Set(httpx.HeaderAge, "30")
		_, _ = fmt.Fprintf(w, "body-%d", hits.Load())
	}))
	t.Cleanup(origin.Close)

	ts, _ := newEdge(t, origin.Config.Handler, testConfig())

	resp, _ := get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusMiss)

	// The response arrived already older than its max-age.
	resp, body := get(t, ts.URL+"/asset", nil)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, "body-2", body)
	zhtest.AssertEqual(t, int32(2), hits.Load())
}

func TestRangeRequestsBypass(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())
	for range 2 {
		resp, _ := get(t, ts.URL+"/video", map[string]string{httpx.HeaderRange: "bytes=0-10"})
		assertOutcome(t, resp, StatusBypass)
	}

	zhtest.AssertEqual(t, int32(2), hits.Load())
	zhtest.AssertEqual(t, 0, store.objects())
}

func TestStreamingResponseNotCached(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		zhtest.AssertTrue(t, ok)
		_, _ = w.Write([]byte("one"))
		flusher.Flush()
		_, _ = w.Write([]byte("two"))
	}))
	t.Cleanup(origin.Close)

	ts, store := newEdge(t, origin.Config.Handler, testConfig())

	resp, body := get(t, ts.URL+"/stream", nil)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, "onetwo", body)
	zhtest.AssertEqual(t, 0, store.objects())
}

type memTagIndex struct {
	mu   sync.Mutex
	tags map[string]map[string]bool
}

func newMemTagIndex() *memTagIndex {
	return &memTagIndex{tags: make(map[string]map[string]bool)}
}

func (i *memTagIndex) Add(_ context.Context, key string, tags []string, _ time.Duration) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, tag := range tags {
		if i.tags[tag] == nil {
			i.tags[tag] = make(map[string]bool)
		}
		i.tags[tag][key] = true
	}
	return nil
}

func (i *memTagIndex) Keys(_ context.Context, tag string) ([]string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	keys := make([]string, 0, len(i.tags[tag]))
	for key := range i.tags[tag] {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys, nil
}

func (i *memTagIndex) Remove(_ context.Context, tag string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.tags, tag)
	return nil
}

func TestPurgeURL(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
		_, _ = fmt.Fprintf(w, "body-%d", hits.Load())
	}))
	t.Cleanup(origin.Close)

	store := newMemStore()
	mw := NewMiddleware(store, testConfig())
	ts := httptest.NewServer(mw.Handle(origin.Config.Handler))
	t.Cleanup(ts.Close)

	get(t, ts.URL+"/res", nil)
	resp, _ := get(t, ts.URL+"/res", nil)
	assertOutcome(t, resp, StatusHit)

	target, err := url.Parse(ts.URL + "/res")
	zhtest.AssertNoError(t, err)
	zhtest.AssertNoError(t, mw.PurgeURL(context.Background(), target.String()))

	resp, body := get(t, ts.URL+"/res", nil)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, "body-2", body)

	zhtest.AssertError(t, mw.PurgeURL(context.Background(), "not-a-url"))
	zhtest.AssertError(t, mw.PurgeURL(context.Background(), "/relative"))
}

func TestPurgeTag(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
		switch r.URL.Path {
		case "/a", "/b":
			w.Header().Set(DefaultTagsHeader, "group shared")
		default:
			w.Header().Set(DefaultTagsHeader, "other")
		}
		_, _ = fmt.Fprintf(w, "%s-%d", r.URL.Path, hits.Load())
	}))
	t.Cleanup(origin.Close)

	index := newMemTagIndex()
	cfg := testConfig()
	cfg.TagIndex = index
	store := newMemStore()
	mw := NewMiddleware(store, cfg)
	ts := httptest.NewServer(mw.Handle(origin.Config.Handler))
	t.Cleanup(ts.Close)

	get(t, ts.URL+"/a", nil)
	get(t, ts.URL+"/b", nil)
	get(t, ts.URL+"/c", nil)

	resp, _ := get(t, ts.URL+"/a", nil)
	assertOutcome(t, resp, StatusHit)
	zhtest.AssertEmpty(t, resp.Header.Get(DefaultTagsHeader))

	purged, err := mw.PurgeTag(context.Background(), "group")
	zhtest.AssertNoError(t, err)
	zhtest.AssertEqual(t, 2, purged)

	// The tag set is removed after a purge.
	keys, err := index.Keys(context.Background(), "group")
	zhtest.AssertNoError(t, err)
	zhtest.AssertEqual(t, 0, len(keys))

	for _, path := range []string{"/a", "/b"} {
		resp, _ := get(t, ts.URL+path, nil)
		assertOutcome(t, resp, StatusMiss)
	}
	resp, _ = get(t, ts.URL+"/c", nil)
	assertOutcome(t, resp, StatusHit)
}

func TestPurgeTagUnconfigured(t *testing.T) {
	cfg := testConfig()
	cfg.TagIndex = nil
	mw := NewMiddleware(newMemStore(), cfg)
	_, err := mw.PurgeTag(context.Background(), "group")
	zhtest.AssertError(t, err)
}

func TestPurgeURLWithoutTagIndex(t *testing.T) {
	cfg := testConfig()
	cfg.TagIndex = nil
	mw := NewMiddleware(newMemStore(), cfg)
	zhtest.AssertNoError(t, mw.PurgeURL(context.Background(), "http://example.com/asset"))
}

func TestParseTags(t *testing.T) {
	zhtest.AssertEqual(t, []string{"a", "b", "c"}, parseTags([]string{"a b", "c a"}))
	zhtest.AssertEqual(t, 0, len(parseTags(nil)))
}

func TestSignedURLsShareCacheEntry(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = fmt.Fprintf(w, "body-%d", hits.Load())
	}))
	t.Cleanup(origin.Close)

	secret := []byte("test-secret-0123456789abcdef012345")
	signer := signedurl.NewSigner(signedurl.Config{Secret: secret})

	store := newMemStore()
	handler := New(store, testConfig())(origin.Config.Handler)
	handler = signer.Middleware()(handler)

	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	first, err := signer.Sign(ts.URL+"/asset", http.MethodGet, time.Now().Add(time.Minute))
	zhtest.AssertNoError(t, err)
	second, err := signer.Sign(ts.URL+"/asset", http.MethodGet, time.Now().Add(2*time.Minute))
	zhtest.AssertNoError(t, err)

	resp, body := get(t, first, nil)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, "body-1", body)

	resp, body = get(t, second, nil)
	assertOutcome(t, resp, StatusHit)
	zhtest.AssertEqual(t, "body-1", body)
	zhtest.AssertEqual(t, int32(1), hits.Load())
}

func TestNormalizeAcceptEncoding(t *testing.T) {
	zhtest.AssertEqual(t, "", normalizeAcceptEncoding(""))
	zhtest.AssertEqual(t, "br,gzip", normalizeAcceptEncoding("GZIP, br"))
	zhtest.AssertEqual(t, httpx.ContentEncodingGzip, normalizeAcceptEncoding("gzip, gzip"))
	zhtest.AssertEqual(t, "br;q=0.8,gzip;q=0.5", normalizeAcceptEncoding("gzip;q=0.5, br;q=0.8"))
}

func TestAcceptEncodingOrderDoesNotFragmentCache(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = fmt.Fprintf(w, "body-%d", hits.Load())
	}))
	t.Cleanup(origin.Close)

	ts, _ := newEdge(t, origin.Config.Handler, testConfig())

	resp, _ := get(t, ts.URL+"/asset", map[string]string{httpx.HeaderAcceptEncoding: "gzip, br"})
	assertOutcome(t, resp, StatusMiss)

	resp, _ = get(t, ts.URL+"/asset", map[string]string{httpx.HeaderAcceptEncoding: "br,gzip"})
	assertOutcome(t, resp, StatusHit)
	zhtest.AssertEqual(t, int32(1), hits.Load())
}

func TestContentEncodingAddsVary(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
		w.Header().Set(httpx.HeaderContentEncoding, httpx.ContentEncodingGzip)
		_, _ = w.Write([]byte("encoded"))
	}))
	t.Cleanup(origin.Close)

	cfg := testConfig()
	// Accept-Encoding is deliberately not configured: the middleware must
	// add it because the response is content-coded.
	cfg.Vary = []string{httpx.HeaderAcceptLanguage}
	ts, _ := newEdge(t, origin.Config.Handler, cfg)

	headers := map[string]string{httpx.HeaderAcceptEncoding: httpx.ContentEncodingGzip}
	resp, body := get(t, ts.URL+"/asset", headers)
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, "encoded", body)
	zhtest.AssertContains(t, strings.Join(resp.Header.Values(httpx.HeaderVary), ", "), httpx.HeaderAcceptEncoding)

	resp, body = get(t, ts.URL+"/asset", headers)
	assertOutcome(t, resp, StatusHit)
	zhtest.AssertEqual(t, "encoded", body)
	zhtest.AssertContains(t, strings.Join(resp.Header.Values(httpx.HeaderVary), ", "), httpx.HeaderAcceptEncoding)

	resp, _ = get(t, ts.URL+"/asset", map[string]string{httpx.HeaderAcceptEncoding: httpx.ContentEncodingBrotli})
	assertOutcome(t, resp, StatusMiss)
	zhtest.AssertEqual(t, int32(2), hits.Load())
}

type testSpan struct {
	mu    sync.Mutex
	attrs []trace.Attribute
}

func (s *testSpan) End()                                    {}
func (s *testSpan) SetStatus(trace.Code, string)            {}
func (s *testSpan) RecordError(error, ...trace.ErrorOption) {}

func (s *testSpan) SetAttributes(attrs ...trace.Attribute) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attrs = append(s.attrs, attrs...)
}

func (s *testSpan) values(key string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var values []string
	for _, attr := range s.attrs {
		if attr.Key == key {
			if value, ok := attr.Value.(string); ok {
				values = append(values, value)
			}
		}
	}
	return values
}

func TestSpanCacheStatus(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(httpx.HeaderCacheControl, cacheControl60)
		_, _ = w.Write([]byte("body"))
	}))
	t.Cleanup(origin.Close)

	handler := New(newMemStore(), testConfig())(origin.Config.Handler)
	span := &testSpan{}

	serve := func() {
		req := httptest.NewRequest(http.MethodGet, "http://edge.example/asset", nil)
		req = req.WithContext(trace.ContextWithSpan(req.Context(), span))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
	}

	serve()
	serve()
	zhtest.AssertEqual(t, []string{"miss", "hit"}, span.values("cache.status"))
}
