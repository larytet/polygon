package telemetry

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNormalize(t *testing.T) {
	c := Config{}
	if err := c.Normalize(); err != nil || c.ServiceName != "polygonproxy" || c.MetricsIntervalSeconds != 15 {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range []Config{{Endpoint: "collector:4318"}, {Endpoint: "ftp://x"}, {MetricsIntervalSeconds: -1}} {
		if bad.Normalize() == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestDisabledIsNoop(t *testing.T) {
	tel := New(Config{})
	tel.Request("aggs", "HIT", 200, time.Millisecond)
	tel.Upstream("aggs", 0, time.Millisecond)
	tel.Error("x")
	tel.Shutdown(time.Second)
}

// With telemetry enabled, metrics are posted as OTLP/HTTP to <endpoint>/v1/metrics.
func TestOTLPExport(t *testing.T) {
	var mu sync.Mutex
	var path string
	var size int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		path, size = r.URL.Path, len(b)
		mu.Unlock()
	}))
	defer srv.Close()
	c := Config{Enabled: true, Endpoint: srv.URL, MetricsIntervalSeconds: 0.05}
	if err := c.Normalize(); err != nil {
		t.Fatal(err)
	}
	tel := New(c)
	tel.Request("aggs", "MISS", 200, time.Millisecond)
	tel.Shutdown(2 * time.Second) // flushes
	mu.Lock()
	defer mu.Unlock()
	if !strings.HasSuffix(path, "/v1/metrics") || size == 0 {
		t.Fatalf("no export received: path=%q size=%d", path, size)
	}
}
