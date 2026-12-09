package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexferl/zerohttp/httpx"
	"github.com/alexferl/zerohttp/zhtest"
)

const (
	cacheControl30  = httpx.CacheControlPublic + ", " + httpx.CacheControlMaxAge + "=30"
	cacheControl120 = httpx.CacheControlPublic + ", " + httpx.CacheControlMaxAge + "=120"

	signedURLSecret = "test-secret-0123456789abcdef012345"
)

const validConfig = `
[server]
bind_addr = "127.0.0.1:9099"
shutdown_timeout = "10s"

[metrics]
addr = "127.0.0.1:9091"

[redis]
addr = "localhost:6380"
key_prefix = "test:"

[cache]
default_ttl = "30s"
max_object_bytes = 1024
cache_control = "public, max-age=30"
refresh_timeout = "10s"

[origin]
urls = ["http://localhost:8081", "http://localhost:8082"]
timeout = "5s"

[origin.health_check]
path = "/healthz"

[signed_urls]
enabled = true
secret = "` + signedURLSecret + `"

[admin]
addr = "127.0.0.1:9093"
token = "admin-token"
`

func envName(key string) string {
	return strings.ToUpper(AppName) + "_" + key
}

// isolate runs the test in a temporary working directory and HOME, and clears
// environment variables that influence Load.
func isolate(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)

	for _, key := range []string{
		"CONFIG",
		"SERVER_BIND_ADDR", "SERVER_SHUTDOWN_TIMEOUT",
		"METRICS_ADDR",
		"TRACER_ENABLED", "TRACER_SERVICE_NAME", "TRACER_ENDPOINT", "TRACER_INSECURE",
		"REDIS_ADDR", "REDIS_USERNAME", "REDIS_PASSWORD", "REDIS_DB", "REDIS_KEY_PREFIX",
		"CACHE_DEFAULT_TTL", "CACHE_MAX_OBJECT_BYTES", "CACHE_CACHE_CONTROL",
		"CACHE_CACHE_STATUS_HEADER", "CACHE_BYPASS_REQUEST_HEADERS", "CACHE_VARY",
		"CACHE_REFRESH_TIMEOUT",
		"ORIGIN_URLS", "ORIGIN_TIMEOUT", "ORIGIN_HEALTH_CHECK_INTERVAL",
		"ORIGIN_HEALTH_CHECK_TIMEOUT", "ORIGIN_HEALTH_CHECK_PATH",
		"SIGNED_URLS_ENABLED", "SIGNED_URLS_SECRET",
		"ADMIN_ADDR", "ADMIN_TOKEN",
	} {
		t.Setenv(envName(key), "")
	}

	return dir
}

func withArgs(t *testing.T, flags ...string) {
	t.Helper()
	old := os.Args
	t.Cleanup(func() { os.Args = old })
	os.Args = append([]string{AppName}, flags...)
}

func withConfigFile(t *testing.T, content string) {
	t.Helper()
	dir := isolate(t)
	zhtest.AssertNoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(content), 0o600))
}

func TestDefault(t *testing.T) {
	cfg := Default()

	zhtest.AssertEqual(t, ":8080", cfg.Server.BindAddr)
	zhtest.AssertEqual(t, 30*time.Second, cfg.Server.ShutdownTimeout)
	zhtest.AssertEqual(t, "127.0.0.1:9090", cfg.Metrics.Addr)
	zhtest.AssertFalse(t, cfg.Tracer.Enabled)
	zhtest.AssertEqual(t, AppName, cfg.Tracer.ServiceName)
	zhtest.AssertEqual(t, "localhost:4317", cfg.Tracer.Endpoint)
	zhtest.AssertTrue(t, cfg.Tracer.Insecure)
	zhtest.AssertEqual(t, "localhost:6379", cfg.Redis.Addr)
	zhtest.AssertEqual(t, "edge:", cfg.Redis.KeyPrefix)
	zhtest.AssertEqual(t, time.Minute, cfg.Cache.DefaultTTL)
	zhtest.AssertEqual(t, int64(10<<20), cfg.Cache.MaxObjectBytes)
	zhtest.AssertEqual(t, "", cfg.Cache.CacheControl)
	zhtest.AssertEqual(t, 30*time.Second, cfg.Cache.RefreshTimeout)
	zhtest.AssertEqual(t, []string{httpx.HeaderAuthorization, httpx.HeaderCookie}, cfg.Cache.BypassRequestHeaders)
	zhtest.AssertEqual(t, []string{httpx.HeaderAcceptEncoding, httpx.HeaderAcceptLanguage}, cfg.Cache.Vary)
	zhtest.AssertEqual(t, []string{"http://localhost:8081"}, cfg.Origin.URLs)
	zhtest.AssertFalse(t, cfg.SignedURLs.Enabled)
	zhtest.AssertEqual(t, "", cfg.SignedURLs.Secret)
	zhtest.AssertEqual(t, "127.0.0.1:8082", cfg.Admin.Addr)
	zhtest.AssertEqual(t, "", cfg.Admin.Token)
}

func TestLoad_ConfigFile(t *testing.T) {
	withConfigFile(t, validConfig)
	withArgs(t)

	cfg, err := Load()
	zhtest.AssertNoError(t, err)

	zhtest.AssertEqual(t, "127.0.0.1:9099", cfg.Server.BindAddr)
	zhtest.AssertEqual(t, 10*time.Second, cfg.Server.ShutdownTimeout)
	zhtest.AssertEqual(t, "127.0.0.1:9091", cfg.Metrics.Addr)
	zhtest.AssertEqual(t, "localhost:6380", cfg.Redis.Addr)
	zhtest.AssertEqual(t, "test:", cfg.Redis.KeyPrefix)
	zhtest.AssertEqual(t, 30*time.Second, cfg.Cache.DefaultTTL)
	zhtest.AssertEqual(t, int64(1024), cfg.Cache.MaxObjectBytes)
	zhtest.AssertEqual(t, cacheControl30, cfg.Cache.CacheControl)
	zhtest.AssertEqual(t, 10*time.Second, cfg.Cache.RefreshTimeout)
	zhtest.AssertEqual(t, 2, len(cfg.Origin.URLs))
	zhtest.AssertEqual(t, 5*time.Second, cfg.Origin.Timeout)
	zhtest.AssertEqual(t, "/healthz", cfg.Origin.HealthCheck.Path)
	zhtest.AssertTrue(t, cfg.SignedURLs.Enabled)
	zhtest.AssertEqual(t, signedURLSecret, cfg.SignedURLs.Secret)
	zhtest.AssertEqual(t, "127.0.0.1:9093", cfg.Admin.Addr)
	zhtest.AssertEqual(t, "admin-token", cfg.Admin.Token)

	// Untouched values keep their defaults.
	zhtest.AssertEqual(t, 10*time.Second, cfg.Origin.HealthCheck.Interval)
	zhtest.AssertEqual(t, 2*time.Second, cfg.Origin.HealthCheck.Timeout)
}

func TestLoad_FlagsOverrideFile(t *testing.T) {
	withConfigFile(t, validConfig)
	withArgs(t,
		"--bind-addr", "0.0.0.0:8080",
		"--metrics-addr", "0.0.0.0:9092",
		"--redis-addr", "redis:6379",
		"--cache-default-ttl", "2m",
		"--cache-refresh-timeout", "5s",
		"--tracer-enabled",
		"--tracer-endpoint", "otel:4317",
		"--tracer-insecure=false",
		"--origin-url", "http://origin-a:8080,http://origin-b:8080",
	)

	cfg, err := Load()
	zhtest.AssertNoError(t, err)

	zhtest.AssertEqual(t, "0.0.0.0:8080", cfg.Server.BindAddr)
	zhtest.AssertEqual(t, "0.0.0.0:9092", cfg.Metrics.Addr)
	zhtest.AssertEqual(t, "redis:6379", cfg.Redis.Addr)
	zhtest.AssertEqual(t, 2*time.Minute, cfg.Cache.DefaultTTL)
	zhtest.AssertEqual(t, 5*time.Second, cfg.Cache.RefreshTimeout)
	zhtest.AssertTrue(t, cfg.Tracer.Enabled)
	zhtest.AssertEqual(t, "otel:4317", cfg.Tracer.Endpoint)
	zhtest.AssertFalse(t, cfg.Tracer.Insecure)
	zhtest.AssertEqual(t, []string{"http://origin-a:8080", "http://origin-b:8080"}, cfg.Origin.URLs)
}

func TestLoad_OriginURLsFromEnv(t *testing.T) {
	isolate(t)
	withArgs(t)
	t.Setenv(envName("ORIGIN_URLS"), "http://origin-a:8080, http://origin-b:8080")

	cfg, err := Load()
	zhtest.AssertNoError(t, err)
	zhtest.AssertEqual(t, []string{"http://origin-a:8080", "http://origin-b:8080"}, cfg.Origin.URLs)
}

func TestLoad_DerivesCacheControlFromTTL(t *testing.T) {
	isolate(t)
	withArgs(t, "--cache-default-ttl", "2m")

	cfg, err := Load()
	zhtest.AssertNoError(t, err)
	zhtest.AssertEqual(t, cacheControl120, cfg.Cache.CacheControl)
}

func TestLoad_EnvOverridesFile(t *testing.T) {
	withConfigFile(t, validConfig)
	withArgs(t)
	t.Setenv(envName("SERVER_BIND_ADDR"), "0.0.0.0:7777")
	t.Setenv(envName("REDIS_ADDR"), "redis-env:6379")
	t.Setenv(envName("ADMIN_TOKEN"), "env-token")

	cfg, err := Load()
	zhtest.AssertNoError(t, err)

	zhtest.AssertEqual(t, "0.0.0.0:7777", cfg.Server.BindAddr)
	zhtest.AssertEqual(t, "redis-env:6379", cfg.Redis.Addr)
	zhtest.AssertEqual(t, "env-token", cfg.Admin.Token)
}

func TestLoad_HealthcheckSkipsValidation(t *testing.T) {
	isolate(t)
	withArgs(t, "--healthcheck")

	cfg, err := Load()
	zhtest.AssertNoError(t, err)
	zhtest.AssertTrue(t, cfg.Healthcheck)
	e := Default()
	zhtest.AssertEqual(t, e.Server.BindAddr, cfg.Server.BindAddr)
}

func TestLoad_InvalidOriginURL(t *testing.T) {
	withConfigFile(t, `
[origin]
urls = ["localhost:8081"]
`)
	withArgs(t)

	_, err := Load()
	zhtest.AssertError(t, err)
	zhtest.AssertErrorContains(t, err, "invalid URL")
}

func TestLoad_ExplicitConfigFile(t *testing.T) {
	dir := isolate(t)
	path := filepath.Join(dir, "edge.toml")
	zhtest.AssertNoError(t, os.WriteFile(path, []byte(validConfig), 0o600))
	withArgs(t, "--config", path)

	cfg, err := Load()
	zhtest.AssertNoError(t, err)
	zhtest.AssertEqual(t, "127.0.0.1:9099", cfg.Server.BindAddr)
}

func TestLoad_ConfigPathFromEnv(t *testing.T) {
	dir := isolate(t)
	path := filepath.Join(dir, "edge.toml")
	zhtest.AssertNoError(t, os.WriteFile(path, []byte(validConfig), 0o600))
	t.Setenv(envName("CONFIG"), path)
	withArgs(t)

	cfg, err := Load()
	zhtest.AssertNoError(t, err)
	zhtest.AssertEqual(t, "127.0.0.1:9099", cfg.Server.BindAddr)
}

func TestLoad_FileFromHomeConfig(t *testing.T) {
	dir := isolate(t)
	homeConfig := filepath.Join(dir, ".config", AppName)
	zhtest.AssertNoError(t, os.MkdirAll(homeConfig, 0o700))
	zhtest.AssertNoError(t, os.WriteFile(filepath.Join(homeConfig, "config.toml"), []byte(validConfig), 0o600))
	withArgs(t)

	cfg, err := Load()
	zhtest.AssertNoError(t, err)
	zhtest.AssertEqual(t, "127.0.0.1:9099", cfg.Server.BindAddr)
}

func TestLoad_Help(t *testing.T) {
	isolate(t)
	withArgs(t, "--help")

	_, err := Load()
	if !errors.Is(err, ErrHelp) {
		t.Fatalf("Load error = %v, want ErrHelp", err)
	}
}

func TestLoad_MissingExplicitFile(t *testing.T) {
	dir := isolate(t)
	withArgs(t, "--config", filepath.Join(dir, "missing.toml"))

	_, err := Load()
	zhtest.AssertErrorContains(t, err, "read config file")
}

func TestLoad_ShippedConfigFiles(t *testing.T) {
	for _, name := range []string{"config.example.toml", "config.docker.toml"} {
		path, err := filepath.Abs(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatalf("resolve %s: %v", name, err)
		}
		t.Run(name, func(t *testing.T) {
			isolate(t)
			withArgs(t, "--config", path)

			cfg, err := Load()
			zhtest.AssertNoError(t, err)
			zhtest.AssertNotEmpty(t, cfg.Server.BindAddr)
		})
	}
}

func TestLoad_RejectsNonTOMLConfig(t *testing.T) {
	dir := isolate(t)
	path := filepath.Join(dir, "config.yaml")
	zhtest.AssertNoError(t, os.WriteFile(path, []byte("server:\n  bind_addr: :8080\n"), 0o600))
	withArgs(t, "--config", path)

	_, err := Load()
	zhtest.AssertErrorContains(t, err, ".toml")
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		errSub string
	}{
		{"valid", func(*Config) {}, ""},
		{"missing bind", func(c *Config) { c.Server.BindAddr = "" }, "bind_addr"},
		{"bad shutdown", func(c *Config) { c.Server.ShutdownTimeout = 0 }, "shutdown_timeout"},
		{"missing metrics", func(c *Config) { c.Metrics.Addr = "" }, "metrics.addr"},
		{"missing redis", func(c *Config) { c.Redis.Addr = "" }, "redis.addr"},
		{"bad ttl", func(c *Config) { c.Cache.DefaultTTL = 0 }, "default_ttl"},
		{"bad max object", func(c *Config) { c.Cache.MaxObjectBytes = 0 }, "max_object_bytes"},
		{"bad refresh timeout", func(c *Config) { c.Cache.RefreshTimeout = 0 }, "refresh_timeout"},
		{"bad origin timeout", func(c *Config) { c.Origin.Timeout = 0 }, "origin.timeout"},
		{"bad origin url", func(c *Config) { c.Origin.URLs = []string{"localhost:8081"} }, "invalid URL"},
		{"signed urls without secret", func(c *Config) { c.SignedURLs.Enabled = true }, "signed_urls.secret"},
		{"signed urls short secret", func(c *Config) {
			c.SignedURLs.Enabled = true
			c.SignedURLs.Secret = "too-short"
		}, "at least 32 bytes"},
		{"signed urls valid secret", func(c *Config) {
			c.SignedURLs.Enabled = true
			c.SignedURLs.Secret = signedURLSecret
		}, ""},
		{"missing admin addr", func(c *Config) { c.Admin.Addr = "" }, "admin.addr"},
		{"tracer without endpoint", func(c *Config) { c.Tracer.Enabled = true; c.Tracer.Endpoint = "" }, "tracer.endpoint"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			tt.mutate(cfg)
			err := cfg.Validate()
			if tt.errSub == "" {
				zhtest.AssertNoError(t, err)
				return
			}
			zhtest.AssertError(t, err)
			zhtest.AssertErrorContains(t, err, tt.errSub)
		})
	}
}
