// Package evict removes old segments slowly when the cache is above its watermark.
package evict

import (
	"sort"
	"sync/atomic"
	"time"

	"github.com/larytet/polygon/internal/store"
	"github.com/larytet/polygon/internal/telemetry"
)

type Options struct {
	MaxBytes       int64
	Soft, Low      float64
	BytesPerMinute int64
	FilesPerMinute int
	ProtectRecent  time.Duration
	MaxSeriesFrac  float64
	Now            func() time.Time
	Telemetry      *telemetry.Telemetry
}

type Evictor struct {
	o  Options
	st *store.Store

	evicting     bool
	events       []event // removals within the last minute, for rate limiting
	seriesHist   []seriesEv
	Files, Bytes atomic.Int64 // totals, read by metrics
}

type event struct {
	at    time.Time
	bytes int64
}

func New(st *store.Store, o Options) *Evictor {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Telemetry == nil {
		o.Telemetry = telemetry.Noop()
	}
	return &Evictor{o: o, st: st}
}

func score(g store.Segment, now time.Time) float64 {
	age := now.Sub(g.LastAccess).Hours() + 1
	return age * float64(g.Size) / float64(g.Hits+1)
}

// Step removes at most one segment, respecting watermarks, rate limits and fairness.
// It returns true when a segment was removed.
func (e *Evictor) Step() bool {
	now := e.o.Now()
	size := e.st.Size()
	soft, low := int64(float64(e.o.MaxBytes)*e.o.Soft), int64(float64(e.o.MaxBytes)*e.o.Low)
	if size > soft {
		e.evicting = true
	}
	if size <= low {
		e.evicting = false
	}
	if !e.evicting {
		return false
	}
	// rate limit over a sliding minute
	cut := now.Add(-time.Minute)
	i := 0
	for i < len(e.events) && e.events[i].at.Before(cut) {
		i++
	}
	e.events = e.events[i:]
	var b int64
	for _, ev := range e.events {
		b += ev.bytes
	}
	if len(e.events) >= e.o.FilesPerMinute || b >= e.o.BytesPerMinute {
		return false
	}
	segs := e.st.Snapshot()
	perSeries := map[string]int{}
	for _, g := range segs {
		perSeries[g.Series]++
	}
	sort.Slice(segs, func(i, j int) bool { return score(segs[i], now) > score(segs[j], now) })
	hard := size > e.o.MaxBytes
	for _, g := range segs {
		if g.Pinned {
			continue
		}
		if !hard && now.Sub(g.LastAccess) < e.o.ProtectRecent {
			continue
		}
		// FR-EVI-7: never thin one series by more than the fraction per cycle (at least one segment).
		if float64(e.seriesRemoved(g.Series, now)+1) > float64(perSeries[g.Series])*e.o.MaxSeriesFrac+1 {
			continue
		}
		if b+g.Size > e.o.BytesPerMinute && len(e.events) > 0 {
			continue
		}
		if e.st.TryEvict(g.ID) {
			e.events = append(e.events, event{now, g.Size})
			e.seriesHist = append(e.seriesHist, seriesEv{g.Series, now})
			e.o.Telemetry.Evicted(1, g.Size)
			e.Files.Add(1)
			e.Bytes.Add(g.Size)
			return true
		}
	}
	return false
}

type seriesEv struct {
	series string
	at     time.Time
}

func (e *Evictor) seriesRemoved(series string, now time.Time) int {
	n := 0
	kept := e.seriesHist[:0]
	for _, h := range e.seriesHist {
		if now.Sub(h.at) < time.Minute {
			kept = append(kept, h)
			if h.series == series {
				n++
			}
		}
	}
	e.seriesHist = kept
	return n
}

// Pass runs one wake-up: evicts segment by segment (short pause between removals)
// until the watermark logic, rate limits or fairness stop it.
func (e *Evictor) Pass(pause time.Duration) int {
	n := 0
	for e.Step() {
		n++
		if pause > 0 {
			time.Sleep(pause)
		}
	}
	return n
}

// Run wakes up every interval (about a minute) until stop is closed.
// Writes never call into the evictor; this loop is the only caller.
func (e *Evictor) Run(stop <-chan struct{}, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			e.Pass(50 * time.Millisecond)
		}
	}
}
