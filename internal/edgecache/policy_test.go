package edgecache

import (
	"net/http"
	"testing"
	"time"

	"github.com/alexferl/zerohttp/httpx"
	zhcache "github.com/alexferl/zerohttp/middleware/cache"
	"github.com/alexferl/zerohttp/zhtest"
)

func TestStatusCacheable(t *testing.T) {
	zhtest.AssertTrue(t, statusCacheable(http.StatusOK, zhcache.Directives{}))
	zhtest.AssertTrue(t, statusCacheable(http.StatusNotFound, zhcache.Directives{}))
	zhtest.AssertTrue(t, statusCacheable(http.StatusPermanentRedirect, zhcache.Directives{}))
	zhtest.AssertFalse(t, statusCacheable(http.StatusInternalServerError, zhcache.Directives{}))
	zhtest.AssertFalse(t, statusCacheable(http.StatusFound, zhcache.Directives{}))
	zhtest.AssertFalse(t, statusCacheable(http.StatusTemporaryRedirect, zhcache.Directives{}))

	maxAge := time.Minute
	zhtest.AssertTrue(t, statusCacheable(http.StatusFound, zhcache.Directives{MaxAge: &maxAge}))
	zhtest.AssertTrue(t, statusCacheable(http.StatusTemporaryRedirect, zhcache.Directives{MaxAge: &maxAge}))
	zhtest.AssertTrue(t, statusCacheable(http.StatusFound, zhcache.Directives{SMaxAge: &maxAge}))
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
