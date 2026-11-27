# polygon proxy

Caching proxy for the [Polygon.io](https://polygon.io) REST API, written in Go. Clients keep calling Polygon-style URLs and only change the base URL. The proxy owns the API key, stores aggregate bars in Parquet files, and fetches from Polygon only the date ranges it does not have yet.

## Status (phase 1, work in progress)

Implemented:
- Range-aware cache for `/v2/aggs/ticker/{t}/range/{m}/{span}/{from}/{to}` (date ranges): hit, partial hit, miss, covered-empty ranges, weekends inside a range, `adjusted` and `sort` honoured, upstream pagination followed.
- Only final sessions (older than `finalize_delay`) extend coverage. Newer data is served with a short in-memory TTL.
- Every other endpoint is forwarded unchanged (`X-Cache: BYPASS`).
- Rate limiter (default 30 calls/s), retries with `Retry-After`/back-off, concurrency cap, one fetch for many concurrent identical requests.
- Parquet (zstd) segments written atomically, JSON index, crash recovery at start, corrupt segments fall back to upstream.
- Eviction is a separate background worker that wakes up about once a minute; writes never evict. LRU-style score, watermarks, per-minute rate limit, protection of recent and in-use segments.
- OpenTelemetry metrics (OTLP/HTTP, off by default) for client requests, cache hit/miss, cache size, upstream calls and errors, plus a plain-text `/metrics` on the admin port.
- The API key is read only from the TOML file, sent upstream in an `Authorization` header, and stripped from client requests, logs and the cache.

Not yet implemented: cached reference endpoints (tickers, splits, dividends, news), grouped daily and open-close storage, split invalidation, `verify`/`warm`/`purge` commands, circuit breaker, stale-on-error, full Prometheus metrics, `next_url` paging of proxy answers (the full range is returned in one response), and the Docker Compose e2e suite. The live check against the real Polygon has not been run yet.

## Run

```sh
cp polygonproxy.example.toml polygonproxy.toml   # set api_key, admin_token, cache.dir
chmod 600 polygonproxy.toml
go build -o polygonproxy ./cmd/polygonproxy
./polygonproxy serve --config polygonproxy.toml
curl -i 'http://127.0.0.1:8080/v2/aggs/ticker/AAPL/range/1/day/2025-01-01/2025-03-31'
```

Response headers: `X-Cache` (HIT, PARTIAL, MISS, BYPASS), `X-Cache-Upstream-Calls`, `X-Proxy-Request-Id`. Admin port (bearer token): `/healthz`, `/metrics`, `/admin/stats`, `/admin/config` (key redacted).

## Test

```sh
go vet ./... && go test -race ./...
```

Tests run against an in-process mock Polygon, no network or key needed.

## Layout

`cmd/polygonproxy` CLI and server wiring, `internal/config` TOML, `internal/store` Parquet and index, `internal/upstream` client, `internal/proxy` handler, `internal/evict` background evictor. Specification and test plan live in `doc/` (not tracked).

## Metrics (OpenTelemetry)

Optional and off by default; with it off the instruments are no-ops. Enable in the TOML file:

```toml
[telemetry]
enabled = true
endpoint = "http://otel-collector:4318"   # base URL; empty uses OTEL_EXPORTER_OTLP_ENDPOINT or http://localhost:4318
service_name = "polygonproxy"
metrics_interval_seconds = 15
```

Meter `polygonproxy`:

| metric | type | attributes |
|---|---|---|
| `polygonproxy.requests` | counter | `endpoint` = aggs, other; `cache` = HIT, PARTIAL, MISS, BYPASS, ERROR; `status` = 2xx, 4xx, 5xx |
| `polygonproxy.request.duration` | histogram, s | `endpoint`, `cache` |
| `polygonproxy.upstream.requests` | counter, one per attempt sent to Polygon | `endpoint`, `status` = 2xx, 4xx, 5xx, error |
| `polygonproxy.upstream.duration` | histogram, s | `endpoint` |
| `polygonproxy.upstream.retries` | counter | `reason` = 429, 5xx, network |
| `polygonproxy.errors` | counter | `type` = client_error, rate_limited, upstream_unavailable, upstream_error, rate_wait_timeout, corrupt_segment, write_skipped, write_failed |
| `polygonproxy.cache.bytes`, `.segments`, `.limit` | gauges | |
| `polygonproxy.cache.evicted.files`, `.bytes` | counters | |

Hit ratio is `requests{cache=HIT}` over all aggregate requests; calls saved is requests minus `upstream.requests`.
