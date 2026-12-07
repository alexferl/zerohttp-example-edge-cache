# zerohttp-example-edge-cache

An HTTP edge cache example built with [zerohttp](https://github.com/alexferl/zerohttp). It is a caching reverse proxy backed by Redis whose policy comes from the origin's HTTP caching headers, not a static TTL.

## Current behavior

- Origin-driven shared-cache freshness: `s-maxage` > `max-age` > `Expires`/`Date`, with `default_ttl` used only when the origin sends neither
- `no-store` and `private` responses are never stored; `no-cache` responses are stored but revalidated before every use
- `Vary` from the origin (plus the configured `Vary` headers) is part of the cache key; `Vary: *` is never cached
- Conditional requests: `If-None-Match` / `If-Modified-Since` are answered from the cache with `304 Not Modified`
- Stale entries with validators are revalidated with conditional requests; a `304` refreshes the stored headers and age without refetching the body
- `stale-while-revalidate`: stale responses are served immediately while a single-flight background refresh updates the entry
- `stale-if-error`: a stale response is served when the origin returns `5xx` (or is unreachable)
- `must-revalidate` / `proxy-revalidate` are honored: no stale serving
- `Age` is computed per RFC 9111 from the origin's `Date`/`Age` and time spent in the cache
- Successful `POST`/`PUT`/`PATCH`/`DELETE` invalidates the target URI by bumping its generation token; old variants expire on their own
- Bypass: authenticated/cookie requests, request `Cache-Control: no-store`, `Range`, protocol upgrades, and non-`GET`/`HEAD` methods
- Only heuristically cacheable statuses are stored; `302`/`307` require explicit freshness. Responses with `Set-Cookie` are never stored
- `only-if-cached` is answered from the cache or with `504 Gateway Timeout`
- `POST /purge` on the admin listener purges an absolute URL (generation bump) or every entry carrying a `Surrogate-Key` tag
- Optional HMAC-signed URLs: `exp`/`sig` are validated at the edge and stripped before the cache and origin, so tokens do not fragment the cache
- Content-coded responses automatically vary by `Accept-Encoding`, even when the origin omits `Vary`; `Accept-Encoding` values are normalized so parameter order does not fragment the cache
- OpenTelemetry tracing via OTLP gRPC, with `cache.status` span attributes and traced upstream requests
- Bodies over `max_object_bytes` and streaming responses are passed through, never stored
- Readiness checks Redis and origin health; Prometheus metrics on a dedicated listener
- Distroless container image and Compose demo

`Cache-Status` (RFC 9211) reports the outcome, for example `edge-cache; hit; ttl=60`, `edge-cache; fwd=miss; fwd-status=200; stored`, `edge-cache; fwd=bypass`, or `edge-cache; fwd=stale; fwd-status=304`.

This is a deliberate RFC 9111 subset, not a full implementation: request `no-store` is a full bypass, stale responses carry no `Warning` header, and invalidation is best-effort across concurrent fetches. `Cache-Status` emits a single cache entry and strips upstream ones rather than appending to the multi-cache list described by RFC 9211.

## Architecture

```
client ──► edge (zerohttp)
              ├── signed URL validation (optional)
              ├── cache middleware: meta lookup → generation + Vary → Redis
              │     hit / fwd / stale outcomes
              ├── reverse proxy ──► origin pool (otelhttp when tracing is on)
              ├── OTLP gRPC traces, :9090/metrics
              └── /livez, /readyz, /startupz
operator ──► :8082/purge (bearer token)
```

Each URL has a small metadata record containing the origin's `Vary` list and a generation token. Responses are stored under a key that includes the generation and the request's `Vary` header values, so invalidation is a single metadata write.

## Quick start

```bash
# terminal 1: Redis
docker run --rm -p 6379:6379 redis:8-alpine

# terminal 2: demo origin
go run ./cmd/origin --bind-addr :8081 --name origin

# terminal 3: edge
go run ./cmd/edge --config config.example.yaml
```

```bash
curl -si localhost:8080/asset | grep -i cache-status      # fwd=miss
curl -si localhost:8080/asset | grep -i cache-status      # hit; ttl=…
curl -si localhost:8080/asset | grep -i age          # Age: 0

# Origin-driven freshness and stale serving
curl -si 'localhost:8080/asset?max-age=1&swr=60' | grep -i cache-status   # fwd=miss
sleep 2
curl -si 'localhost:8080/asset?max-age=1&swr=60' | grep -i cache-status   # hit; ttl=-…; detail=stale-while-revalidate

# Conditional requests (warm the entry first)
curl -s 'localhost:8080/asset?etag=1' > /dev/null
curl -si -H 'If-None-Match: "origin-v1"' 'localhost:8080/asset?etag=1' | head -1   # 304

# Bypass paths
curl -si 'localhost:8080/asset?no-store=1' | grep -i cache-status   # fwd=bypass (request no-store)
curl -si -H 'Authorization: Bearer t' localhost:8080/asset | grep -i cache-status  # fwd=bypass

curl -s localhost:8080/readyz
curl -s localhost:9090/metrics | grep edge_cache
```

The demo origin shapes response headers with query parameters: `?max-age=30`, `?s-maxage=30`, `?no-store=1`, `?no-cache=1`, `?private=1`, `?must-revalidate=1`, `?swr=30`, `?sie=30`, `?age=30`, `?expires=30`, `?vary=Accept-Language`, `?etag=1`, `?last-modified=1`, `?tags=home,assets`, `?gzip=1`, `?set-cookie=1`, `?fail=1`, `?delay=200ms`.

## Purging

The admin listener starts only when a token is configured:

```bash
EDGE_ADMIN_TOKEN=dev-admin go run ./cmd/edge --config config.example.yaml
```

```bash
curl -s localhost:8080/asset > /dev/null
curl -s -X POST -H 'Authorization: Bearer dev-admin' \
  localhost:8082/purge -d '{"url":"http://localhost:8080/asset"}'

curl -s 'localhost:8080/asset?tags=pages' > /dev/null
curl -s -X POST -H 'Authorization: Bearer dev-admin' \
  localhost:8082/purge -d '{"tag":"pages"}'
```

The URL must be absolute and use the host:port clients use. URL purges bump a generation token; tag purges delete the indexed variants directly.

## Signed URLs

```bash
EDGE_SIGNED_URLS_ENABLED=true EDGE_SIGNED_URLS_SECRET=dev-secret \
  go run ./cmd/edge --config config.example.yaml

SIGNED=$(EDGE_SIGNING_SECRET=dev-secret go run ./cmd/sign --url 'http://localhost:8080/asset?etag=1')
curl -si "$SIGNED" | grep -i cache-status
```

Signatures cover the path, the query without `exp`/`sig`, and the expiry. Both parameters are removed before the cache key is computed, so different signatures for the same content share one cache entry.

## Tracing

```bash
EDGE_TRACER_ENABLED=true EDGE_TRACER_ENDPOINT=localhost:4317 \
  go run ./cmd/edge --config config.example.yaml
```

Every request produces a server span, upstream requests are traced through `otelhttp`, and the cache outcome is recorded as the `cache.status` span attribute (`hit`, `miss`, `bypass`, `stale`, `revalidated`).

## Configuration

See [`config.example.yaml`](config.example.yaml).

| Key | Description | Default |
|---|---|---|
| `server.bind_addr` | HTTP listen address | `:8080` |
| `server.shutdown_timeout` | Graceful shutdown timeout | `30s` |
| `metrics.addr` | Prometheus listener | `127.0.0.1:9090` |
| `tracer.enabled` | Enable OpenTelemetry tracing | `false` |
| `tracer.endpoint` | OTLP gRPC endpoint | `localhost:4317` |
| `tracer.insecure` | Disable TLS for the OTLP connection | `true` |
| `redis.addr` | Redis address | `localhost:6379` |
| `redis.key_prefix` | Redis key prefix | `edge:` |
| `cache.default_ttl` | Freshness when the origin sends no caching headers; also the revalidation horizon | `60s` |
| `cache.max_object_bytes` | Largest storable response | `10 MiB` |
| `cache.cache_control` | Fallback `Cache-Control` when the origin sends neither `Cache-Control` nor `Expires` | derived from `default_ttl` |
| `cache.cache_status_header` | RFC 9211 cache diagnostic header | `Cache-Status` |
| `cache.bypass_request_headers` | Request headers that bypass the cache | `Authorization`, `Cookie` |
| `cache.vary` | Request headers always included in the cache key | `Accept-Encoding`, `Accept-Language` |
| `cache.refresh_timeout` | Timeout for background refreshes | `30s` |
| `origin.urls` | Origin base URLs | `http://localhost:8081` |
| `origin.timeout` | Origin request timeout | `10s` |
| `origin.health_check.*` | Origin health probe interval/timeout/path | `10s` / `2s` / `/health` |
| `signed_urls.enabled` | Require HMAC-signed URLs | `false` |
| `signed_urls.secret` | HMAC-SHA256 secret (prefer `EDGE_SIGNED_URLS_SECRET`) | none |
| `admin.addr` | Purge control plane listener | `127.0.0.1:8082` |
| `admin.token` | Bearer token (prefer `EDGE_ADMIN_TOKEN`); listener is disabled when empty | none |

Configuration priority: flags > `EDGE_*` environment variables > config file > defaults.

## Docker

```bash
docker compose up --build
curl -s localhost:8080/asset
```

Compose runs the edge, one demo origin, and Redis. The edge listens on `:8080`, metrics on `:9090`, and the purge listener on `:8082` when `EDGE_ADMIN_TOKEN` is set.

## Roadmap

1. ~~**HTTP semantics:** origin `Cache-Control`/`Expires`, `Vary`, `304`, `Age`, stale-while-revalidate/stale-if-error.~~ Done.
2. ~~**Control plane:** purge by URL and `Surrogate-Key` tag, signed URLs.~~ Done.
3. ~~**Polish:** OpenTelemetry tracing, compression variants, more integration tests.~~ Done.

## Notes

- Redis TTL expires entries; the middleware also checks the stored response's freshness and age so an in-memory or non-expiring store behaves correctly.
- This is not a full RFC 9111 implementation; the deviations are listed under current behavior.
