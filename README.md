# Reverse proxy

Simple implementation of a configurable reverse proxy written in Go.

## Features

### Routing

- Path-prefix routing with multiple upstreams per route: `/api` matches `/api` and `/api/...`, not `/apix`; the path is forwarded unchanged
- If the `/api/` prefix conflicts with another route (for example `GET /api` with `/api/x`), the route matches its exact path only and a warning is logged
- Hot-reload of runtime config file every 5 seconds (bootstrap-configurable) with atomic swap and zero downtime

### Load balancing

- `random` (default), `round_robin`, `weighted_round_robin`, `least_connections`, `ip_hash`
- Unhealthy hosts are automatically skipped
- `ip_hash` uses the connection address and ignores client headers; behind another proxy, all requests share one upstream

### Health checking

- HTTP GET per upstream on a configurable path (default: `/`) and interval (default: 5 s); a status below 500 is healthy
- Prometheus gauge exported per host

### Forwarded headers

- `X-Forwarded-For`, `X-Forwarded-Host`, `X-Forwarded-Proto`, and `X-Real-IP` set on every proxied request
- Inbound values are replaced, unless the connection comes from an address in `RP_TRUSTED_PROXY_CIDRS`. Set it if this proxy runs behind a load balancer; otherwise upstreams see the balancer as the client, and `http` if the balancer ends TLS

### Observability

- `/healthz` and `/metrics` on a separate admin listener (default: `:9090`)
- Per-route request counter and latency histogram via the `prometheus` middleware

### Middleware (per-route)

- `prometheus` - per-route Prometheus metrics
- `rate_limiter` - sliding-window rate limit by client IP
- `waf` - Web Application Firewall; blocks or logs requests matching built-in attack signatures
- `basic_auth` - bcrypt-hashed credentials loaded from a file
- `headers` - request/response header manipulation
- `rewrite` - request path rewriting (first matching rule wins)
- `cache_control` - LRU-backed response cache with TTL

Middleware is configured as an **ordered list**. The proxy assigns each type a **phase** and reorders the chain by phase (outermost -> innermost):

```
observe(prometheus) -> guard(rate_limiter, waf) -> authenticate(basic_auth) -> shape(headers, rewrite) -> cache(cache_control)
```

Phase boundaries enforce the orderings that matter (observers wrap everything; rejections precede auth; auth precedes the cache; rewrite precedes the cache so the cache key reflects the rewritten path). **Within a phase your list order is preserved and a type may repeat** - For example, you control whether `headers` runs before or after `rewrite`, and you can have several `headers`/`rewrite` blocks. Custom middleware register with a phase and slot into the chain automatically.

### Graceful shutdown

- SIGINT/SIGTERM cancels the root context, stopping the config watcher and draining the HTTP server within 5 s

---

## Configuration model

This project uses **two configuration lifecycles**:

1. **Bootstrap config (restart required)**\
   Process wiring and startup behavior. Changes require restarting the process.

2. **Runtime config (hot-reloadable YAML)**\
   Routing and middleware behavior loaded from a configured path. Changes are applied without restart.

### Restart-required (bootstrap) settings

These should be provided via CLI flags / env vars and are **not** part of runtime route YAML:

- Runtime config file path (default: `config.yaml`)
- Runtime config reload interval (default: `5s`)
- Server listen address (default: `:8080`)
- Server read timeout (default: `10s`)
- Admin listen address (default: `:9090`; empty disables)
- TLS certificate and key files (set both to enable HTTPS)
- Trusted proxy IPs or CIDRs, comma-separated (default: none)
- Global logger level (`debug|info|warn|error`, default: `info`)
- Global logger format (`text|json`, default: `text`)
- Global logger output (`stdout|stderr|/path/to/file`, default: `stdout`)
- Access log output (`stdout|stderr|/path/to/file`, default: `stdout`)
- Access log format (`json` or `combined` for Apache Combined Log Format, default: `json`)

Env vars (each has a matching CLI flag; flags win):

- `RP_CONFIG_PATH`
- `RP_CONFIG_RELOAD_INTERVAL`
- `RP_LISTEN_ADDR`
- `RP_ADMIN_ADDR`
- `RP_READ_TIMEOUT`
- `RP_LOG_LEVEL`
- `RP_LOG_FORMAT`
- `RP_LOG_OUTPUT`
- `RP_ACCESS_LOG_OUTPUT`
- `RP_ACCESS_LOG_FORMAT`
- `RP_TLS_CERT`
- `RP_TLS_KEY`
- `RP_TRUSTED_PROXY_CIDRS`

### Hot-reloadable (runtime YAML) settings

These should be provided via the YAML runtime config:

- `routes`
- route upstreams / balancer strategy / weights
- route health-check settings
- per-route middleware list and middleware-specific fields

---

## Runtime YAML reference

```yaml
routes:
  /api:
    upstreams:
      - "http://localhost:8081"
      - "http://localhost:8082"
    lb_strategy: round_robin  # "random" (default) | "round_robin" | "weighted_round_robin" | "least_connections" | "ip_hash"
    weights: # only for weighted_round_robin; omitted hosts default to weight 1
      "http://localhost:8081": 3
      "http://localhost:8082": 1
    healthcheck_interval_seconds: 5 # default: 5
    healthcheck_path: / # optional, defaults to "/"
    middleware: # ordered list; the proxy reorders by phase (see above)
      - rate_limiter:
          max_requests: 100
          window_size_seconds: 60
          stale_client_ttl_seconds: 300
          trust_proxy_headers: false
          trusted_proxies: 1
      - basic_auth:
          file: ./examples/basic_auth # lines: "user:bcrypt_hash"
      - cache_control:
          duration: 30s # Go duration string
          max_items: 200
      - prometheus:
          route: /api # label used in metrics
      - waf:
          mode: block # "block" (default) | "log"
          rules: # omit to enable all; or list a subset:
            - sql_injection
            - xss
            - path_traversal
            - command_injection
          max_body_bytes: 65536 # bytes of request body to inspect
```

For a working example see [`examples/config.yaml`](./examples/config.yaml).

---

### Middleware fields

| Middleware | Field | Description |
|------------|-------|-------------|
| `rate_limiter` | `max_requests` | Maximum requests allowed in the window |
| `rate_limiter` | `window_size_seconds` | Sliding window size in seconds |
| `rate_limiter` | `stale_client_ttl_seconds` | Eviction TTL for inactive client buckets |
| `rate_limiter` | `trust_proxy_headers` | If `true`, derive client IP from `X-Forwarded-For`/`X-Real-IP` |
| `rate_limiter` | `trusted_proxies` | Number of trusted proxies in front; the client IP is that many entries from the right of `X-Forwarded-For` (default: 1) |
| `rate_limiter` | `max_clients` | Maximum tracked clients; new clients get 429 at the cap (default: 100000) |
| `basic_auth` | `file` | Path to credentials file (`user:bcrypt_hash` per line); successful checks are cached in memory until the config reloads |
| `cache_control` | `duration` | Response TTL as a Go duration string (e.g. `30s`, `5m`) |
| `cache_control` | `max_items` | Maximum number of cached responses (LRU eviction) |
| `cache_control` | `credential_headers` | Request headers that identify a user, besides `Authorization` and `Cookie` (default: `[X-API-Key]`) |
| `cache_control` | `max_body_bytes` | Largest response body to cache (default: 1 MiB) |
| `headers` | `request`, `response` | Each takes `set` (map), `add` (map), `remove` (list) |
| `rewrite` | `rules` | List of `match` (regex) and `replace` (may use `$1`); first match wins |
| `prometheus` | `route` | Route label attached to all emitted metrics |
| `waf` | `mode` | `block` to reject with 403, or `log` to warn and pass through |
| `waf` | `rules` | Rule sets to enable: `sql_injection`, `xss`, `path_traversal`, `command_injection`; omit for all |
| `waf` | `max_body_bytes` | Max request body bytes to inspect (default: 65536) |

---

### Cache rules

`cache_control` is a shared cache for `GET` and `HEAD`.

- Stored statuses: 200, 203, 204, 301, 308, 404, 410.
- Not stored: `private`, `no-store`, `no-cache`, `max-age=0`, `s-maxage=0`, `Set-Cookie`, or `Vary` on anything but `Accept-Encoding`.
- Requests with `Authorization`, `Cookie`, or a `credential_headers` header use the cache only for `public` or `s-maxage` responses.
- Requests with `Range` or `Upgrade` bypass the cache.

---

### Endpoints

| Listener | Endpoint | Description |
|----------|----------|-------------|
| Public (`:8080`) | route paths | Proxied to an upstream; longest prefix wins, and Go `http.ServeMux` wildcards work |
| Admin (`:9090`) | `/healthz` | `200 ok`, or `503` if the last config reload failed |
| Admin (`:9090`) | `/metrics` | Prometheus metrics |

---

### Prometheus metrics

| Metric | Type | Labels |
|--------|------|--------|
| `proxy_requests_total` | Counter | `route`, `method`, `status` |
| `proxy_request_duration_seconds` | Histogram | `route`, `method` |
| `proxy_upstream_healthy` | Gauge | `host` |

Non-standard request methods are recorded with `method="other"`.

---

### Running

```bash
make run        # go run ./... using configured bootstrap/runtime settings
make fmt        # gofmt all Go files
make lint       # golangci-lint run
go test ./...
go test -race ./...
```

---

### References

- [Traefik](https://doc.traefik.io/traefik/)
- [OpenFaas Watchdog](https://github.com/openfaas/of-watchdog)
- [Caddy](https://caddyserver.com/)
- [Reproxy](https://github.com/umputun/reproxy)

### License

MIT
