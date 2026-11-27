package telemetry

import (
	"sync"
	"sync/atomic"
	"time"
)

// LatencyBounds are the upper bounds in seconds of the request latency buckets; one more bucket holds the rest.
var LatencyBounds = []float64{0.001, 0.005, 0.02, 0.05, 0.1, 0.5, 1, 5, 30, 120}

// Live keeps cheap always-on counters (also when OTLP export is off) for the web console.
type Live struct {
	Requests, ReqNanos         atomic.Int64
	ReqBuckets                 [11]atomic.Int64
	UpCalls, UpNanos, UpFailed atomic.Int64
	Retries                    atomic.Int64

	mu     sync.Mutex
	errors map[string]int64
}

// LiveSnapshot is a point-in-time copy of Live.
type LiveSnapshot struct {
	Requests, ReqNanos, UpCalls, UpNanos, UpFailed, Retries int64
	ReqBuckets                                              [11]int64
	Errors                                                  map[string]int64
}

func (l *Live) request(d time.Duration) {
	l.Requests.Add(1)
	l.ReqNanos.Add(int64(d))
	i := 0
	for i < len(LatencyBounds) && d.Seconds() > LatencyBounds[i] {
		i++
	}
	l.ReqBuckets[i].Add(1)
}

func (l *Live) upstream(status int, d time.Duration) {
	l.UpCalls.Add(1)
	l.UpNanos.Add(int64(d))
	if status < 200 || status >= 300 {
		l.UpFailed.Add(1)
	}
}

func (l *Live) error(kind string) {
	l.mu.Lock()
	if l.errors == nil {
		l.errors = map[string]int64{}
	}
	l.errors[kind]++
	l.mu.Unlock()
}

// Snapshot copies the counters.
func (l *Live) Snapshot() LiveSnapshot {
	s := LiveSnapshot{Requests: l.Requests.Load(), ReqNanos: l.ReqNanos.Load(), UpCalls: l.UpCalls.Load(),
		UpNanos: l.UpNanos.Load(), UpFailed: l.UpFailed.Load(), Retries: l.Retries.Load(), Errors: map[string]int64{}}
	for i := range s.ReqBuckets {
		s.ReqBuckets[i] = l.ReqBuckets[i].Load()
	}
	l.mu.Lock()
	for k, v := range l.errors {
		s.Errors[k] = v
	}
	l.mu.Unlock()
	return s
}

// Quantile estimates a latency quantile in seconds from bucket counts (the upper bound of the bucket holding it).
func Quantile(b [11]int64, q float64) float64 {
	var total int64
	for _, n := range b {
		total += n
	}
	if total == 0 {
		return 0
	}
	target := q * float64(total)
	var run int64
	for i, n := range b {
		run += n
		if float64(run) >= target {
			if i < len(LatencyBounds) {
				return LatencyBounds[i]
			}
			return LatencyBounds[len(LatencyBounds)-1]
		}
	}
	return 0
}
