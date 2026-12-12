// Command origin is a demo origin for the edge cache. Query parameters shape
// the response headers so the edge's behavior can be exercised:
//
//	?max-age=30        Cache-Control: public, max-age=30
//	?s-maxage=30       Cache-Control: public, s-maxage=30
//	?no-store=1        Cache-Control: no-store
//	?no-cache=1        Cache-Control: no-cache
//	?private=1         Cache-Control: private, max-age=60
//	?must-revalidate=1 adds must-revalidate
//	?swr=30            adds stale-while-revalidate=30
//	?sie=30            adds stale-if-error=30
//	?age=30            sets Age (simulates an upstream cache)
//	?expires=30        adds Expires=Date+30s (and no Cache-Control)
//	?vary=Accept-Language  sets Vary
//	?etag=1            adds a static ETag and answers matching conditionals with 304
//	?last-modified=1   adds a static Last-Modified and answers conditionals with 304
//	?tags=home,assets  sets Surrogate-Key to "home assets"
//	?gzip=1            gzips the JSON body when the client accepts gzip
//	?set-cookie=1      sets a session cookie (must not be cached)
//	?fail=1            returns 500
//	?delay=200ms       sleeps before responding
package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	zh "go.zerohttp.dev/zerohttp/v2"
	"go.zerohttp.dev/zerohttp/v2/httpx"

	"go.zerohttp.dev/example-edge-cache/internal/edgecache"
)

const staticLastModified = "Mon, 01 Jan 2024 00:00:00 GMT"

func main() {
	bindAddr := flag.String("bind-addr", ":8081", "HTTP server address")
	name := flag.String("name", "origin", "origin instance name")
	flag.Parse()

	var requests atomic.Int64

	app := zh.New(zh.Config{
		HTTP: zh.HTTPConfig{Server: &http.Server{Addr: *bindAddr}},
	})

	app.GET("/health", zh.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		return zh.R.Text(w, http.StatusOK, "ok")
	}))

	handler := zh.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		query := r.URL.Query()

		if query.Get("fail") == "1" {
			return zh.NewProblemDetail(http.StatusInternalServerError, "simulated origin failure")
		}
		if raw := query.Get("delay"); raw != "" {
			delay, err := time.ParseDuration(raw)
			if err != nil {
				return zh.NewProblemDetail(http.StatusBadRequest, "invalid delay")
			}
			select {
			case <-time.After(min(delay, 5*time.Second)):
			case <-r.Context().Done():
				return r.Context().Err()
			}
		}

		now := time.Now().UTC()
		if raw := query.Get("age"); raw != "" {
			if seconds, err := strconv.Atoi(raw); err == nil && seconds >= 0 {
				w.Header().Set(httpx.HeaderAge, strconv.Itoa(seconds))
			}
		}
		if raw := query.Get("expires"); raw != "" {
			if seconds, err := strconv.Atoi(raw); err == nil {
				w.Header().Set(httpx.HeaderDate, now.Format(http.TimeFormat))
				w.Header().Set(httpx.HeaderExpires, now.Add(time.Duration(seconds)*time.Second).Format(http.TimeFormat))
			}
		} else {
			w.Header().Set(httpx.HeaderCacheControl, cacheControl(query))
		}
		if vary := query.Get("vary"); vary != "" {
			w.Header().Set(httpx.HeaderVary, vary)
		}
		if query.Get("etag") == "1" {
			w.Header().Set(httpx.HeaderETag, `"origin-v1"`)
		}
		if query.Get("last-modified") == "1" {
			w.Header().Set(httpx.HeaderLastModified, staticLastModified)
		}
		if tags := query.Get("tags"); tags != "" {
			w.Header().Set(edgecache.DefaultTagsHeader, strings.ReplaceAll(tags, ",", " "))
		}

		if notModified(r, query) {
			w.WriteHeader(http.StatusNotModified)
			return nil
		}

		if query.Get("set-cookie") == "1" {
			http.SetCookie(w, &http.Cookie{
				Name:     "session",
				Value:    "abc123",
				Path:     "/",
				HttpOnly: true,
				Secure:   true,
			})
		}
		w.Header().Set("X-Origin", *name)

		payload := zh.M{
			"origin":          *name,
			"path":            r.URL.Path,
			"query":           r.URL.RawQuery,
			"origin_requests": requests.Add(1),
			"generated_at":    time.Now().UTC().Format(time.RFC3339Nano),
		}
		if query.Get("gzip") == "1" && strings.Contains(r.Header.Get(httpx.HeaderAcceptEncoding), httpx.ContentEncodingGzip) {
			w.Header().Set(httpx.HeaderContentEncoding, httpx.ContentEncodingGzip)
			w.Header().Set(httpx.HeaderContentType, httpx.MIMEApplicationJSON)
			gz := gzip.NewWriter(w)
			_ = json.NewEncoder(gz).Encode(payload)
			_ = gz.Close()
			return nil
		}
		return zh.R.JSON(w, http.StatusOK, payload)
	})

	app.GET("/{path...}", handler)
	app.POST("/{path...}", handler)
	app.PUT("/{path...}", handler)
	app.PATCH("/{path...}", handler)
	app.DELETE("/{path...}", handler)
	app.OPTIONS("/{path...}", handler)

	log.Fatal(app.Start(context.Background()))
}

// notModified evaluates the request's conditional headers against the static
// validators this demo origin emits.
func notModified(r *http.Request, query url.Values) bool {
	if query.Get("etag") == "1" {
		if mt := r.Header.Get(httpx.HeaderIfNoneMatch); strings.Contains(mt, `"origin-v1"`) || mt == "*" {
			return true
		}
	}
	if query.Get("last-modified") == "1" {
		if ims := r.Header.Get(httpx.HeaderIfModifiedSince); ims != "" {
			since, err := http.ParseTime(ims)
			if err == nil {
				lastModified, _ := http.ParseTime(staticLastModified)
				return !lastModified.After(since)
			}
		}
	}
	return false
}

func cacheControl(query url.Values) string {
	get := func(key string) string {
		if values := query[key]; len(values) > 0 {
			return values[0]
		}
		return ""
	}

	switch {
	case get("no-store") == "1":
		return httpx.CacheControlNoStore
	case get("no-cache") == "1":
		return httpx.CacheControlNoCache
	case get("private") == "1":
		return httpx.CacheControlPrivate + ", " + httpx.CacheControlMaxAge + "=60"
	}

	directive := "public, max-age=60"
	if raw := get("s-maxage"); raw != "" {
		if seconds, err := strconv.Atoi(raw); err == nil {
			directive = "public, s-maxage=" + strconv.Itoa(seconds)
		}
	} else if raw := get("max-age"); raw != "" {
		if seconds, err := strconv.Atoi(raw); err == nil {
			directive = "public, max-age=" + strconv.Itoa(seconds)
		}
	}

	if get("must-revalidate") == "1" {
		directive += ", " + httpx.CacheControlMustRevalidate
	}
	if raw := get("swr"); raw != "" {
		if seconds, err := strconv.Atoi(raw); err == nil {
			directive += ", stale-while-revalidate=" + strconv.Itoa(seconds)
		}
	}
	if raw := get("sie"); raw != "" {
		if seconds, err := strconv.Atoi(raw); err == nil {
			directive += ", stale-if-error=" + strconv.Itoa(seconds)
		}
	}
	return directive
}
