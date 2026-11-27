// Package telemetry holds the OpenTelemetry metric instruments of the proxy.
//
// With [telemetry] enabled = false (default) the providers are no-ops, so every call is cheap and nothing is exported.
// Providers are local to the Telemetry value, never the process-wide globals. Meter "polygonproxy":
//
//	polygonproxy.requests              counter    {request}  endpoint = aggs|other, cache = HIT|PARTIAL|MISS|BYPASS|ERROR, status = 2xx|4xx|5xx
//	polygonproxy.request.duration      histogram  s          endpoint, cache
//	polygonproxy.upstream.requests     counter    {request}  endpoint = aggs|other, status = 2xx|3xx|4xx|5xx|error   (every attempt sent to Polygon)
//	polygonproxy.upstream.duration     histogram  s          endpoint
//	polygonproxy.upstream.retries      counter    {retry}    reason = 429|5xx|network
//	polygonproxy.errors                counter    {error}    type = client_error|rate_limited|upstream_unavailable|upstream_error|
//	                                                          rate_wait_timeout|corrupt_segment|write_skipped|write_failed
//	polygonproxy.cache.evicted.files   counter    {file}
//	polygonproxy.cache.evicted.bytes   counter    By
//	polygonproxy.cache.bytes           gauge      By         accounted size: segments plus index
//	polygonproxy.cache.segments        gauge      {file}
//	polygonproxy.cache.limit           gauge      By         cache.max_bytes (hard cap)
package telemetry

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
)

// Config is the [telemetry] section.
type Config struct {
	Enabled                bool    `toml:"enabled"`
	Endpoint               string  `toml:"endpoint"`                 // OTLP/HTTP base URL, e.g. http://collector:4318; empty: OTEL_EXPORTER_OTLP_ENDPOINT or http://localhost:4318
	ServiceName            string  `toml:"service_name"`             // default polygonproxy
	MetricsIntervalSeconds float64 `toml:"metrics_interval_seconds"` // default 15
}

// Normalize applies defaults and validates.
func (c *Config) Normalize() error {
	if c.ServiceName == "" {
		c.ServiceName = "polygonproxy"
	}
	if c.MetricsIntervalSeconds == 0 {
		c.MetricsIntervalSeconds = 15
	}
	if c.MetricsIntervalSeconds < 0 {
		return fmt.Errorf("telemetry.metrics_interval_seconds must be positive")
	}
	if c.Endpoint != "" {
		u, err := url.Parse(c.Endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("telemetry.endpoint must be an http:// or https:// URL, for example http://collector:4318")
		}
	}
	return nil
}

type Telemetry struct {
	meter metric.Meter

	// Live holds the in-process counters behind the web console.
	Live Live

	requests     metric.Int64Counter
	reqDuration  metric.Float64Histogram
	upRequests   metric.Int64Counter
	upDuration   metric.Float64Histogram
	upRetries    metric.Int64Counter
	errors       metric.Int64Counter
	evictedFiles metric.Int64Counter
	evictedBytes metric.Int64Counter

	shutdown []func(context.Context) error
}

// Noop returns instruments that record nothing.
func Noop() *Telemetry { return NewFrom(metricnoop.NewMeterProvider()) }

// New builds the telemetry from config; disabled means no-op.
func New(c Config) *Telemetry {
	var meters metric.MeterProvider = metricnoop.NewMeterProvider()
	var shutdown []func(context.Context) error
	if c.Enabled {
		res, err := resource.Merge(resource.Default(), resource.NewSchemaless(attribute.String("service.name", c.ServiceName)))
		if err != nil {
			log.Printf("telemetry: resource: %v", err)
			res = resource.Default()
		}
		opts := []otlpmetrichttp.Option{}
		if c.Endpoint != "" {
			u, _ := url.Parse(c.Endpoint) // validated by Normalize
			opts = append(opts, otlpmetrichttp.WithEndpoint(u.Host))
			if u.Scheme == "http" {
				opts = append(opts, otlpmetrichttp.WithInsecure())
			}
			if p := strings.TrimRight(u.Path, "/"); p != "" {
				opts = append(opts, otlpmetrichttp.WithURLPath(p+"/v1/metrics"))
			}
		}
		if exp, err := otlpmetrichttp.New(context.Background(), opts...); err != nil {
			log.Printf("telemetry: metrics exporter: %v", err)
		} else {
			reader := sdkmetric.NewPeriodicReader(exp, sdkmetric.WithInterval(time.Duration(c.MetricsIntervalSeconds*float64(time.Second))))
			p := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader), sdkmetric.WithResource(res))
			meters, shutdown = p, append(shutdown, p.Shutdown)
		}
		log.Printf("telemetry: exporting metrics to %s", firstNonEmpty(c.Endpoint, "the OTEL_EXPORTER_OTLP_* default"))
	}
	t := NewFrom(meters)
	t.shutdown = shutdown
	return t
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// NewFrom builds the instruments on a given provider (tests pass an in-memory one).
func NewFrom(meters metric.MeterProvider) *Telemetry {
	m := meters.Meter("polygonproxy")
	t := &Telemetry{meter: m}
	t.requests, _ = m.Int64Counter("polygonproxy.requests", metric.WithUnit("{request}"), metric.WithDescription("Requests served to clients by endpoint, cache result and status class"))
	t.reqDuration, _ = m.Float64Histogram("polygonproxy.request.duration", metric.WithUnit("s"), metric.WithDescription("Time to answer a client request"), metric.WithExplicitBucketBoundaries(0.001, 0.005, 0.02, 0.05, 0.1, 0.5, 1, 5, 30, 120))
	t.upRequests, _ = m.Int64Counter("polygonproxy.upstream.requests", metric.WithUnit("{request}"), metric.WithDescription("Calls sent to Polygon, one per attempt, by status class"))
	t.upDuration, _ = m.Float64Histogram("polygonproxy.upstream.duration", metric.WithUnit("s"), metric.WithDescription("Duration of one call to Polygon"), metric.WithExplicitBucketBoundaries(0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 15, 60))
	t.upRetries, _ = m.Int64Counter("polygonproxy.upstream.retries", metric.WithUnit("{retry}"), metric.WithDescription("Upstream attempts repeated after 429, 5xx or a network error"))
	t.errors, _ = m.Int64Counter("polygonproxy.errors", metric.WithUnit("{error}"), metric.WithDescription("Errors by type"))
	t.evictedFiles, _ = m.Int64Counter("polygonproxy.cache.evicted.files", metric.WithUnit("{file}"), metric.WithDescription("Segments removed by the background evictor"))
	t.evictedBytes, _ = m.Int64Counter("polygonproxy.cache.evicted.bytes", metric.WithUnit("By"), metric.WithDescription("Bytes removed by the background evictor"))
	return t
}

// ObserveCache registers the cache gauges; read is called whenever the SDK collects.
func (t *Telemetry) ObserveCache(read func() (bytes int64, segments int, limit int64)) {
	bytesG, _ := t.meter.Int64ObservableGauge("polygonproxy.cache.bytes", metric.WithUnit("By"), metric.WithDescription("Accounted cache size: segments plus index"))
	segG, _ := t.meter.Int64ObservableGauge("polygonproxy.cache.segments", metric.WithUnit("{file}"), metric.WithDescription("Number of stored segments"))
	limG, _ := t.meter.Int64ObservableGauge("polygonproxy.cache.limit", metric.WithUnit("By"), metric.WithDescription("cache.max_bytes, the hard cap"))
	_, err := t.meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		b, n, l := read()
		o.ObserveInt64(bytesG, b)
		o.ObserveInt64(segG, int64(n))
		o.ObserveInt64(limG, l)
		return nil
	}, bytesG, segG, limG)
	if err != nil {
		log.Printf("telemetry: gauges: %v", err)
	}
}

func attr(k, v string) attribute.KeyValue { return attribute.String(k, v) }

// StatusClass maps an HTTP status to 2xx, 4xx and so on.
func StatusClass(code int) string { return fmt.Sprintf("%dxx", code/100) }

// Request records one answered client request.
func (t *Telemetry) Request(endpoint, cache string, status int, d time.Duration) {
	t.Live.request(d)
	ctx := context.Background()
	t.requests.Add(ctx, 1, metric.WithAttributes(attr("endpoint", endpoint), attr("cache", cache), attr("status", StatusClass(status))))
	t.reqDuration.Record(ctx, d.Seconds(), metric.WithAttributes(attr("endpoint", endpoint), attr("cache", cache)))
}

// Upstream records one call sent to Polygon. status 0 means a network error.
func (t *Telemetry) Upstream(endpoint string, status int, d time.Duration) {
	t.Live.upstream(status, d)
	ctx := context.Background()
	class := "error"
	if status > 0 {
		class = StatusClass(status)
	}
	t.upRequests.Add(ctx, 1, metric.WithAttributes(attr("endpoint", endpoint), attr("status", class)))
	t.upDuration.Record(ctx, d.Seconds(), metric.WithAttributes(attr("endpoint", endpoint)))
}

// Retry records a repeated upstream attempt; reason is 429, 5xx or network.
func (t *Telemetry) Retry(reason string) {
	t.Live.Retries.Add(1)
	t.upRetries.Add(context.Background(), 1, metric.WithAttributes(attr("reason", reason)))
}

// Error counts an error by type.
func (t *Telemetry) Error(kind string) {
	t.Live.error(kind)
	t.errors.Add(context.Background(), 1, metric.WithAttributes(attr("type", kind)))
}

// Evicted records segments removed by the evictor.
func (t *Telemetry) Evicted(files int, bytes int64) {
	t.evictedFiles.Add(context.Background(), int64(files))
	t.evictedBytes.Add(context.Background(), bytes)
}

// Shutdown flushes pending metrics.
func (t *Telemetry) Shutdown(timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for _, s := range t.shutdown {
		if err := s(ctx); err != nil {
			log.Printf("telemetry: shutdown: %v", err)
		}
	}
}
