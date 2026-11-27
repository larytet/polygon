// Package proxy implements the Polygon-compatible caching HTTP handler.
package proxy

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	_ "time/tzdata" // static binaries have no system zoneinfo

	"github.com/larytet/polygon/internal/store"
	"github.com/larytet/polygon/internal/telemetry"
	"github.com/larytet/polygon/internal/upstream"
)

var (
	tickerRe = regexp.MustCompile(`^[A-Za-z0-9.:_-]{1,24}$`)
	dateRe   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	aggRe    = regexp.MustCompile(`^/v2/aggs/ticker/([^/]+)/range/(\d+)/([a-z]+)/([^/]+)/([^/]+)$`)
	et       = mustLoc("America/New_York")
)

func mustLoc(n string) *time.Location {
	l, err := time.LoadLocation(n)
	if err != nil {
		panic(err)
	}
	return l
}

var timespans = map[string]bool{"second": true, "minute": true, "hour": true, "day": true,
	"week": true, "month": true, "quarter": true, "year": true}

type Options struct {
	Store         *store.Store
	Upstream      upstream.Upstream
	Now           func() time.Time
	FinalizeDelay time.Duration
	ClientToken   string
	ShortTTL      time.Duration // TTL of non-final data (FR-FRESH-2)
	MaxBytes      int64         // hard cap; 0 = unlimited (FR-STO-6)
	Log           *slog.Logger
	Telemetry     *telemetry.Telemetry
}

type Metrics struct {
	Requests, Hits, Partial, Miss, Bypass, CorruptSegments, WriteSkipped, UpstreamCallsSaved atomic.Int64
}

type Proxy struct {
	o Options
	M Metrics

	lockMu sync.Mutex
	locks  map[string]*sync.Mutex

	bufMu sync.Mutex
	buf   map[string]bufEntry
}

type bufEntry struct {
	bars []store.Bar
	at   time.Time
}

func New(o Options) *Proxy {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.ShortTTL == 0 {
		o.ShortTTL = 15 * time.Second
	}
	if o.Telemetry == nil {
		o.Telemetry = telemetry.Noop()
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Proxy{o: o, locks: map[string]*sync.Mutex{}, buf: map[string]bufEntry{}}
}

func (p *Proxy) seriesLock(k string) *sync.Mutex {
	p.lockMu.Lock()
	defer p.lockMu.Unlock()
	m := p.locks[k]
	if m == nil {
		m = &sync.Mutex{}
		p.locks[k] = m
	}
	return m
}

func newID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// statusWriter remembers the status code written to the client.
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (s *statusWriter) WriteHeader(c int) {
	s.code = c
	s.ResponseWriter.WriteHeader(c)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (p *Proxy) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id := newID()
	w := &statusWriter{ResponseWriter: rw}
	w.Header().Set("X-Proxy-Request-Id", id)
	p.M.Requests.Add(1)
	endpoint, status, calls := "other", "BYPASS", 0
	if strings.HasPrefix(r.URL.Path, "/v2/aggs/ticker/") {
		endpoint = "aggs"
	}
	defer func() {
		code := w.code
		if code == 0 {
			code = http.StatusOK
		}
		if code >= 400 && status != "BYPASS" {
			status = "ERROR"
		}
		p.o.Telemetry.Request(endpoint, status, code, time.Since(start))
		if code >= 400 {
			p.o.Telemetry.Error(errorType(code))
		}
		p.o.Log.Info("request", "id", id, "path", r.URL.Path, "cache", status, "upstream_calls", calls,
			"latency_ms", time.Since(start).Milliseconds())
	}()
	if r.Method != http.MethodGet {
		http.Error(w, `{"status":"ERROR","error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	if p.o.ClientToken != "" && r.Header.Get("X-Client-Token") != p.o.ClientToken {
		jsonErr(w, 401, "client token required")
		return
	}
	// FR-AUTH-2: drop any client credentials before anything else.
	q := r.URL.Query()
	q.Del("apiKey")
	r.Header.Del("Authorization")

	if m := aggRe.FindStringSubmatch(r.URL.Path); m != nil {
		status, calls = p.serveAggs(w, r, q, m)
	} else if endpoint == "aggs" {
		jsonErr(w, 400, "malformed aggregates path") // includes tickers with encoded slashes
		status = "ERROR"
	} else {
		calls = p.bypass(w, r, q)
	}
}

// errorType classifies an error status sent to the client.
func errorType(code int) string {
	switch {
	case code == 429:
		return "rate_limited"
	case code == 502 || code == 503 || code == 504:
		return "upstream_unavailable"
	case code == 400 || code == 401 || code == 405:
		return "client_error"
	default:
		return "upstream_error" // 403, 404, 5xx passed through from Polygon
	}
}

func (p *Proxy) bypass(w http.ResponseWriter, r *http.Request, q url.Values) int {
	p.M.Bypass.Add(1)
	resp, err := p.o.Upstream.Get(r.Context(), r.URL.Path, q)
	if err != nil {
		jsonErr(w, upstreamErrStatus(err), "upstream unavailable")
		return 1
	}
	w.Header().Set("X-Cache", "BYPASS")
	w.Header().Set("X-Cache-Upstream-Calls", "1")
	copyHeaders(w, resp)
	w.WriteHeader(resp.Status)
	writeBody(w, r, resp.Body)
	return 1
}

func copyHeaders(w http.ResponseWriter, resp *upstream.Response) {
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		w.Header().Set("Retry-After", ra)
	}
}

func upstreamErrStatus(err error) int {
	if err == upstream.ErrRateWait {
		return 429
	}
	return 502
}

func jsonErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	if code == 429 {
		w.Header().Set("Retry-After", "1")
	}
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"status": "ERROR", "error": msg})
}

func writeBody(w http.ResponseWriter, r *http.Request, b []byte) {
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") && len(b) > 512 {
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		gz.Write(b)
		gz.Close()
		return
	}
	w.Write(b)
}

type aggResult struct {
	V  float64 `json:"v"`
	VW float64 `json:"vw"`
	O  float64 `json:"o"`
	C  float64 `json:"c"`
	H  float64 `json:"h"`
	L  float64 `json:"l"`
	T  int64   `json:"t"`
	N  int64   `json:"n"`
}

type aggPage struct {
	Results []aggResult `json:"results"`
	NextURL string      `json:"next_url"`
	Status  string      `json:"status"`
}

func (p *Proxy) serveAggs(w http.ResponseWriter, r *http.Request, q url.Values, m []string) (string, int) {
	ticker := strings.ToUpper(m[1])
	mult, timespan, from, to := m[2], m[3], m[4], m[5]
	if !tickerRe.MatchString(m[1]) || !timespans[timespan] {
		jsonErr(w, 400, "invalid ticker or timespan")
		return "ERROR", 0
	}
	adjusted := q.Get("adjusted")
	if adjusted == "" {
		adjusted = "true"
	}
	sortDir := q.Get("sort")
	if sortDir == "" {
		sortDir = "asc"
	}
	// Millisecond-timestamp ranges and unusual parameters are forwarded untouched.
	if !dateRe.MatchString(from) || !dateRe.MatchString(to) || (adjusted != "true" && adjusted != "false") ||
		(sortDir != "asc" && sortDir != "desc") || from > to {
		return "BYPASS", p.bypass(w, r, q)
	}
	series := strings.Join([]string{"aggs", ticker, mult, timespan, adjusted}, "|")
	force := r.Header.Get("X-Cache-Refresh") == "1" || strings.Contains(r.Header.Get("Cache-Control"), "no-cache")

	lk := p.seriesLock(series)
	lk.Lock()
	bars, calls, hitBars, skipped, errResp, err := p.fill(r.Context(), series, ticker, mult, timespan, adjusted, from, to, force)
	lk.Unlock()
	if errResp != nil {
		copyHeaders(w, errResp)
		w.Header().Set("X-Cache-Upstream-Calls", strconv.Itoa(calls))
		w.WriteHeader(errResp.Status)
		w.Write(errResp.Body)
		return "ERROR", calls
	}
	if err != nil {
		jsonErr(w, upstreamErrStatus(err), "upstream unavailable")
		return "ERROR", calls
	}

	status := "HIT"
	switch {
	case skipped:
		status = "BYPASS"
		p.M.Bypass.Add(1)
	case calls > 0 && hitBars:
		status = "PARTIAL"
		p.M.Partial.Add(1)
	case calls > 0:
		status = "MISS"
		p.M.Miss.Add(1)
	default:
		p.M.Hits.Add(1)
	}
	if sortDir == "desc" {
		for i, j := 0, len(bars)-1; i < j; i, j = i+1, j-1 {
			bars[i], bars[j] = bars[j], bars[i]
		}
	}
	res := make([]aggResult, len(bars))
	for i, b := range bars {
		res[i] = aggResult{V: b.V, VW: b.VW, O: b.O, C: b.C, H: b.H, L: b.L, T: b.Ts, N: b.N}
	}
	body := map[string]any{
		"ticker": ticker, "queryCount": len(res), "resultsCount": len(res), "adjusted": adjusted == "true",
		"results": res, "status": "OK", "request_id": "proxy-" + newID(), "count": len(res),
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Cache", status)
	w.Header().Set("X-Cache-Upstream-Calls", strconv.Itoa(calls))
	b, _ := json.Marshal(body)
	writeBody(w, r, b)
	return status, calls
}

// finalTo is the last date whose session is final (FR-FRESH-1).
func (p *Proxy) finalTo() string {
	now := p.o.Now()
	d := now.In(et)
	for i := 0; i < 400; i++ {
		close := time.Date(d.Year(), d.Month(), d.Day(), 16, 0, 0, 0, et)
		if now.After(close.Add(p.o.FinalizeDelay)) {
			return d.Format("2006-01-02")
		}
		d = d.AddDate(0, 0, -1)
	}
	return "0000-01-01"
}

func etDate(ms int64) string { return time.UnixMilli(ms).In(et).Format("2006-01-02") }

// fill makes [from,to] available: reads covered data, fetches gaps. Caller holds the series lock.
func (p *Proxy) fill(ctx context.Context, series, ticker, mult, timespan, adjusted, from, to string, force bool) (
	bars []store.Bar, calls int, hitBars, skipped bool, errResp *upstream.Response, err error) {

	final := p.finalTo()
	storeTo := to
	if storeTo > final {
		storeTo = final
	}
	if force && from <= storeTo {
		p.o.Store.DropOverlapping(series, from, storeTo)
	}
	var segs []*store.Segment
	if from <= storeTo {
		segs = p.o.Store.Overlapping(series, from, storeTo)
		defer func() { p.o.Store.Release(segs) }()
	}
	for _, g := range segs { // read first so corrupt files turn into gaps (FR-REC-2)
		b, rerr := p.o.Store.Read(g)
		if rerr != nil {
			p.M.CorruptSegments.Add(1)
			p.o.Telemetry.Error("corrupt_segment")
			p.o.Log.Warn("corrupt segment dropped", "segment", g.ID)
			segs = removeSeg(segs, g)
			continue
		}
		p.o.Store.Touch(g.ID)
		bars = append(bars, b...)
		hitBars = true
	}
	var gaps []store.Interval
	if from <= storeTo {
		gaps = store.Gaps(from, storeTo, segs)
	}
	for _, gp := range gaps {
		fetched, c, er, ferr := p.fetchRange(ctx, ticker, mult, timespan, adjusted, gp.From, gp.To)
		calls += c
		if er != nil || ferr != nil {
			return nil, calls, hitBars, skipped, er, ferr
		}
		// FR-STO-6: never evict from the write path; over the hard cap the answer is served uncached.
		if p.o.MaxBytes > 0 && p.o.Store.Size()+int64(len(fetched))*64+2048 > p.o.MaxBytes {
			p.M.WriteSkipped.Add(1)
			p.o.Telemetry.Error("write_skipped")
			skipped = true
			bars = append(bars, fetched...)
			continue
		}
		if _, serr := p.o.Store.Add(series, ticker, adjusted, timespan, gp.From, gp.To, fetched); serr != nil {
			p.M.WriteSkipped.Add(1)
			p.o.Telemetry.Error("write_failed") // FR-STO-7: never fail the client because of a write error
			p.o.Log.Warn("cache write skipped", "error", serr.Error())
		}
		bars = append(bars, fetched...)
	}
	if to > final { // not-final tail: short-TTL memory buffer, never coverage
		tf := store.AddDays(final, 1)
		if tf < from {
			tf = from
		}
		key := series + "|" + tf + "|" + to
		p.bufMu.Lock()
		e, ok := p.buf[key]
		p.bufMu.Unlock()
		if ok && p.o.Now().Sub(e.at) < p.o.ShortTTL && !force {
			bars = append(bars, e.bars...)
		} else {
			fetched, c, er, ferr := p.fetchRange(ctx, ticker, mult, timespan, adjusted, tf, to)
			calls += c
			if er != nil || ferr != nil {
				return nil, calls, hitBars, skipped, er, ferr
			}
			p.bufMu.Lock()
			p.buf[key] = bufEntry{fetched, p.o.Now()}
			p.bufMu.Unlock()
			bars = append(bars, fetched...)
		}
	}
	sort.Slice(bars, func(i, j int) bool { return bars[i].Ts < bars[j].Ts })
	out := bars[:0]
	var last int64 = -1 << 62
	for _, b := range bars {
		if d := etDate(b.Ts); d < from || d > to || b.Ts == last {
			continue
		}
		last = b.Ts
		out = append(out, b)
	}
	return out, calls, hitBars, skipped, nil, nil
}

func removeSeg(s []*store.Segment, g *store.Segment) []*store.Segment {
	out := s[:0]
	for _, x := range s {
		if x.ID != g.ID {
			out = append(out, x)
		}
	}
	return out
}

// fetchRange pulls all pages of [from,to] ascending from upstream.
func (p *Proxy) fetchRange(ctx context.Context, ticker, mult, timespan, adjusted, from, to string) (
	[]store.Bar, int, *upstream.Response, error) {
	path := "/v2/aggs/ticker/" + ticker + "/range/" + mult + "/" + timespan + "/" + from + "/" + to
	q := url.Values{"adjusted": {adjusted}, "sort": {"asc"}, "limit": {"50000"}}
	var out []store.Bar
	calls := 0
	for page := 0; page < 1000; page++ {
		resp, err := p.o.Upstream.Get(ctx, path, q)
		calls++
		if err != nil {
			return nil, calls, nil, err
		}
		if resp.Status != 200 {
			return nil, calls, resp, nil
		}
		var pg aggPage
		if err := json.Unmarshal(resp.Body, &pg); err != nil {
			return nil, calls, nil, err
		}
		for _, r := range pg.Results {
			out = append(out, store.Bar{Ts: r.T, O: r.O, H: r.H, L: r.L, C: r.C, VW: r.VW, V: r.V, N: r.N})
		}
		if pg.NextURL == "" {
			return out, calls, nil, nil
		}
		u, err := url.Parse(pg.NextURL)
		if err != nil {
			return nil, calls, nil, err
		}
		path, q = u.Path, u.Query()
	}
	return out, calls, nil, nil
}
