package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/alexferl/zerohttp/httpx"

	"github.com/alexferl/zerohttp-example-edge-cache/internal/edgecache"
)

// AppName is the application name. It drives the environment prefix and the
// config file search paths.
const AppName = "edge"

// envPrefix is the uppercase environment variable prefix derived from AppName.
var envPrefix = strings.ToUpper(AppName)

// ErrHelp is returned by Load when the user passes --help or -h.
var ErrHelp = pflag.ErrHelp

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
	Enabled     bool   `mapstructure:"enabled"`
	ServiceName string `mapstructure:"service_name"`
	Endpoint    string `mapstructure:"endpoint"`
	Insecure    bool   `mapstructure:"insecure"`
}

// SignedURLConfig configures HMAC-signed URL validation.
type SignedURLConfig struct {
	Enabled bool   `mapstructure:"enabled"`
	Secret  string `mapstructure:"secret"`
}

// AdminConfig configures the purge control plane. When Token is empty the
// admin listener is not started.
type AdminConfig struct {
	Addr  string `mapstructure:"addr"`
	Token string `mapstructure:"token"`
}

// ServerConfig holds HTTP server configuration.
type ServerConfig struct {
	BindAddr        string        `mapstructure:"bind_addr"`
	ShutdownTimeout time.Duration `mapstructure:"shutdown_timeout"`
}

// MetricsConfig holds Prometheus metrics configuration.
type MetricsConfig struct {
	Addr string `mapstructure:"addr"`
}

// RedisConfig holds Redis connection configuration.
type RedisConfig struct {
	Addr      string `mapstructure:"addr"`
	Username  string `mapstructure:"username"`
	Password  string `mapstructure:"password"`
	DB        int    `mapstructure:"db"`
	KeyPrefix string `mapstructure:"key_prefix"`
}

// CacheConfig holds edge cache policy configuration.
type CacheConfig struct {
	DefaultTTL           time.Duration `mapstructure:"default_ttl"`
	MaxObjectBytes       int64         `mapstructure:"max_object_bytes"`
	CacheControl         string        `mapstructure:"cache_control"`
	CacheStatusHeader    string        `mapstructure:"cache_status_header"`
	BypassRequestHeaders []string      `mapstructure:"bypass_request_headers"`
	Vary                 []string      `mapstructure:"vary"`
	RefreshTimeout       time.Duration `mapstructure:"refresh_timeout"`
}

// OriginConfig holds the origin pool configuration.
type OriginConfig struct {
	URLs        []string          `mapstructure:"urls"`
	Timeout     time.Duration     `mapstructure:"timeout"`
	HealthCheck HealthCheckConfig `mapstructure:"health_check"`
}

// HealthCheckConfig configures origin health checking.
type HealthCheckConfig struct {
	Interval time.Duration `mapstructure:"interval"`
	Timeout  time.Duration `mapstructure:"timeout"`
	Path     string        `mapstructure:"path"`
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

	fs := pflag.NewFlagSet(AppName, pflag.ContinueOnError)
	fs.String("bind-addr", cfg.Server.BindAddr, "HTTP server address")
	fs.Duration("shutdown-timeout", cfg.Server.ShutdownTimeout, "Shutdown timeout")
	fs.String("metrics-addr", cfg.Metrics.Addr, "Prometheus metrics listener address")
	fs.Bool("tracer-enabled", cfg.Tracer.Enabled, "Enable OpenTelemetry tracing")
	fs.String("tracer-service-name", cfg.Tracer.ServiceName, "OpenTelemetry service name")
	fs.String("tracer-endpoint", cfg.Tracer.Endpoint, "OTLP gRPC endpoint")
	fs.Bool("tracer-insecure", cfg.Tracer.Insecure, "Use an insecure OTLP connection")
	fs.String("redis-addr", cfg.Redis.Addr, "Redis address")
	fs.String("redis-username", cfg.Redis.Username, "Redis username")
	fs.String("redis-password", cfg.Redis.Password, "Redis password")
	fs.Int("redis-db", cfg.Redis.DB, "Redis database number")
	fs.String("redis-key-prefix", cfg.Redis.KeyPrefix, "Redis key prefix")
	fs.Duration("cache-default-ttl", cfg.Cache.DefaultTTL, "Default cache TTL")
	fs.Duration("cache-refresh-timeout", cfg.Cache.RefreshTimeout, "Background refresh timeout")
	fs.String("origin-url", cfg.Origin.URLs[0], "Origin URL (comma-separated for a pool)")
	fs.String("admin-addr", cfg.Admin.Addr, "Purge admin listen address (requires EDGE_ADMIN_TOKEN)")
	fs.Bool("signed-urls-enabled", cfg.SignedURLs.Enabled, "Require HMAC-signed URLs")
	fs.String("config", "", "Path to config file (default: ./config.toml)")
	fs.Bool("healthcheck", false, "Check the local /livez endpoint and exit")

	if err := fs.Parse(os.Args[1:]); err != nil {
		return nil, fmt.Errorf("parse flags: %w", err)
	}
	cfg.Healthcheck, _ = fs.GetBool("healthcheck")

	v := viper.New()
	v.SetEnvPrefix(envPrefix)
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()
	v.SetConfigType("toml")
	setViperDefaults(v, cfg)

	bindings := map[string]string{
		"server.bind_addr":        "bind-addr",
		"server.shutdown_timeout": "shutdown-timeout",
		"metrics.addr":            "metrics-addr",
		"tracer.enabled":          "tracer-enabled",
		"tracer.service_name":     "tracer-service-name",
		"tracer.endpoint":         "tracer-endpoint",
		"tracer.insecure":         "tracer-insecure",
		"redis.addr":              "redis-addr",
		"redis.username":          "redis-username",
		"redis.password":          "redis-password",
		"redis.db":                "redis-db",
		"redis.key_prefix":        "redis-key-prefix",
		"cache.default_ttl":       "cache-default-ttl",
		"cache.refresh_timeout":   "cache-refresh-timeout",
		"admin.addr":              "admin-addr",
		"signed_urls.enabled":     "signed-urls-enabled",
	}
	for key, name := range bindings {
		if err := v.BindPFlag(key, fs.Lookup(name)); err != nil {
			return nil, fmt.Errorf("bind flag %s: %w", name, err)
		}
	}

	path, _ := fs.GetString("config")
	if path == "" {
		path = os.Getenv(envPrefix + "_CONFIG")
	}
	if path != "" {
		if ext := strings.ToLower(filepath.Ext(path)); ext != ".toml" {
			return nil, fmt.Errorf("config file %q must have a .toml extension", path)
		}
		v.SetConfigFile(path)
		if err := v.ReadInConfig(); err != nil {
			return nil, fmt.Errorf("read config file %q: %w", path, err)
		}
	} else {
		v.SetConfigName("config")
		v.AddConfigPath(".")
		v.AddConfigPath("/etc/" + AppName + "/")
		v.AddConfigPath("$HOME/.config/" + AppName)
		if err := v.ReadInConfig(); err != nil {
			if _, ok := errors.AsType[viper.ConfigFileNotFoundError](err); !ok {
				return nil, fmt.Errorf("read config file: %w", err)
			}
		}
	}

	if err := v.Unmarshal(cfg); err != nil {
		return nil, fmt.Errorf("unmarshal config: %w", err)
	}
	if originURL, _ := fs.GetString("origin-url"); fs.Changed("origin-url") {
		cfg.Origin.URLs = splitList(originURL)
	}
	cfg.applyDefaults()

	if cfg.Healthcheck {
		return cfg, nil
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func setViperDefaults(v *viper.Viper, cfg *Config) {
	v.SetDefault("server.bind_addr", cfg.Server.BindAddr)
	v.SetDefault("server.shutdown_timeout", cfg.Server.ShutdownTimeout)
	v.SetDefault("metrics.addr", cfg.Metrics.Addr)
	v.SetDefault("tracer.enabled", cfg.Tracer.Enabled)
	v.SetDefault("tracer.service_name", cfg.Tracer.ServiceName)
	v.SetDefault("tracer.endpoint", cfg.Tracer.Endpoint)
	v.SetDefault("tracer.insecure", cfg.Tracer.Insecure)

	v.SetDefault("redis.addr", cfg.Redis.Addr)
	v.SetDefault("redis.username", cfg.Redis.Username)
	v.SetDefault("redis.password", cfg.Redis.Password)
	v.SetDefault("redis.db", cfg.Redis.DB)
	v.SetDefault("redis.key_prefix", cfg.Redis.KeyPrefix)

	v.SetDefault("cache.default_ttl", cfg.Cache.DefaultTTL)
	v.SetDefault("cache.max_object_bytes", cfg.Cache.MaxObjectBytes)
	v.SetDefault("cache.cache_control", cfg.Cache.CacheControl)
	v.SetDefault("cache.cache_status_header", cfg.Cache.CacheStatusHeader)
	v.SetDefault("cache.bypass_request_headers", cfg.Cache.BypassRequestHeaders)
	v.SetDefault("cache.vary", cfg.Cache.Vary)
	v.SetDefault("cache.refresh_timeout", cfg.Cache.RefreshTimeout)

	v.SetDefault("origin.urls", cfg.Origin.URLs)
	v.SetDefault("origin.timeout", cfg.Origin.Timeout)
	v.SetDefault("origin.health_check.interval", cfg.Origin.HealthCheck.Interval)
	v.SetDefault("origin.health_check.timeout", cfg.Origin.HealthCheck.Timeout)
	v.SetDefault("origin.health_check.path", cfg.Origin.HealthCheck.Path)

	v.SetDefault("signed_urls.enabled", cfg.SignedURLs.Enabled)
	v.SetDefault("signed_urls.secret", cfg.SignedURLs.Secret)
	v.SetDefault("admin.addr", cfg.Admin.Addr)
	v.SetDefault("admin.token", cfg.Admin.Token)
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
