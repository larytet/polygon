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

Not yet implemented: cached reference endpoints (tickers, splits, dividends, news), grouped daily and open-close storage, split invalidation, `verify`/`warm`/`purge` commands, circuit breaker, stale-on-error, full Prometheus metrics, `next_url` paging of proxy answers (the full range is returned in one response).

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

Docker Compose e2e of the proxy and the eviction: `go test -tags=e2e -count=1 -timeout 10m ./e2e/...` (needs Docker). Browser tests of the web console (Playwright, Node 20 or newer, Chrome or Chromium):

```sh
cd e2e/ui
npm ci && npx playwright install chromium    # once; or PW_CHROME=/usr/bin/google-chrome
npm test                                      # builds the proxy and an emulator, starts three processes, runs 16 tests in about 40 s
```

## Layout

`cmd/polygonproxy` CLI and server wiring, `internal/config` TOML, `internal/store` Parquet and index, `internal/upstream` client, `internal/proxy` handler, `internal/evict` background evictor, `internal/ui` web console, `e2e/` Compose suite, `e2e/ui` browser tests. Specification and test plan live in `doc/` (not tracked).

## Web console

`http://<admin_listen>/ui/` (for example `http://127.0.0.1:8081/ui/`). The page asks for `server.admin_token` and sends it as a Bearer header; it follows the browser's light or dark theme and loads nothing from other sites.

- **Overview**: requests, hit ratio, Polygon calls, errors, cache fill, answers by cache result, errors by type, rate limit.
- **Performance**: requests per second, answer latency (p50, p95), hit ratio, Polygon calls per second against the limit, Polygon call duration, errors per second. Samples every 10 s, one hour kept in memory.
- **Cache**: used against the cap with the soft and low watermarks, segments, evicted files and bytes, free disk, size by timespan, the largest series.
- **Configuration**: every setting as a form. Click a value to edit it, Enter applies it to the form, Esc cancels. Nothing is written until **Save config**; **Review changes** shows a diff. Comments in the file are kept.
- **config.toml**: the raw text, in sync with the form. Secrets (`api_key`, `admin_token`, `client_token`) are shown as `***` and a `***` that is left alone keeps the stored value.

```toml
[ui]
allow_edit = false        # true: the console may save the config file (atomic write, mode kept)
allow_restart = false     # true: "Restart now" exits with code 3; systemd Restart=on-failure starts the process again
sample_interval = "10s"
```

A saved config takes effect after a restart; a banner shows while the file on disk differs from what the process started with. Save is refused when the file changed on disk after the page loaded it. Writes need the `X-Requested-With: polygonproxy-ui` header and a same-host `Origin`. Whoever can save the config can point `polygon.base_url` elsewhere, so keep `allow_edit` off unless you trust everyone who has the admin token. JSON API: `GET /ui/api/status`, `/ui/api/metrics?range=5m|15m|1h`, `/ui/api/config`, `POST /ui/api/config/validate`, `PUT /ui/api/config`, `POST /ui/api/restart`.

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
