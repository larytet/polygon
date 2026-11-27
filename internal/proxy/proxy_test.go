package proxy_test

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/larytet/polygon/internal/evict"
	"github.com/larytet/polygon/internal/proxy"
	"github.com/larytet/polygon/internal/store"
	"github.com/larytet/polygon/internal/upstream"
)

const testKey = "SECRET-KEY-123"

var ny, _ = time.LoadLocation("America/New_York")

// mock Polygon: weekday daily bars derived from a hash; pages of 3 bars to exercise next_url.
type mock struct {
	srv   *httptest.Server
	calls atomic.Int64
	mu    sync.Mutex
	paths []string
	empty bool
	fail  int // number of initial 429 answers
}

func bar(ticker string, d time.Time) map[string]any {
	h := fnv.New32a()
	fmt.Fprintf(h, "%s%s", ticker, d.Format("2006-01-02"))
	x := float64(h.Sum32()%10000) / 100
	ts := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, ny).UnixMilli()
	return map[string]any{"t": ts, "o": x, "h": x + 1, "l": x - 1, "c": x + .5, "vw": x, "v": x * 1000, "n": int(x)}
}

func newMock(t *testing.T) *mock {
	m := &mock{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.calls.Add(1)
		m.mu.Lock()
		m.paths = append(m.paths, r.URL.String())
		fail := m.fail
		if m.fail > 0 {
			m.fail--
		}
		m.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+testKey || r.URL.Query().Get("apiKey") != "" {
			w.WriteHeader(401)
			io.WriteString(w, `{"status":"ERROR"}`)
			return
		}
		if fail > 0 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			return
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) != 9 || parts[1] != "aggs" {
			io.WriteString(w, `{"status":"OK","other":true}`)
			return
		}
		ticker := parts[3]
		from, _ := time.ParseInLocation("2006-01-02", parts[7], ny)
		to, _ := time.ParseInLocation("2006-01-02", parts[8], ny)
		skip := 0
		fmt.Sscan(r.URL.Query().Get("skip"), &skip)
		var all []map[string]any
		if !m.empty {
			for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
				if d.Weekday() != time.Saturday && d.Weekday() != time.Sunday {
					all = append(all, bar(ticker, d))
				}
			}
		}
		page := all[min(skip, len(all)):min(skip+3, len(all))]
		resp := map[string]any{"status": "OK", "results": page, "ticker": ticker}
		if skip+3 < len(all) {
			resp["next_url"] = fmt.Sprintf("%s%s?skip=%d&adjusted=%s", m.srv.URL, r.URL.Path, skip+3, r.URL.Query().Get("adjusted"))
		}
		json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

type env struct {
	m    *mock
	st   *store.Store
	p    *proxy.Proxy
	up   *upstream.Client
	ts   *httptest.Server
	dir  string
	now  time.Time
	logb *strings.Builder
}

func newEnv(t *testing.T) *env {
	e := &env{m: newMock(t), dir: t.TempDir(), logb: &strings.Builder{}}
	e.now = time.Date(2026, 11, 27, 12, 0, 0, 0, ny)
	e.boot(t)
	return e
}

func (e *env) boot(t *testing.T) {
	var err error
	e.st, err = store.Open(e.dir, func() time.Time { return e.now })
	if err != nil {
		t.Fatal(err)
	}
	e.up = upstream.New(upstream.Options{BaseURL: e.m.srv.URL, APIKey: testKey, RPS: 1000, Burst: 1000,
		Concurrency: 8, MaxRetries: 3, WaitTimeout: 5 * time.Second, BackoffBase: time.Millisecond})
	e.p = proxy.New(proxy.Options{Store: e.st, Upstream: e.up, Now: func() time.Time { return e.now },
		FinalizeDelay: 24 * time.Hour})
	if e.ts != nil {
		e.ts.Close()
	}
	e.ts = httptest.NewServer(e.p)
	t.Cleanup(e.ts.Close)
}

type aggResp struct {
	Ticker  string           `json:"ticker"`
	Count   int              `json:"resultsCount"`
	Results []map[string]any `json:"results"`
	Status  string           `json:"status"`
}

func (e *env) get(t *testing.T, path string, hdr ...string) (aggResp, http.Header, int) {
	req, _ := http.NewRequest("GET", e.ts.URL+path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var a aggResp
	b, _ := io.ReadAll(resp.Body)
	json.Unmarshal(b, &a)
	return a, resp.Header, resp.StatusCode
}

func (e *env) callsHdr(h http.Header) string { return h.Get("X-Cache-Upstream-Calls") }

const aapl = "/v2/aggs/ticker/AAPL/range/1/day/"

func TestMissThenHit(t *testing.T) {
	e := newEnv(t)
	a, h, code := e.get(t, aapl+"2026-10-01/2026-10-31")
	if code != 200 || h.Get("X-Cache") != "MISS" || a.Count != 22 {
		t.Fatalf("miss: code=%d cache=%s count=%d", code, h.Get("X-Cache"), a.Count)
	}
	before := e.m.calls.Load()
	b, h, _ := e.get(t, aapl+"2026-10-01/2026-10-31")
	if h.Get("X-Cache") != "HIT" || e.m.calls.Load() != before || e.callsHdr(h) != "0" {
		t.Fatalf("expected HIT with 0 calls, got %s", h.Get("X-Cache"))
	}
	ja, _ := json.Marshal(a.Results)
	jb, _ := json.Marshal(b.Results)
	if string(ja) != string(jb) {
		t.Fatal("hit answer differs from miss answer")
	}
}

func TestExtendRangeFetchesOnlyMissing(t *testing.T) {
	e := newEnv(t)
	e.get(t, aapl+"2026-10-01/2026-10-31")
	e.m.mu.Lock()
	e.m.paths = nil
	e.m.mu.Unlock()
	a, h, _ := e.get(t, aapl+"2026-10-01/2026-11-07")
	if h.Get("X-Cache") != "PARTIAL" {
		t.Fatalf("want PARTIAL got %s", h.Get("X-Cache"))
	}
	for _, p := range e.m.paths {
		if !strings.Contains(p, "2026-11-01/2026-11-07") {
			t.Fatalf("fetched more than the missing week: %s", p)
		}
	}
	if a.Count != 22+5 {
		t.Fatalf("count=%d", a.Count)
	}
}

func TestGapInTheMiddle(t *testing.T) {
	e := newEnv(t)
	e.get(t, aapl+"2026-10-01/2026-10-10")
	e.get(t, aapl+"2026-10-20/2026-10-31")
	e.m.mu.Lock()
	e.m.paths = nil
	e.m.mu.Unlock()
	a, _, _ := e.get(t, aapl+"2026-10-01/2026-10-31")
	if len(e.m.paths) == 0 || !strings.Contains(e.m.paths[0], "2026-10-11/2026-10-19") {
		t.Fatalf("paths=%v", e.m.paths)
	}
	if a.Count != 22 {
		t.Fatalf("count=%d", a.Count)
	}
}

func TestSortDescAndAdjustedSeparate(t *testing.T) {
	e := newEnv(t)
	a, _, _ := e.get(t, aapl+"2026-10-05/2026-10-09?sort=desc")
	if a.Results[0]["t"].(float64) < a.Results[4]["t"].(float64) {
		t.Fatal("not descending")
	}
	_, h, _ := e.get(t, aapl+"2026-10-05/2026-10-09?adjusted=false")
	if h.Get("X-Cache") != "MISS" {
		t.Fatal("adjusted=false must be a separate series")
	}
	_, h, _ = e.get(t, "/v2/aggs/ticker/aapl/range/1/day/2026-10-05/2026-10-09?adjusted=true")
	if h.Get("X-Cache") != "HIT" {
		t.Fatalf("ticker case/default adjusted must normalise: %s", h.Get("X-Cache"))
	}
}

func TestCoveredEmptyNotRefetched(t *testing.T) {
	e := newEnv(t)
	e.m.empty = true
	e.get(t, aapl+"2026-09-01/2026-09-30")
	n := e.m.calls.Load()
	a, h, _ := e.get(t, aapl+"2026-09-01/2026-09-30")
	if e.m.calls.Load() != n || h.Get("X-Cache") != "HIT" || a.Count != 0 {
		t.Fatal("empty range should be cached as covered-empty")
	}
}

func TestWeekendInsideRangeIsCovered(t *testing.T) {
	e := newEnv(t)
	e.get(t, aapl+"2026-10-02/2026-10-12") // spans a weekend
	n := e.m.calls.Load()
	e.get(t, aapl+"2026-10-03/2026-10-04") // pure weekend
	if e.m.calls.Load() != n {
		t.Fatal("weekend request should not call upstream")
	}
}

func TestNonFinalDataNeverCovers(t *testing.T) {
	e := newEnv(t) // now = Fri 2026-11-27 12:00 ET; final through 2026-11-25 (+24h after 16:00 close)... 11-26 close+24h is after now
	_, h, _ := e.get(t, aapl+"2026-11-20/2026-11-27")
	if h.Get("X-Cache") != "MISS" {
		t.Fatal(h.Get("X-Cache"))
	}
	for _, s := range e.st.Snapshot() {
		if s.To > "2026-11-25" {
			t.Fatalf("non final date stored: %+v", s)
		}
	}
	// repeat inside TTL: tail comes from the memory buffer, no new call.
	n := e.m.calls.Load()
	_, h, _ = e.get(t, aapl+"2026-11-20/2026-11-27")
	if e.m.calls.Load() != n || h.Get("X-Cache") != "HIT" {
		t.Fatalf("tail within TTL should be buffered, cache=%s", h.Get("X-Cache"))
	}
	// after TTL the tail is refetched, final part is not.
	e.now = e.now.Add(time.Minute)
	_, h, _ = e.get(t, aapl+"2026-11-20/2026-11-27")
	if h.Get("X-Cache-Upstream-Calls") != "1" {
		t.Fatalf("expected exactly the tail refetch, got %s", h.Get("X-Cache-Upstream-Calls"))
	}
}

func TestHundredConcurrentOneFetch(t *testing.T) {
	e := newEnv(t)
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.get(t, aapl+"2025-01-01/2025-01-02") // 2 weekdays => 1 page => 1 call
		}()
	}
	wg.Wait()
	if n := e.m.calls.Load(); n != 1 {
		t.Fatalf("expected 1 upstream call, got %d", n)
	}
}

func TestClientKeyStrippedAndNeverLeaks(t *testing.T) {
	e := newEnv(t)
	e.get(t, aapl+"2026-10-01/2026-10-05?apiKey=CLIENTKEY", "Authorization", "Bearer CLIENTKEY")
	for _, p := range e.m.paths {
		if strings.Contains(p, "CLIENTKEY") || strings.Contains(p, testKey) {
			t.Fatalf("key leaked in upstream url: %s", p)
		}
	}
	// key must not appear in any cache file
	filepath.Walk(e.dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			b, _ := os.ReadFile(p)
			if strings.Contains(string(b), testKey) || strings.Contains(string(b), "CLIENTKEY") {
				t.Fatalf("key found in %s", p)
			}
		}
		return nil
	})
	// same key with and without apiKey maps to one cache entry
	_, h, _ := e.get(t, aapl+"2026-10-01/2026-10-05")
	if h.Get("X-Cache") != "HIT" {
		t.Fatal("apiKey must not be part of the cache key")
	}
}

func TestValidationAndBypass(t *testing.T) {
	e := newEnv(t)
	_, _, code := e.get(t, "/v2/aggs/ticker/AA%2F..%2FPL/range/1/day/2026-10-01/2026-10-05")
	if code != 400 {
		t.Fatalf("bad ticker code %d", code)
	}
	n := e.m.calls.Load()
	_, h, _ := e.get(t, "/v3/reference/tickers?limit=1")
	if h.Get("X-Cache") != "BYPASS" || e.m.calls.Load() != n+1 {
		t.Fatal("unknown endpoint must bypass")
	}
}

func TestPaginationFollowed(t *testing.T) {
	e := newEnv(t)
	a, h, _ := e.get(t, aapl+"2026-10-01/2026-10-31") // 22 bars, 3 per page = 8 calls
	if e.callsHdr(h) != "8" || a.Count != 22 {
		t.Fatalf("calls=%s count=%d", e.callsHdr(h), a.Count)
	}
}

func TestUpstream429Retried(t *testing.T) {
	e := newEnv(t)
	e.m.fail = 2
	a, _, code := e.get(t, aapl+"2026-10-05/2026-10-07")
	if code != 200 || a.Count != 3 {
		t.Fatalf("code=%d count=%d", code, a.Count)
	}
}

func TestUpstreamErrorPassedAndNotCached(t *testing.T) {
	e := newEnv(t)
	e.m.fail = 100
	_, _, code := e.get(t, aapl+"2026-10-05/2026-10-07")
	if code != 429 {
		t.Fatalf("code=%d", code)
	}
	if len(e.st.Snapshot()) != 0 {
		t.Fatal("error response was cached")
	}
}

func TestRestartKeepsCoverageAndRecoversFromJunk(t *testing.T) {
	e := newEnv(t)
	e.get(t, aapl+"2026-10-01/2026-10-31")
	os.WriteFile(filepath.Join(e.dir, "bars", "AAPL", "day", "true", "seg-999.parquet.tmp"), []byte("partial"), 0o644)
	os.WriteFile(filepath.Join(e.dir, "bars", "AAPL", "day", "true", "seg-998.parquet"), []byte("orphan"), 0o644)
	e.boot(t)
	n := e.m.calls.Load()
	_, h, _ := e.get(t, aapl+"2026-10-01/2026-10-31")
	if h.Get("X-Cache") != "HIT" || e.m.calls.Load() != n {
		t.Fatal("coverage lost after restart")
	}
	left, _ := filepath.Glob(filepath.Join(e.dir, "bars", "AAPL", "day", "true", "*"))
	if len(left) != 1 {
		t.Fatalf("junk not cleaned: %v", left)
	}
}

func TestCorruptSegmentFallsBackToUpstream(t *testing.T) {
	e := newEnv(t)
	e.get(t, aapl+"2026-10-01/2026-10-31")
	seg := e.st.Snapshot()[0]
	os.WriteFile(filepath.Join(e.dir, seg.Path), []byte("garbage garbage garbage"), 0o644)
	a, h, code := e.get(t, aapl+"2026-10-01/2026-10-31")
	if code != 200 || a.Count != 22 || h.Get("X-Cache") == "HIT" {
		t.Fatalf("code=%d count=%d cache=%s", code, a.Count, h.Get("X-Cache"))
	}
	if e.p.M.CorruptSegments.Load() != 1 {
		t.Fatal("corrupt counter")
	}
}

func TestForcedRefresh(t *testing.T) {
	e := newEnv(t)
	e.get(t, aapl+"2026-10-05/2026-10-09")
	_, h, _ := e.get(t, aapl+"2026-10-05/2026-10-09", "X-Cache-Refresh", "1")
	if h.Get("X-Cache") != "MISS" {
		t.Fatalf("got %s", h.Get("X-Cache"))
	}
}

func TestClientToken(t *testing.T) {
	e := newEnv(t)
	e.p = proxy.New(proxy.Options{Store: e.st, Upstream: e.up, Now: func() time.Time { return e.now }, ClientToken: "tok"})
	e.ts.Config.Handler = e.p
	if _, _, c := e.get(t, aapl+"2026-10-05/2026-10-09"); c != 401 {
		t.Fatalf("code %d", c)
	}
	if _, _, c := e.get(t, aapl+"2026-10-05/2026-10-09", "X-Client-Token", "tok"); c != 200 {
		t.Fatalf("code %d", c)
	}
}

func TestEvictionRateAndCoverage(t *testing.T) {
	e := newEnv(t)
	for _, tk := range []string{"A", "B", "C", "D", "E", "F"} {
		e.get(t, "/v2/aggs/ticker/"+tk+"/range/1/day/2026-01-05/2026-01-30")
	}
	size := e.st.Size()
	now := e.now.Add(30 * 24 * time.Hour)
	ev := evict.New(e.st, evict.Options{MaxBytes: size, Soft: 0.5, Low: 0.3, BytesPerMinute: 1 << 30,
		FilesPerMinute: 2, ProtectRecent: 7 * 24 * time.Hour, MaxSeriesFrac: 1, Now: func() time.Time { return now }})
	removed := 0
	for i := 0; i < 20; i++ {
		if ev.Step() {
			removed++
		}
	}
	if removed != 2 { // files_per_minute=2 inside one clock minute
		t.Fatalf("rate limit broken: removed %d in one minute", removed)
	}
	now = now.Add(61 * time.Second)
	if !ev.Step() {
		t.Fatal("should evict again after the window")
	}
	// evicted range refetched only for that series
	n := e.m.calls.Load()
	for _, tk := range []string{"A", "B", "C", "D", "E", "F"} {
		e.get(t, "/v2/aggs/ticker/"+tk+"/range/1/day/2026-01-05/2026-01-30")
	}
	if got := e.m.calls.Load() - n; got < 1 || got > 8*3 {
		t.Fatalf("expected refetch of evicted series only, calls=%d", got)
	}
}

func TestEvictionProtectsRecentAndInUse(t *testing.T) {
	e := newEnv(t)
	e.get(t, aapl+"2026-10-05/2026-10-09")
	ev := evict.New(e.st, evict.Options{MaxBytes: 1, Soft: 0.5, Low: 0.1, BytesPerMinute: 1 << 30,
		FilesPerMinute: 100, ProtectRecent: 7 * 24 * time.Hour, MaxSeriesFrac: 1, Now: func() time.Time { return e.now }})
	// size > hard cap here, so recent data may go, but a referenced segment must not.
	held := e.st.Overlapping("aggs|AAPL|1|day|true", "2026-10-05", "2026-10-09")
	if ev.Step() {
		t.Fatal("segment in use was evicted")
	}
	e.st.Release(held)
	if !ev.Step() {
		t.Fatal("hard cap should allow eviction of recent data")
	}
}
