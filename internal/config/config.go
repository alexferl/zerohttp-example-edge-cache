package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	zcconfig "github.com/alexferl/zerohttp-contrib/config"
	"github.com/alexferl/zerohttp/httpx"

	"github.com/alexferl/zerohttp-example-edge-cache/internal/edgecache"
)

// AppName is the application name. It drives the environment prefix and the
// config file search paths.
const AppName = "edge"

// ErrHelp is returned by Load when the user passes --help or -h.
var ErrHelp = zcconfig.ErrHelp

// Config is the edge cache configuration.
type Config struct {
	Server     ServerConfig    `mapstructure:"server"`
	Metrics    MetricsConfig   `mapstructure:"metrics"`
	Tracer     TracerConfig    `mapstructure:"tracer"`
	Redis      RedisConfig     `mapstructure:"redis"`
	Cache      CacheConfig     `mapstructure:"cache"`
	Origin     OriginConfig    `mapstructure:"origin"`
	SignedURLs SignedURLConfig `mapstructure:"signed_urls"`
	Admin      AdminConfig     `mapstructure:"admin"`
	// Healthcheck is set by the --healthcheck flag and is not read from the
	// config file.
	Healthcheck bool `mapstructure:"-"`
}

// TracerConfig holds OpenTelemetry tracing configuration.
type TracerConfig struct {
	Enabled     bool   `mapstructure:"enabled" flag:"tracer-enabled" usage:"Enable OpenTelemetry tracing"`
	ServiceName string `mapstructure:"service_name" flag:"tracer-service-name" usage:"OpenTelemetry service name"`
	Endpoint    string `mapstructure:"endpoint" flag:"tracer-endpoint" usage:"OTLP gRPC endpoint"`
	Insecure    bool   `mapstructure:"insecure" flag:"tracer-insecure" usage:"Use an insecure OTLP connection"`
}

// SignedURLConfig configures HMAC-signed URL validation.
type SignedURLConfig struct {
	Enabled bool   `mapstructure:"enabled" flag:"signed-urls-enabled" usage:"Require HMAC-signed URLs"`
	Secret  string `mapstructure:"secret" flag:"-"`
}

// AdminConfig configures the purge control plane. When Token is empty the
// admin listener is not started.
type AdminConfig struct {
	Addr  string `mapstructure:"addr" flag:"admin-addr" usage:"Purge admin listen address (requires EDGE_ADMIN_TOKEN)"`
	Token string `mapstructure:"token" flag:"-"`
}

// ServerConfig holds HTTP server configuration.
type ServerConfig struct {
	BindAddr        string        `mapstructure:"bind_addr" flag:"bind-addr" usage:"HTTP server address"`
	ShutdownTimeout time.Duration `mapstructure:"shutdown_timeout" flag:"shutdown-timeout" usage:"Shutdown timeout"`
}

// MetricsConfig holds Prometheus metrics configuration.
type MetricsConfig struct {
	Addr string `mapstructure:"addr" flag:"metrics-addr" usage:"Prometheus metrics listener address"`
}

// RedisConfig holds Redis connection configuration.
type RedisConfig struct {
	Addr      string `mapstructure:"addr" flag:"redis-addr" usage:"Redis address"`
	Username  string `mapstructure:"username" flag:"redis-username" usage:"Redis username"`
	Password  string `mapstructure:"password" flag:"redis-password" usage:"Redis password"`
	DB        int    `mapstructure:"db" flag:"redis-db" usage:"Redis database number"`
	KeyPrefix string `mapstructure:"key_prefix" flag:"redis-key-prefix" usage:"Redis key prefix"`
}

// CacheConfig holds edge cache policy configuration.
type CacheConfig struct {
	DefaultTTL           time.Duration `mapstructure:"default_ttl" flag:"cache-default-ttl" usage:"Default cache TTL"`
	MaxObjectBytes       int64         `mapstructure:"max_object_bytes" flag:"-"`
	CacheControl         string        `mapstructure:"cache_control" flag:"-"`
	CacheStatusHeader    string        `mapstructure:"cache_status_header" flag:"-"`
	BypassRequestHeaders []string      `mapstructure:"bypass_request_headers" flag:"-"`
	Vary                 []string      `mapstructure:"vary" flag:"-"`
	RefreshTimeout       time.Duration `mapstructure:"refresh_timeout" flag:"cache-refresh-timeout" usage:"Background refresh timeout"`
}

// OriginConfig holds the origin pool configuration.
type OriginConfig struct {
	URLs        []string          `mapstructure:"urls" flag:"-"`
	Timeout     time.Duration     `mapstructure:"timeout" flag:"-"`
	HealthCheck HealthCheckConfig `mapstructure:"health_check"`
}

// HealthCheckConfig configures origin health checking.
type HealthCheckConfig struct {
	Interval time.Duration `mapstructure:"interval" flag:"-"`
	Timeout  time.Duration `mapstructure:"timeout" flag:"-"`
	Path     string        `mapstructure:"path" flag:"-"`
}

const (
	defaultBindAddr        = ":8080"
	defaultShutdownTimeout = 30 * time.Second
	defaultMetricsAddr     = "127.0.0.1:9090"
	defaultRedisAddr       = "localhost:6379"
	defaultRedisKeyPrefix  = "edge:"
	defaultTTL             = time.Minute
	defaultMaxObjectBytes  = 10 << 20
	defaultCacheStatus     = edgecache.DefaultCacheStatusHeader
	defaultRefreshTimeout  = 30 * time.Second
	defaultOriginURL       = "http://localhost:8081"
	defaultOriginTimeout   = 10 * time.Second
	defaultHealthInterval  = 10 * time.Second
	defaultHealthTimeout   = 2 * time.Second
	defaultHealthPath      = "/health"
	defaultAdminAddr       = "127.0.0.1:8082"
	defaultTracerEndpoint  = "localhost:4317"
)

// Default returns the default configuration.
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			BindAddr:        defaultBindAddr,
			ShutdownTimeout: defaultShutdownTimeout,
		},
		Metrics: MetricsConfig{
			Addr: defaultMetricsAddr,
		},
		Tracer: TracerConfig{
			ServiceName: AppName,
			Endpoint:    defaultTracerEndpoint,
			Insecure:    true,
		},
		Redis: RedisConfig{
			Addr:      defaultRedisAddr,
			KeyPrefix: defaultRedisKeyPrefix,
		},
		Cache: CacheConfig{
			DefaultTTL:           defaultTTL,
			MaxObjectBytes:       defaultMaxObjectBytes,
			CacheStatusHeader:    defaultCacheStatus,
			BypassRequestHeaders: []string{httpx.HeaderAuthorization, httpx.HeaderCookie},
			Vary:                 []string{httpx.HeaderAcceptEncoding, httpx.HeaderAcceptLanguage},
			RefreshTimeout:       defaultRefreshTimeout,
		},
		Origin: OriginConfig{
			URLs:    []string{defaultOriginURL},
			Timeout: defaultOriginTimeout,
			HealthCheck: HealthCheckConfig{
				Interval: defaultHealthInterval,
				Timeout:  defaultHealthTimeout,
				Path:     defaultHealthPath,
			},
		},
		Admin: AdminConfig{Addr: defaultAdminAddr},
	}
}

// Load reads configuration from CLI flags, environment variables, and an
// optional config file. Priority: flags > env > file > defaults.
//
// Environment variables use the EDGE_ prefix and the dotted config path with
// dots replaced by underscores, for example EDGE_SERVER_BIND_ADDR.
//
// The config file is selected by --config, then EDGE_CONFIG, then a
// config.toml found in ., /etc/edge/, or $HOME/.config/edge.
func Load() (*Config, error) {
	cfg := Default()

	loader := zcconfig.New(AppName)
	if err := loader.Register(cfg); err != nil {
		return nil, fmt.Errorf("register config: %w", err)
	}
	loader.FlagSet().String("origin-url", cfg.Origin.URLs[0], "Origin URL (comma-separated for a pool)")
	loader.FlagSet().Bool("healthcheck", false, "Check the local /livez endpoint and exit")

	if err := loader.Load(); err != nil {
		return nil, err
	}
	if err := loader.Unmarshal(cfg); err != nil {
		return nil, err
	}
	if originURL, _ := loader.FlagSet().GetString("origin-url"); loader.FlagSet().Changed("origin-url") {
		cfg.Origin.URLs = splitList(originURL)
	}
	cfg.Healthcheck, _ = loader.FlagSet().GetBool("healthcheck")
	cfg.applyDefaults()

	if cfg.Healthcheck {
		return cfg, nil
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) applyDefaults() {
	if c.Server.BindAddr == "" {
		c.Server.BindAddr = defaultBindAddr
	}
	if c.Server.ShutdownTimeout <= 0 {
		c.Server.ShutdownTimeout = defaultShutdownTimeout
	}
	if c.Metrics.Addr == "" {
		c.Metrics.Addr = defaultMetricsAddr
	}
	if c.Redis.Addr == "" {
		c.Redis.Addr = defaultRedisAddr
	}
	if c.Redis.KeyPrefix == "" {
		c.Redis.KeyPrefix = defaultRedisKeyPrefix
	}
	if c.Cache.DefaultTTL <= 0 {
		c.Cache.DefaultTTL = defaultTTL
	}
	if c.Cache.MaxObjectBytes <= 0 {
		c.Cache.MaxObjectBytes = defaultMaxObjectBytes
	}
	if c.Cache.CacheControl == "" {
		c.Cache.CacheControl = fmt.Sprintf("%s, %s=%d",
			httpx.CacheControlPublic, httpx.CacheControlMaxAge, int64(c.Cache.DefaultTTL.Seconds()))
	}
	if c.Cache.CacheStatusHeader == "" {
		c.Cache.CacheStatusHeader = defaultCacheStatus
	}
	if c.Cache.RefreshTimeout <= 0 {
		c.Cache.RefreshTimeout = defaultRefreshTimeout
	}
	if len(c.Cache.BypassRequestHeaders) == 0 {
		c.Cache.BypassRequestHeaders = []string{httpx.HeaderAuthorization, httpx.HeaderCookie}
	}
	if len(c.Cache.Vary) == 0 {
		c.Cache.Vary = []string{httpx.HeaderAcceptEncoding, httpx.HeaderAcceptLanguage}
	}
	if len(c.Origin.URLs) == 0 {
		c.Origin.URLs = []string{defaultOriginURL}
	}
	if c.Origin.Timeout <= 0 {
		c.Origin.Timeout = defaultOriginTimeout
	}
	if c.Origin.HealthCheck.Interval <= 0 {
		c.Origin.HealthCheck.Interval = defaultHealthInterval
	}
	if c.Origin.HealthCheck.Timeout <= 0 {
		c.Origin.HealthCheck.Timeout = defaultHealthTimeout
	}
	if c.Origin.HealthCheck.Path == "" {
		c.Origin.HealthCheck.Path = defaultHealthPath
	}
	if c.Admin.Addr == "" {
		c.Admin.Addr = defaultAdminAddr
	}
	if c.Tracer.Endpoint == "" {
		c.Tracer.Endpoint = defaultTracerEndpoint
	}
	if c.Tracer.ServiceName == "" {
		c.Tracer.ServiceName = AppName
	}
}

// Validate checks that the configuration is internally consistent.
func (c *Config) Validate() error {
	var errs []error

	if c.Server.BindAddr == "" {
		errs = append(errs, errors.New("server.bind_addr is required"))
	}
	if c.Server.ShutdownTimeout <= 0 {
		errs = append(errs, errors.New("server.shutdown_timeout must be positive"))
	}
	if c.Metrics.Addr == "" {
		errs = append(errs, errors.New("metrics.addr is required"))
	}
	if c.Redis.Addr == "" {
		errs = append(errs, errors.New("redis.addr is required"))
	}
	if c.Cache.DefaultTTL <= 0 {
		errs = append(errs, errors.New("cache.default_ttl must be positive"))
	}
	if c.Cache.MaxObjectBytes <= 0 {
		errs = append(errs, errors.New("cache.max_object_bytes must be positive"))
	}
	if c.Cache.RefreshTimeout <= 0 {
		errs = append(errs, errors.New("cache.refresh_timeout must be positive"))
	}

	if len(c.Origin.URLs) == 0 {
		errs = append(errs, errors.New("origin.urls must contain at least one URL"))
	}
	for _, rawURL := range c.Origin.URLs {
		u, err := url.Parse(rawURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("origin.urls contains invalid URL %q", rawURL))
		}
	}
	if c.Origin.Timeout <= 0 {
		errs = append(errs, errors.New("origin.timeout must be positive"))
	}
	if c.Origin.HealthCheck.Interval <= 0 || c.Origin.HealthCheck.Timeout <= 0 {
		errs = append(errs, errors.New("origin.health_check interval and timeout must be positive"))
	}

	if c.SignedURLs.Enabled {
		switch {
		case strings.TrimSpace(c.SignedURLs.Secret) == "":
			errs = append(errs, errors.New("signed_urls.secret is required when signed_urls.enabled is true"))
		case len(c.SignedURLs.Secret) < 32:
			errs = append(errs, errors.New("signed_urls.secret must be at least 32 bytes"))
		}
	}
	if c.Admin.Addr == "" {
		errs = append(errs, errors.New("admin.addr is required"))
	}
	if c.Tracer.Enabled && c.Tracer.Endpoint == "" {
		errs = append(errs, errors.New("tracer.endpoint is required when tracing is enabled"))
	}

	return errors.Join(errs...)
}

func splitList(value string) []string {
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
