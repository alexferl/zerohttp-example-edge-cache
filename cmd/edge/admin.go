package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/alexferl/zerohttp/httpx"

	"github.com/alexferl/zerohttp-example-edge-cache/internal/config"
	"github.com/alexferl/zerohttp-example-edge-cache/internal/edgecache"
)

// adminServer is the purge control plane. It is only started when a token is
// configured.
type adminServer struct {
	srv *http.Server
}

const purgePath = "/purge"

func newAdmin(cfg config.AdminConfig, mw *edgecache.Middleware) *adminServer {
	if cfg.Token == "" {
		return nil
	}
	mux := http.NewServeMux()
	mux.Handle(http.MethodPost+" "+purgePath, purgeHandler(cfg.Token, mw))
	return &adminServer{srv: &http.Server{
		Addr:              cfg.Addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}}
}

func (a *adminServer) Start() error {
	if err := a.srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (a *adminServer) Shutdown(ctx context.Context) error {
	return a.srv.Shutdown(ctx)
}

type purgeRequest struct {
	URL string `json:"url"`
	Tag string `json:"tag"`
}

func purgeHandler(token string, mw *edgecache.Middleware) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r, token) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		var req purgeRequest
		decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
		if (req.URL == "") == (req.Tag == "") {
			http.Error(w, `exactly one of "url" or "tag" is required`, http.StatusBadRequest)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		response := map[string]any{}
		if req.URL != "" {
			if err := mw.PurgeURL(ctx, req.URL); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			response["purged"] = "url"
			response["url"] = req.URL
		} else {
			keys, err := mw.PurgeTag(ctx, req.Tag)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			response["purged"] = "tag"
			response["tag"] = req.Tag
			response["keys"] = keys
		}

		w.Header().Set(httpx.HeaderContentType, httpx.MIMEApplicationJSON)
		if err := json.NewEncoder(w).Encode(response); err != nil {
			log.Printf("admin: write response: %v", err)
		}
	})
}

func authorized(r *http.Request, token string) bool {
	value, ok := strings.CutPrefix(r.Header.Get(httpx.HeaderAuthorization), httpx.AuthSchemeBearer+" ")
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(value), []byte(token)) == 1
}
