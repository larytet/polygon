package proxy_test

import (
	"context"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/larytet/polygon/internal/evict"
	"github.com/larytet/polygon/internal/proxy"
	"github.com/larytet/polygon/internal/telemetry"
	"github.com/larytet/polygon/internal/upstream"
)

// withTelemetry swaps in a proxy and upstream client that report to an in-memory reader.
func withTelemetry(e *env, maxBytes int64) (*sdkmetric.ManualReader, *telemetry.Telemetry) {
	reader := sdkmetric.NewManualReader()
	tel := telemetry.NewFrom(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	tel.ObserveCache(func() (int64, int, int64) { return e.st.Size(), len(e.st.Snapshot()), maxBytes })
	e.up = upstream.New(upstream.Options{BaseURL: e.m.srv.URL, APIKey: testKey, RPS: 1000, Burst: 1000,
		Concurrency: 8, MaxRetries: 3, WaitTimeout: 5 * time.Second, BackoffBase: time.Millisecond, Telemetry: tel})
	e.p = proxy.New(proxy.Options{Store: e.st, Upstream: e.up, Now: func() time.Time { return e.now },
		FinalizeDelay: 24 * time.Hour, MaxBytes: maxBytes, Telemetry: tel})
	e.ts.Config.Handler = e.p
	return reader, tel
}

// sum adds up a counter's data points whose attributes include all of want.
func sum(t *testing.T, r *sdkmetric.ManualReader, name string, want ...attribute.KeyValue) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					if p.Attributes.Len() >= 0 && has(p.Attributes, want) {
						total += p.Value
					}
				}
			case metricdata.Gauge[int64]:
				for _, p := range d.DataPoints {
					total += p.Value
				}
			case metricdata.Histogram[float64]:
				for _, p := range d.DataPoints {
					if has(p.Attributes, want) {
						total += int64(p.Count)
					}
				}
			}
		}
	}
	return total
}

func has(set attribute.Set, want []attribute.KeyValue) bool {
	for _, kv := range want {
		if v, ok := set.Value(kv.Key); !ok || v != kv.Value {
			return false
		}
	}
	return true
}

func kv(k, v string) attribute.KeyValue { return attribute.String(k, v) }

func TestMetricsRequestsCacheAndUpstream(t *testing.T) {
	e := newEnv(t)
	r, _ := withTelemetry(e, 1<<30)
	e.get(t, aapl+"2026-10-01/2026-10-05") // miss: 1 upstream call (3 per page => 2 pages)
	e.get(t, aapl+"2026-10-01/2026-10-05") // hit
	e.get(t, aapl+"2026-10-01/2026-10-09") // partial
	e.get(t, "/v3/reference/tickers")      // bypass

	if got := sum(t, r, "polygonproxy.requests", kv("cache", "MISS"), kv("endpoint", "aggs"), kv("status", "2xx")); got != 1 {
		t.Fatalf("MISS=%d", got)
	}
	if got := sum(t, r, "polygonproxy.requests", kv("cache", "HIT")); got != 1 {
		t.Fatalf("HIT=%d", got)
	}
	if got := sum(t, r, "polygonproxy.requests", kv("cache", "PARTIAL")); got != 1 {
		t.Fatalf("PARTIAL=%d", got)
	}
	if got := sum(t, r, "polygonproxy.requests", kv("cache", "BYPASS"), kv("endpoint", "other")); got != 1 {
		t.Fatalf("BYPASS=%d", got)
	}
	if got := sum(t, r, "polygonproxy.request.duration"); got != 4 {
		t.Fatalf("duration samples=%d", got)
	}
	// calls to Polygon seen by the mock must equal the counter
	if got, want := sum(t, r, "polygonproxy.upstream.requests"), e.m.calls.Load(); got != want {
		t.Fatalf("upstream.requests=%d mock saw %d", got, want)
	}
	if got := sum(t, r, "polygonproxy.upstream.requests", kv("endpoint", "other"), kv("status", "2xx")); got != 1 {
		t.Fatalf("other upstream=%d", got)
	}
	// cache size gauges
	if b := sum(t, r, "polygonproxy.cache.bytes"); b != e.st.Size() || b == 0 {
		t.Fatalf("cache.bytes=%d store=%d", b, e.st.Size())
	}
	if n := sum(t, r, "polygonproxy.cache.segments"); n != int64(len(e.st.Snapshot())) || n != 2 {
		t.Fatalf("segments=%d", n)
	}
	if sum(t, r, "polygonproxy.cache.limit") != 1<<30 {
		t.Fatal("limit")
	}
}

func TestMetricsErrorCounters(t *testing.T) {
	e := newEnv(t)
	r, _ := withTelemetry(e, 1<<30)
	e.get(t, "/v2/aggs/ticker/AA%2F..%2FPL/range/1/day/2026-10-01/2026-10-05") // 400
	e.m.fail = 100
	e.get(t, aapl+"2026-10-05/2026-10-07") // 429 after retries
	if got := sum(t, r, "polygonproxy.errors", kv("type", "client_error")); got != 1 {
		t.Fatalf("client_error=%d", got)
	}
	if got := sum(t, r, "polygonproxy.errors", kv("type", "rate_limited")); got != 1 {
		t.Fatalf("rate_limited=%d", got)
	}
	if got := sum(t, r, "polygonproxy.requests", kv("cache", "ERROR"), kv("status", "4xx")); got != 2 {
		t.Fatalf("ERROR requests=%d", got)
	}
	// 1 initial attempt + 3 retries, every one answered 429
	if got := sum(t, r, "polygonproxy.upstream.requests", kv("status", "4xx")); got != 4 {
		t.Fatalf("upstream 4xx=%d", got)
	}
	if got := sum(t, r, "polygonproxy.upstream.retries", kv("reason", "429")); got != 3 {
		t.Fatalf("retries=%d", got)
	}
}

func TestMetricsWriteSkippedCorruptAndEvicted(t *testing.T) {
	e := newEnv(t)
	r, tel := withTelemetry(e, 6000) // tiny cap: the third series is not cached
	e.get(t, "/v2/aggs/ticker/A/range/1/day/2026-10-05/2026-10-09")
	e.get(t, "/v2/aggs/ticker/B/range/1/day/2026-10-05/2026-10-09")
	e.get(t, "/v2/aggs/ticker/C/range/1/day/2026-10-05/2026-10-09")
	e.get(t, "/v2/aggs/ticker/D/range/1/day/2026-10-05/2026-10-09")
	if sum(t, r, "polygonproxy.errors", kv("type", "write_skipped")) == 0 {
		t.Fatal("write_skipped not counted")
	}
	if sum(t, r, "polygonproxy.requests", kv("cache", "BYPASS")) == 0 {
		t.Fatal("capped answer should be BYPASS")
	}
	ev := evict.New(e.st, evict.Options{MaxBytes: 1, Soft: 0.5, Low: 0.1, BytesPerMinute: 1 << 30, FilesPerMinute: 100,
		MaxSeriesFrac: 1, Now: func() time.Time { return e.now }, Telemetry: tel})
	if !ev.Step() {
		t.Fatal("evict")
	}
	if sum(t, r, "polygonproxy.cache.evicted.files") != 1 || sum(t, r, "polygonproxy.cache.evicted.bytes") == 0 {
		t.Fatal("evicted counters")
	}
}
