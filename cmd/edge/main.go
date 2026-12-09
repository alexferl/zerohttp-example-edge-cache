package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	zh "github.com/alexferl/zerohttp"
	zctracer "github.com/alexferl/zerohttp-contrib/middleware/tracer"
	zcstorage "github.com/alexferl/zerohttp-contrib/storage"
	"github.com/alexferl/zerohttp/healthcheck"
	"github.com/alexferl/zerohttp/metrics"
	zhcache "github.com/alexferl/zerohttp/middleware/cache"
	"github.com/alexferl/zerohttp/middleware/reverseproxy"
	"github.com/alexferl/zerohttp/middleware/signedurl"
	"github.com/alexferl/zerohttp/middleware/tracer"
	"github.com/alexferl/zerohttp/trace"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/alexferl/zerohttp-example-edge-cache/internal/config"
	"github.com/alexferl/zerohttp-example-edge-cache/internal/edgecache"
	"github.com/alexferl/zerohttp-example-edge-cache/internal/tagindex"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		if errors.Is(err, config.ErrHelp) {
			return
		}
		log.Fatalf("config: %v", err)
	}

	if cfg.Healthcheck {
		os.Exit(probe(cfg.Server.BindAddr))
	}

	if err := run(cfg); err != nil {
		log.Fatal(err)
	}
}

func run(cfg *config.Config) (runErr error) {
	tracerImpl, shutdownTracer, err := setupTracer(cfg)
	if err != nil {
		return err
	}
	defer shutdownTracer()

	redisClient, err := setupRedis(cfg.Redis)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, redisClient.Close()) }()

	storage := zcstorage.NewRedisStorage(redisClient, zcstorage.RedisStorageConfig{
		KeyPrefix: cfg.Redis.KeyPrefix,
		LockTTL:   30 * time.Second,
	})
	store := zhcache.NewStorageAdapter(storage, zhcache.StorageAdapterConfig{KeyPrefix: "cache:"})

	var transport http.RoundTripper
	if cfg.Tracer.Enabled {
		transport = otelhttp.NewTransport(http.DefaultTransport)
	} else {
		transport = http.DefaultTransport
	}
	proxy, cleanup := reverseproxy.New(proxyConfig(cfg.Origin, transport))
	defer cleanup()

	handler := proxy(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = zh.NewProblemDetail(http.StatusBadGateway, "no origin available").Render(w)
	}))
	mw := edgecache.NewMiddleware(store, edgecache.Config{
		TTL:                  cfg.Cache.DefaultTTL,
		MaxObjectBytes:       cfg.Cache.MaxObjectBytes,
		CacheStatusHeader:    cfg.Cache.CacheStatusHeader,
		CacheControl:         cfg.Cache.CacheControl,
		BypassRequestHeaders: cfg.Cache.BypassRequestHeaders,
		Vary:                 cfg.Cache.Vary,
		RefreshTimeout:       cfg.Cache.RefreshTimeout,
		TagIndex:             tagindex.NewRedis(redisClient, cfg.Redis.KeyPrefix),
	})
	handler = mw.Handle(handler)
	if cfg.SignedURLs.Enabled {
		signer := signedurl.NewSigner(signedurl.Config{
			Secret: []byte(cfg.SignedURLs.Secret),
		})
		handler = signer.Middleware()(handler)
	}

	app := newApp(cfg, handler, redisClient, tracerImpl)
	admin := newAdmin(cfg.Admin, mw)

	errCh := make(chan error, 2)
	go func() {
		errCh <- app.Start()
	}()
	if admin != nil {
		go func() {
			errCh <- admin.Start()
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	shutdown := func() error {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
		defer cancel()
		var errs []error
		if admin != nil {
			errs = append(errs, admin.Shutdown(shutdownCtx))
		}
		errs = append(errs, app.Shutdown(shutdownCtx))
		return errors.Join(errs...)
	}

	select {
	case err := <-errCh:
		return errors.Join(err, shutdown())
	case <-ctx.Done():
		return shutdown()
	}
}

func setupTracer(cfg *config.Config) (trace.Tracer, func(), error) {
	if !cfg.Tracer.Enabled {
		return nil, func() {}, nil
	}
	tracerImpl, shutdown, err := zctracer.NewGRPCDefault(
		context.Background(), cfg.Tracer.ServiceName, cfg.Tracer.Endpoint, cfg.Tracer.Insecure,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("setup tracer: %w", err)
	}
	return tracerImpl, shutdown, nil
}

func newApp(cfg *config.Config, handler http.Handler, redisClient *redis.Client, tracerImpl trace.Tracer) *zh.Server {
	metricsAddr := cfg.Metrics.Addr
	appCfg := zh.Config{
		Server: &http.Server{Addr: cfg.Server.BindAddr},
		Metrics: metrics.Config{
			Enabled:       new(true),
			Endpoint:      "/metrics",
			ServerAddr:    &metricsAddr,
			ExcludedPaths: []string{"/livez", "/readyz", "/startupz"},
		},
	}
	if tracerImpl != nil {
		appCfg.Tracer = tracer.Config{TracerField: tracerImpl}
	}
	app := zh.New(appCfg)

	healthcheck.New(app, healthcheck.Config{
		ReadinessHandler: readinessHandler(cfg, redisClient),
	})

	// GET also serves HEAD. Every non-cacheable method is proxied to the
	// origin by the cache middleware's bypass path.
	app.GET("/{path...}", handler)
	app.POST("/{path...}", handler)
	app.PUT("/{path...}", handler)
	app.PATCH("/{path...}", handler)
	app.DELETE("/{path...}", handler)
	app.OPTIONS("/{path...}", handler)
	app.CONNECT("/{path...}", handler)

	return app
}

func setupRedis(cfg config.RedisConfig) (*redis.Client, error) {
	client := redis.NewClient(&redis.Options{
		Addr:     cfg.Addr,
		Username: cfg.Username,
		Password: cfg.Password,
		DB:       cfg.DB,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("connect to Redis: %w", err)
	}
	return client, nil
}

func proxyConfig(cfg config.OriginConfig, transport http.RoundTripper) reverseproxy.Config {
	proxyCfg := reverseproxy.Config{
		LoadBalancer:        reverseproxy.RoundRobin,
		HealthCheckInterval: cfg.HealthCheck.Interval,
		HealthCheckTimeout:  cfg.HealthCheck.Timeout,
		HealthCheckPath:     cfg.HealthCheck.Path,
		Transport:           transport,
	}

	if len(cfg.URLs) == 1 {
		proxyCfg.Target = cfg.URLs[0]
		return proxyCfg
	}

	proxyCfg.Targets = make([]reverseproxy.Backend, 0, len(cfg.URLs))
	for _, originURL := range cfg.URLs {
		proxyCfg.Targets = append(proxyCfg.Targets, reverseproxy.Backend{
			Target:  originURL,
			Weight:  1,
			Healthy: new(true),
		})
	}
	return proxyCfg
}

// readinessHandler reports ready when Redis is reachable and at least one
// origin passes its health check.
func readinessHandler(cfg *config.Config, redisClient *redis.Client) zh.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()

		if err := redisClient.Ping(ctx).Err(); err != nil {
			return zh.R.JSON(w, http.StatusServiceUnavailable, zh.M{
				"ready": false,
				"error": "redis: " + err.Error(),
			})
		}

		healthy := 0
		for _, originURL := range cfg.Origin.URLs {
			if originHealthy(ctx, originURL, cfg.Origin.HealthCheck) {
				healthy++
			}
		}

		ready := healthy > 0
		code := http.StatusOK
		if !ready {
			code = http.StatusServiceUnavailable
		}
		return zh.R.JSON(w, code, zh.M{
			"ready":          ready,
			"origin_healthy": healthy,
			"origin_total":   len(cfg.Origin.URLs),
		})
	}
}

func originHealthy(ctx context.Context, originURL string, cfg config.HealthCheckConfig) bool {
	client := &http.Client{Timeout: cfg.Timeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(originURL, "/")+cfg.Path, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices
}

// probe checks the local liveness endpoint and returns a process exit code.
func probe(bindAddr string) int {
	host, port, err := net.SplitHostPort(bindAddr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid bind address %q: %v\n", bindAddr, err)
		return 1
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort(host, port) + "/livez")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "unhealthy: status %d\n", resp.StatusCode)
		return 1
	}
	return 0
}
