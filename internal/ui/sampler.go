package ui

import (
	"runtime"
	"sync"
	"time"

	"github.com/larytet/polygon/internal/telemetry"
)

// Sample is one point of the console charts; rates are per second over the sampling interval.
type Sample struct {
	T          int64    `json:"t"`
	ReqRate    float64  `json:"req_rate"`
	HitRatio   *float64 `json:"hit_ratio"` // hits / (hits + partial + miss); null without traffic
	UpRate     float64  `json:"up_rate"`
	UpFailRate float64  `json:"up_fail_rate"`
	UpMs       float64  `json:"up_ms"` // mean upstream call duration
	P50Ms      float64  `json:"p50_ms"`
	P95Ms      float64  `json:"p95_ms"`
	CacheBytes int64    `json:"cache_bytes"`
	Segments   int      `json:"segments"`
	EvictBytes int64    `json:"evict_bytes"` // removed during the interval
	ErrRate    float64  `json:"err_rate"`
	HeapMiB    float64  `json:"heap_mib"`
	Goroutines int      `json:"goroutines"`
}

const keep = 360 // one hour at 10 s

type sampler struct {
	d       Deps
	mu      sync.Mutex
	samples []Sample
	prev    raw
	prevAt  time.Time
}

type raw struct {
	live                          telemetry.LiveSnapshot
	hit, partial, miss, evictedBy int64
}

func newSampler(d Deps) *sampler { return &sampler{d: d, prev: read(d), prevAt: time.Now()} }

func read(d Deps) raw {
	return raw{live: d.Tel.Live.Snapshot(), hit: d.Proxy.M.Hits.Load(), partial: d.Proxy.M.Partial.Load(),
		miss: d.Proxy.M.Miss.Load(), evictedBy: d.Ev.Bytes.Load()}
}

func (s *sampler) run() {
	t := time.NewTicker(s.d.SampleEvery)
	defer t.Stop()
	for now := range t.C {
		s.take(now)
	}
}

func (s *sampler) take(now time.Time) {
	cur := read(s.d)
	dt := now.Sub(s.prevAt).Seconds()
	if dt <= 0 {
		dt = 1
	}
	p := s.prev
	var buckets [11]int64
	for i := range buckets {
		buckets[i] = cur.live.ReqBuckets[i] - p.live.ReqBuckets[i]
	}
	var errs int64
	for k, v := range cur.live.Errors {
		errs += v - p.live.Errors[k]
	}
	smp := Sample{T: now.UnixMilli(),
		ReqRate:    float64(cur.live.Requests-p.live.Requests) / dt,
		UpRate:     float64(cur.live.UpCalls-p.live.UpCalls) / dt,
		UpFailRate: float64(cur.live.UpFailed-p.live.UpFailed) / dt,
		P50Ms:      telemetry.Quantile(buckets, 0.5) * 1000,
		P95Ms:      telemetry.Quantile(buckets, 0.95) * 1000,
		CacheBytes: s.d.Store.Size(), Segments: len(s.d.Store.Snapshot()),
		EvictBytes: cur.evictedBy - p.evictedBy, ErrRate: float64(errs) / dt, Goroutines: runtime.NumGoroutine()}
	if calls := cur.live.UpCalls - p.live.UpCalls; calls > 0 {
		smp.UpMs = float64(cur.live.UpNanos-p.live.UpNanos) / float64(calls) / 1e6
	}
	if den := (cur.hit - p.hit) + (cur.partial - p.partial) + (cur.miss - p.miss); den > 0 {
		r := float64(cur.hit-p.hit) / float64(den)
		smp.HitRatio = &r
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	smp.HeapMiB = float64(ms.HeapAlloc) / (1 << 20)
	s.mu.Lock()
	s.samples = append(s.samples, smp)
	if len(s.samples) > keep {
		s.samples = s.samples[len(s.samples)-keep:]
	}
	s.prev, s.prevAt = cur, now
	s.mu.Unlock()
}

func (s *sampler) snapshot() []Sample {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Sample(nil), s.samples...)
}
