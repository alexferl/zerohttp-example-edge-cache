package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alexferl/zerohttp/httpx"
	zhcache "github.com/alexferl/zerohttp/middleware/cache"
	"github.com/alexferl/zerohttp/zhtest"

	"github.com/alexferl/zerohttp-example-edge-cache/internal/edgecache"
)

func TestAuthorized(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, purgePath, nil)
	zhtest.AssertFalse(t, authorized(req, "token"))

	req.Header.Set(httpx.HeaderAuthorization, httpx.AuthSchemeBearer+" wrong")
	zhtest.AssertFalse(t, authorized(req, "token"))

	req.Header.Set(httpx.HeaderAuthorization, httpx.AuthSchemeBearer+" token")
	zhtest.AssertTrue(t, authorized(req, "token"))
}

func testAdmin(t *testing.T, cfg edgecache.Config) *edgecache.Middleware {
	t.Helper()
	if cfg.TTL <= 0 {
		cfg.TTL = time.Minute
	}
	if cfg.MaxObjectBytes <= 0 {
		cfg.MaxObjectBytes = 1 << 20
	}
	return edgecache.NewMiddleware(zhcache.NewMemoryStore(100), cfg)
}

func doPurge(t *testing.T, handler http.Handler, body string, withToken bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, purgePath, strings.NewReader(body))
	if withToken {
		req.Header.Set(httpx.HeaderAuthorization, httpx.AuthSchemeBearer+" token")
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestPurgeHandlerAuth(t *testing.T) {
	handler := purgeHandler("token", testAdmin(t, edgecache.Config{}))

	rec := doPurge(t, handler, `{"url":"http://edge.example/asset"}`, false)
	zhtest.AssertEqual(t, http.StatusUnauthorized, rec.Code)
}

func TestPurgeHandlerBadRequests(t *testing.T) {
	handler := purgeHandler("token", testAdmin(t, edgecache.Config{}))

	tests := []struct {
		name string
		body string
	}{
		{"invalid json", `{`},
		{"unknown field", `{"path":"/asset"}`},
		{"neither", `{}`},
		{"both", `{"url":"http://edge.example/asset","tag":"group"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := doPurge(t, handler, tt.body, true)
			zhtest.AssertEqual(t, http.StatusBadRequest, rec.Code)
		})
	}
}

func TestPurgeHandlerURL(t *testing.T) {
	handler := purgeHandler("token", testAdmin(t, edgecache.Config{TagIndex: &noopTagIndex{}}))

	rec := doPurge(t, handler, `{"url":"http://edge.example/asset"}`, true)
	zhtest.AssertEqual(t, http.StatusOK, rec.Code)

	var response map[string]any
	zhtest.AssertNoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	zhtest.AssertEqual(t, "url", response["purged"])
	zhtest.AssertEqual(t, "http://edge.example/asset", response["url"])
}

func TestPurgeHandlerInvalidURL(t *testing.T) {
	handler := purgeHandler("token", testAdmin(t, edgecache.Config{}))

	rec := doPurge(t, handler, `{"url":"not-a-url"}`, true)
	zhtest.AssertEqual(t, http.StatusBadRequest, rec.Code)
}

func TestPurgeHandlerTag(t *testing.T) {
	t.Run("unconfigured", func(t *testing.T) {
		handler := purgeHandler("token", testAdmin(t, edgecache.Config{}))
		rec := doPurge(t, handler, `{"tag":"group"}`, true)
		zhtest.AssertEqual(t, http.StatusInternalServerError, rec.Code)
	})

	t.Run("configured", func(t *testing.T) {
		handler := purgeHandler("token", testAdmin(t, edgecache.Config{TagIndex: &noopTagIndex{}}))
		rec := doPurge(t, handler, `{"tag":"group"}`, true)
		zhtest.AssertEqual(t, http.StatusOK, rec.Code)

		var response map[string]any
		zhtest.AssertNoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		zhtest.AssertEqual(t, "tag", response["purged"])
		zhtest.AssertEqual(t, float64(0), response["keys"])
	})
}

type noopTagIndex struct{}

func (*noopTagIndex) Add(context.Context, string, []string, time.Duration) error { return nil }
func (*noopTagIndex) Keys(context.Context, string) ([]string, error)             { return nil, nil }
func (*noopTagIndex) Remove(context.Context, string) error                       { return nil }
