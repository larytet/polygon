//go:build e2e

// End-to-end tests: the real proxy binary and an emulated Polygon in Docker Compose.
// Run: go test -tags=e2e -count=1 -timeout 10m ./e2e/...
package e2e

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	proxyURL = "http://127.0.0.1:18080"
	adminURL = "http://127.0.0.1:18081"
	emuURL   = "http://127.0.0.1:19000"
	testKey  = "e2e-test-key-7f3a9c"
)

func sh(name string, args ...string) (string, error) {
	c := exec.Command(name, args...)
	out, err := c.CombinedOutput()
	return string(out), err
}

func TestMain(m *testing.M) {
	os.MkdirAll("build", 0o755)
	for _, b := range [][2]string{{"build/polygonproxy", "../cmd/polygonproxy"}, {"build/emulator", "./emulator"}} {
		c := exec.Command("go", "build", "-trimpath", "-o", b[0], b[1])
		c.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
		if out, err := c.CombinedOutput(); err != nil {
			fmt.Println("build failed:", string(out))
			os.Exit(1)
		}
	}
	sh("docker", "compose", "-p", "polygone2e", "down", "-v")
	if out, err := sh("docker", "compose", "-p", "polygone2e", "up", "-d", "--build"); err != nil {
		fmt.Println("compose up failed:", out)
		os.Exit(1)
	}
	code := 1
	if waitHealthy() {
		code = m.Run()
	} else {
		out, _ := sh("docker", "compose", "-p", "polygone2e", "logs")
		fmt.Println("stack not healthy:\n", out)
	}
	sh("docker", "compose", "-p", "polygone2e", "down", "-v")
	os.Exit(code)
}

func waitHealthy() bool {
	for i := 0; i < 60; i++ {
		a, e1 := adminGet("/healthz")
		_, e2 := http.Get(emuURL + "/healthz")
		if e1 == nil && a == "ok\n" && e2 == nil {
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

func adminGet(path string) (string, error) {
	req, _ := http.NewRequest("GET", adminURL+path, nil)
	req.Header.Set("Authorization", "Bearer e2e-admin")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b), nil
}

func metric(t *testing.T, name string) int64 {
	body, err := adminGet("/metrics")
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(strings.NewReader(body))
	for sc.Scan() {
		var n string
		var v int64
		if _, err := fmt.Sscanf(sc.Text(), "%s %d", &n, &v); err == nil && n == name {
			return v
		}
	}
	t.Fatalf("metric %s missing", name)
	return 0
}

type stats struct {
	Total   int            `json:"total"`
	BadAuth int            `json:"bad_auth"`
	ByTick  map[string]int `json:"by_ticker"`
}

func emuStats(t *testing.T) stats {
	resp, err := http.Get(emuURL + "/control/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var s stats
	json.NewDecoder(resp.Body).Decode(&s)
	return s
}

func get(t *testing.T, path string) (int, http.Header, int) {
	resp, err := http.Get(proxyURL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Count int `json:"resultsCount"`
	}
	json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, resp.Header, body.Count
}

func aggs(tk, from, to string) string {
	return "/v2/aggs/ticker/" + tk + "/range/1/day/" + from + "/" + to
}

// TC-E2E-02, 03, 09, 20: call counts seen by the emulator, key handling.
func TestCallCountsAndKey(t *testing.T) {
	base := emuStats(t).Total
	code, h, n := get(t, aggs("ZZA", "2025-03-03", "2025-03-28")+"?apiKey=client-key")
	if code != 200 || h.Get("X-Cache") != "MISS" || n != 20 {
		t.Fatalf("code=%d cache=%s n=%d", code, h.Get("X-Cache"), n)
	}
	if got := emuStats(t).Total - base; got != 1 {
		t.Fatalf("first request: emulator calls=%d", got)
	}
	_, h, _ = get(t, aggs("ZZA", "2025-03-03", "2025-03-28"))
	if h.Get("X-Cache") != "HIT" || emuStats(t).Total-base != 1 {
		t.Fatal("repeat must be a hit with no emulator call")
	}
	_, h, n = get(t, aggs("ZZA", "2025-03-03", "2025-04-04")) // one more week
	if h.Get("X-Cache") != "PARTIAL" || emuStats(t).Total-base != 2 || n != 25 {
		t.Fatalf("extension: cache=%s calls=%d n=%d", h.Get("X-Cache"), emuStats(t).Total-base, n)
	}
	if emuStats(t).BadAuth != 0 {
		t.Fatal("emulator saw a wrong key or a client apiKey")
	}
	var wg sync.WaitGroup
	b2 := emuStats(t).Total
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); get(t, aggs("ZZB", "2025-01-02", "2025-01-31")) }()
	}
	wg.Wait()
	if got := emuStats(t).Total - b2; got != 1 {
		t.Fatalf("100 concurrent identical requests made %d emulator calls", got)
	}
	// TC-E2E-08 (light): the key must not appear in container logs.
	for _, svc := range []string{"proxy", "emulator"} {
		logs, _ := sh("docker", "compose", "-p", "polygone2e", "logs", svc)
		if strings.Contains(logs, testKey) || strings.Contains(logs, "client-key") {
			t.Fatalf("key found in %s logs", svc)
		}
	}
}

// TC-E2E-14, 15, 17: tiny cache, slow background eviction, refetch of only the evicted ranges.
func TestEviction(t *testing.T) {
	adminCap := int64(20000)
	evictedBefore := metric(t, "evicted_files_total")
	tickers := []string{}
	for i := 0; i < 24; i++ {
		tickers = append(tickers, fmt.Sprintf("EV%02d", i))
	}
	// Fill: no request may fail, size must never exceed the cap, and nothing is evicted by the writes themselves.
	var cached, bypass int
	for _, tk := range tickers {
		code, h, n := get(t, aggs(tk, "2025-03-03", "2025-04-30"))
		if code != 200 || n != 43 {
			t.Fatalf("%s: code=%d n=%d", tk, code, n)
		}
		switch h.Get("X-Cache") {
		case "MISS":
			cached++
		case "BYPASS":
			bypass++
		}
		if sz := metric(t, "cache_bytes"); sz > adminCap {
			t.Fatalf("cache %d bytes exceeds cap %d", sz, adminCap)
		}
	}
	if cached == 0 || bypass == 0 {
		t.Fatalf("expected the cap to be reached during fill: cached=%d bypass=%d", cached, bypass)
	}
	if ev := metric(t, "evicted_files_total") - evictedBefore; ev > 4 {
		t.Fatalf("eviction burst: %d files removed within the fill (limit 4 per minute)", ev)
	}
	sizeFull := metric(t, "cache_bytes")
	soft := int64(float64(adminCap) * 0.5)
	if sizeFull <= soft {
		t.Skipf("cache %d did not exceed the soft watermark %d; nothing to evict", sizeFull, soft)
	}

	// Slow eviction: never more than 4 files in the first minute, and it does make progress.
	start := time.Now()
	var maxInFirstMinute int64
	for time.Since(start) < 55*time.Second {
		time.Sleep(5 * time.Second)
		if ev := metric(t, "evicted_files_total") - evictedBefore; ev > maxInFirstMinute {
			maxInFirstMinute = ev
		}
	}
	if maxInFirstMinute == 0 {
		t.Fatal("background evictor removed nothing while above the soft watermark")
	}
	if maxInFirstMinute > 4 {
		t.Fatalf("rate limit broken: %d files removed in one minute (limit 4)", maxInFirstMinute)
	}
	// Eventually the size falls below the low watermark and eviction stops.
	low := int64(float64(adminCap) * 0.3)
	deadline := time.Now().Add(4 * time.Minute)
	for metric(t, "cache_bytes") > low {
		if time.Now().After(deadline) {
			t.Fatalf("size %d did not fall below low watermark %d", metric(t, "cache_bytes"), low)
		}
		time.Sleep(5 * time.Second)
	}
	time.Sleep(6 * time.Second)
	removed := metric(t, "evicted_files_total") - evictedBefore
	time.Sleep(6 * time.Second)
	if metric(t, "evicted_files_total")-evictedBefore != removed {
		t.Fatal("evictor kept removing below the low watermark")
	}

	// Refetch: series still cached cost 0 emulator calls, each evicted one costs exactly one call.
	// ZZA and ZZB were cached by the previous test and are evictable too.
	paths := []string{aggs("ZZA", "2025-03-03", "2025-04-04"), aggs("ZZB", "2025-01-02", "2025-01-31")}
	for _, tk := range tickers[:cached] {
		paths = append(paths, aggs(tk, "2025-03-03", "2025-04-30"))
	}
	before := emuStats(t)
	var misses int
	for _, p := range paths {
		if _, h, _ := get(t, p); h.Get("X-Cache") != "HIT" {
			misses++
		}
	}
	calls := emuStats(t).Total - before.Total
	if calls != misses || misses == 0 || int64(misses) > removed {
		t.Fatalf("evicted=%d, requests not served from cache=%d, emulator calls=%d", removed, misses, calls)
	}
	t.Logf("evicted %d segments; refetched %d series with %d emulator calls; the rest were hits", removed, misses, calls)
}
