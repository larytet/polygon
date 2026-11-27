// Package store keeps Parquet segments and a JSON index with per-series coverage.
package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress/zstd"
)

const SchemaVersion = "1"

// Bar is one aggregate bar (FR-STO-2).
type Bar struct {
	Ts int64   `parquet:"ts" json:"t"`
	O  float64 `parquet:"o" json:"o"`
	H  float64 `parquet:"h" json:"h"`
	L  float64 `parquet:"l" json:"l"`
	C  float64 `parquet:"c" json:"c"`
	VW float64 `parquet:"vw" json:"vw"`
	V  float64 `parquet:"v" json:"v"`
	N  int64   `parquet:"n" json:"n"`
}

// Segment is one Parquet file covering dates [From, To] (YYYY-MM-DD, inclusive).
type Segment struct {
	ID         int64     `json:"id"`
	Series     string    `json:"series"`
	From       string    `json:"from"`
	To         string    `json:"to"`
	Path       string    `json:"path"` // relative to dir
	Size       int64     `json:"size"`
	Created    time.Time `json:"created"`
	LastAccess time.Time `json:"last_access"`
	Hits       int64     `json:"hits"`
	Pinned     bool      `json:"pinned"`
}

type Store struct {
	dir string
	now func() time.Time

	mu     sync.Mutex
	segs   map[int64]*Segment
	refs   map[int64]int
	nextID int64
}

func Open(dir string, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	s := &Store{dir: dir, now: now, segs: map[int64]*Segment{}, refs: map[int64]int{}, nextID: 1}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return s, s.recover()
}

func (s *Store) indexPath() string { return filepath.Join(s.dir, "index.json") }

// recover implements FR-REC-1: drop tmp files, reconcile index and files.
func (s *Store) recover() error {
	var list []*Segment
	if b, err := os.ReadFile(s.indexPath()); err == nil {
		if json.Unmarshal(b, &list) != nil {
			list = nil // corrupt index: rebuild by dropping; orphans are removed below
		}
	}
	known := map[string]bool{}
	for _, g := range list {
		st, err := os.Stat(filepath.Join(s.dir, g.Path))
		if err != nil || st.Size() == 0 || validate(filepath.Join(s.dir, g.Path)) != nil {
			continue
		}
		g.Size = st.Size()
		s.segs[g.ID] = g
		known[g.Path] = true
		if g.ID >= s.nextID {
			s.nextID = g.ID + 1
		}
	}
	filepath.Walk(s.dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(s.dir, p)
		if strings.HasSuffix(p, ".tmp") || (strings.HasSuffix(p, ".parquet") && !known[rel]) {
			os.Remove(p)
		}
		return nil
	})
	return s.saveLocked()
}

func validate(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, _ := f.Stat()
	_, err = parquet.OpenFile(f, st.Size())
	return err
}

func (s *Store) saveLocked() error {
	list := make([]*Segment, 0, len(s.segs))
	for _, g := range s.segs {
		list = append(list, g)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	b, _ := json.Marshal(list)
	tmp := s.indexPath() + ".tmp"
	if err := writeSync(tmp, b); err != nil {
		return err
	}
	return os.Rename(tmp, s.indexPath())
}

func writeSync(path string, b []byte) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Add writes bars atomically (tmp, fsync, rename) and then records the segment.
func (s *Store) Add(series, ticker, adjusted, timespan, from, to string, bars []Bar) (*Segment, error) {
	s.mu.Lock()
	id := s.nextID
	s.nextID++
	s.mu.Unlock()

	rel := filepath.Join("bars", safe(ticker), timespan, adjusted, fmt.Sprintf("seg-%d.parquet", id))
	full := filepath.Join(s.dir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return nil, err
	}
	tmp := full + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return nil, err
	}
	w := parquet.NewGenericWriter[Bar](f, parquet.Compression(&zstd.Codec{}))
	w.SetKeyValueMetadata("schema_version", SchemaVersion)
	if _, err = w.Write(bars); err == nil {
		err = w.Close()
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return nil, err
	}
	if err := os.Rename(tmp, full); err != nil {
		os.Remove(tmp)
		return nil, err
	}
	st, _ := os.Stat(full)
	now := s.now()
	g := &Segment{ID: id, Series: series, From: from, To: to, Path: rel, Size: st.Size(), Created: now, LastAccess: now}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.segs[id] = g
	if err := s.saveLocked(); err != nil {
		delete(s.segs, id)
		os.Remove(full)
		return nil, err
	}
	return g, nil
}

func safe(t string) string { return strings.NewReplacer("/", "_", "..", "_").Replace(t) }

// Overlapping returns segments of series that touch [from,to] and takes a read reference on each.
// Caller must call Release with the same slice.
func (s *Store) Overlapping(series, from, to string) []*Segment {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*Segment
	for _, g := range s.segs {
		if g.Series == series && g.From <= to && g.To >= from {
			c := *g
			out = append(out, &c)
			s.refs[g.ID]++
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].From < out[j].From })
	return out
}

func (s *Store) Release(segs []*Segment) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range segs {
		if s.refs[g.ID] > 0 {
			s.refs[g.ID]--
		}
	}
}

// Touch records a hit.
func (s *Store) Touch(id int64) {
	s.mu.Lock()
	if g := s.segs[id]; g != nil {
		g.Hits++
		g.LastAccess = s.now()
	}
	s.mu.Unlock()
}

// Read loads bars of a segment. A corrupt file is dropped from the index.
func (s *Store) Read(g *Segment) ([]Bar, error) {
	bars, err := parquet.ReadFile[Bar](filepath.Join(s.dir, g.Path))
	if err != nil {
		s.Drop(g.ID)
		return nil, fmt.Errorf("corrupt segment %d: %w", g.ID, err)
	}
	return bars, nil
}

// Drop removes a segment from the index first, then deletes the file (FR-EVI-6).
// It refuses when the segment is referenced.
func (s *Store) Drop(id int64) bool {
	s.mu.Lock()
	g := s.segs[id]
	if g == nil {
		s.mu.Unlock()
		return false
	}
	delete(s.segs, id)
	err := s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return false
	}
	os.Remove(filepath.Join(s.dir, g.Path))
	return true
}

// TryEvict drops id unless in use or pinned.
func (s *Store) TryEvict(id int64) bool {
	s.mu.Lock()
	g := s.segs[id]
	if g == nil || g.Pinned || s.refs[id] > 0 {
		s.mu.Unlock()
		return false
	}
	s.mu.Unlock()
	return s.Drop(id)
}

// DropOverlapping removes segments of series touching [from,to] (forced refresh).
func (s *Store) DropOverlapping(series, from, to string) {
	s.mu.Lock()
	var ids []int64
	for _, g := range s.segs {
		if g.Series == series && g.From <= to && g.To >= from {
			ids = append(ids, g.ID)
		}
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.Drop(id)
	}
}

// Snapshot returns copies of all segments.
func (s *Store) Snapshot() []Segment {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Segment, 0, len(s.segs))
	for _, g := range s.segs {
		out = append(out, *g)
	}
	return out
}

// Size is the accounted size of all segments plus the index.
func (s *Store) Size() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, g := range s.segs {
		n += g.Size
	}
	if st, err := os.Stat(s.indexPath()); err == nil {
		n += st.Size()
	}
	return n
}

// Dir returns the cache root.
func (s *Store) Dir() string { return s.dir }

// Interval is an inclusive date range.
type Interval struct{ From, To string }

// Gaps returns the parts of [from,to] not covered by segs.
func Gaps(from, to string, segs []*Segment) []Interval {
	if from > to {
		return nil
	}
	sorted := append([]*Segment(nil), segs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].From < sorted[j].From })
	var out []Interval
	cur := from
	for _, g := range sorted {
		if g.To < cur {
			continue
		}
		if g.From > to {
			break
		}
		if g.From > cur {
			out = append(out, Interval{cur, AddDays(g.From, -1)})
		}
		if next := AddDays(g.To, 1); next > cur {
			cur = next
		}
		if cur > to {
			return out
		}
	}
	if cur <= to {
		out = append(out, Interval{cur, to})
	}
	return out
}

// AddDays shifts a YYYY-MM-DD date.
func AddDays(d string, n int) string {
	t, err := time.Parse("2006-01-02", d)
	if err != nil {
		return d
	}
	return t.AddDate(0, 0, n).Format("2006-01-02")
}
