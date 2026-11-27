// Package ui serves the web console: one embedded page and a small JSON API under /ui/ on the admin listener.
//
//	GET  /ui/                    the page (no token: it asks for the admin token and sends it as a Bearer header)
//	GET  /ui/api/status          cache, counters, rate limit, top series
//	GET  /ui/api/metrics?range=  time series (5m, 15m, 1h)
//	GET  /ui/api/config          config text with secrets masked, its etag and the etag the process started with
//	POST /ui/api/config/validate {text}: parse and validate without saving
//	PUT  /ui/api/config          {text, etag}: save (needs ui.allow_edit)
//	POST /ui/api/restart         exit so the supervisor restarts the process (needs ui.allow_restart)
//
// Writes also need "X-Requested-With: polygonproxy-ui" and, when an Origin is sent, the same host as the request.
package ui

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/larytet/polygon/internal/config"
	"github.com/larytet/polygon/internal/evict"
	"github.com/larytet/polygon/internal/proxy"
	"github.com/larytet/polygon/internal/store"
	"github.com/larytet/polygon/internal/telemetry"
	"github.com/larytet/polygon/internal/upstream"
)

//go:embed index.html
var page []byte

// Deps is what the console reads from the running process.
type Deps struct {
	ConfigPath  string
	Cfg         *config.Config
	Res         *config.Resolved
	Raw         []byte // config file text at start, to tell whether it changed since
	Store       *store.Store
	Proxy       *proxy.Proxy
	Up          upstream.Upstream
	Ev          *evict.Evictor
	Tel         *telemetry.Telemetry
	Version     string
	Started     time.Time
	Restart     func() // called after the response of /restart is sent
	SampleEvery time.Duration
	Log         *slog.Logger
}

type UI struct {
	d       Deps
	sampler *sampler
}

// New starts the sampler and returns the console.
func New(d Deps) *UI {
	if d.SampleEvery <= 0 {
		d.SampleEvery = 10 * time.Second
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	u := &UI{d: d}
	u.sampler = newSampler(d)
	go u.sampler.run()
	return u
}

// Register mounts the console; guard wraps the API with the admin token check.
func (u *UI) Register(mux *http.ServeMux, guard func(http.HandlerFunc) http.HandlerFunc) {
	api := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, guard(u.csrf(h)))
	}
	mux.HandleFunc("GET /ui/{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'")
		w.Write(page)
	})
	mux.HandleFunc("GET /ui", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ui/", http.StatusMovedPermanently) })
	api("GET /ui/api/status", u.status)
	api("GET /ui/api/metrics", u.metrics)
	api("GET /ui/api/config", u.getConfig)
	api("POST /ui/api/config/validate", u.validate)
	api("PUT /ui/api/config", u.putConfig)
	api("POST /ui/api/restart", u.restart)
}

func (u *UI) csrf(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.Header.Get("X-Requested-With") != "polygonproxy-ui" {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "missing X-Requested-With header"})
				return
			}
			if o := r.Header.Get("Origin"); o != "" && !strings.HasSuffix(o, "://"+r.Host) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request refused"})
				return
			}
		}
		h(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// ----- status ----------------------------------------------------------------------------------------------------------------

type seriesRow struct {
	Series     string `json:"series"`
	Segments   int    `json:"segments"`
	Bytes      int64  `json:"bytes"`
	From       string `json:"from"`
	To         string `json:"to"`
	Hits       int64  `json:"hits"`
	LastAccess int64  `json:"last_access_ms"`
	Pinned     bool   `json:"pinned"`
}

func (u *UI) status(w http.ResponseWriter, r *http.Request) {
	d := u.d
	segs := d.Store.Snapshot()
	rows := map[string]*seriesRow{}
	byTimespan := map[string]int64{}
	for _, g := range segs {
		row := rows[g.Series]
		if row == nil {
			row = &seriesRow{Series: g.Series, From: g.From, To: g.To}
			rows[g.Series] = row
		}
		row.Segments++
		row.Bytes += g.Size
		row.Hits += g.Hits
		row.Pinned = row.Pinned || g.Pinned
		if g.From < row.From {
			row.From = g.From
		}
		if g.To > row.To {
			row.To = g.To
		}
		if ms := g.LastAccess.UnixMilli(); ms > row.LastAccess {
			row.LastAccess = ms
		}
		if parts := strings.Split(g.Series, "|"); len(parts) > 3 {
			byTimespan[parts[3]] += g.Size
		}
	}
	top := make([]seriesRow, 0, len(rows))
	for _, row := range rows {
		top = append(top, *row)
	}
	sort.Slice(top, func(i, j int) bool {
		if top[i].Bytes != top[j].Bytes {
			return top[i].Bytes > top[j].Bytes
		}
		return top[i].Series < top[j].Series
	})
	if len(top) > 25 {
		top = top[:25]
	}
	size, limit := d.Store.Size(), d.Res.MaxBytes
	m := &d.Proxy.M
	live := d.Tel.Live.Snapshot()
	var free, total int64
	var fs syscall.Statfs_t
	if syscall.Statfs(d.Store.Dir(), &fs) == nil {
		free, total = int64(fs.Bavail)*int64(fs.Bsize), int64(fs.Blocks)*int64(fs.Bsize)
	}
	host, _ := os.Hostname()
	writeJSON(w, http.StatusOK, map[string]any{
		"process": map[string]any{"version": d.Version, "host": host, "started_ms": d.Started.UnixMilli(),
			"uptime_s": int64(time.Since(d.Started).Seconds()), "base_url": d.Cfg.Polygon.BaseURL,
			"listen": d.Cfg.Server.Listen, "allow_edit": d.Cfg.UI.AllowEdit, "allow_restart": d.Cfg.UI.AllowRestart},
		"cache": map[string]any{"dir": d.Store.Dir(), "bytes": size, "limit_bytes": limit,
			"soft_bytes": int64(float64(limit) * d.Cfg.Cache.SoftWatermark), "low_bytes": int64(float64(limit) * d.Cfg.Cache.LowWatermark),
			"segments": len(segs), "series": len(rows), "by_timespan": byTimespan,
			"evicted_files": d.Ev.Files.Load(), "evicted_bytes": d.Ev.Bytes.Load(), "evict_interval_s": d.Res.EvictInterval.Seconds(),
			"disk_free": free, "disk_total": total, "min_free_disk": d.Res.MinFreeDisk},
		"counters": map[string]any{"requests": m.Requests.Load(), "hit": m.Hits.Load(), "partial": m.Partial.Load(),
			"miss": m.Miss.Load(), "bypass": m.Bypass.Load(), "corrupt_segments": m.CorruptSegments.Load(),
			"write_skipped": m.WriteSkipped.Load(), "upstream_calls": live.UpCalls, "upstream_failed": live.UpFailed,
			"retries": live.Retries, "errors": live.Errors},
		"rate_limit": map[string]any{"calls_per_second": d.Cfg.RateLimit.CallsPerSecond, "burst": d.Cfg.RateLimit.Burst,
			"concurrency": d.Cfg.RateLimit.UpstreamConcurrency, "max_retries": d.Cfg.RateLimit.MaxRetries},
		"top_series": top,
	})
}

// ----- metrics ---------------------------------------------------------------------------------------------------------------

func (u *UI) metrics(w http.ResponseWriter, r *http.Request) {
	n := 90 // 15m at 10 s
	switch r.URL.Query().Get("range") {
	case "5m":
		n = 30
	case "1h":
		n = 360
	}
	samples := u.sampler.snapshot()
	step := u.d.SampleEvery.Seconds()
	// the window is expressed in time, so it scales with the sampling interval
	n = int(float64(n) * 10 / step)
	if n < 2 {
		n = 2
	}
	if len(samples) > n {
		samples = samples[len(samples)-n:]
	}
	writeJSON(w, http.StatusOK, map[string]any{"step_s": step, "samples": samples})
}

// ----- config ----------------------------------------------------------------------------------------------------------------

func etagOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:8])
}

var secretKeys = []string{"api_key", "admin_token", "client_token"}

func secretRe(key string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^(\s*` + key + `\s*=\s*)"([^"\n]*)"`)
}

// maskSecrets replaces the value of each non-empty secret with ***.
func maskSecrets(text string) string {
	for _, k := range secretKeys {
		text = secretRe(k).ReplaceAllStringFunc(text, func(m string) string {
			sub := secretRe(k).FindStringSubmatch(m)
			if sub[2] == "" {
				return m
			}
			return sub[1] + `"***"`
		})
	}
	return text
}

// unmaskSecrets puts the stored secret back wherever the edited text still says ***.
func unmaskSecrets(edited, current string) string {
	for _, k := range secretKeys {
		re := secretRe(k)
		cur := re.FindStringSubmatch(current)
		edited = re.ReplaceAllStringFunc(edited, func(m string) string {
			sub := re.FindStringSubmatch(m)
			if sub[2] != "***" || cur == nil {
				return m
			}
			return sub[1] + `"` + cur[2] + `"`
		})
	}
	return edited
}

func (u *UI) configBody() (map[string]any, int, error) {
	if u.d.ConfigPath == "" {
		return nil, http.StatusNotFound, fmt.Errorf("the process was not started from a config file")
	}
	b, err := os.ReadFile(u.d.ConfigPath)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	return map[string]any{"path": u.d.ConfigPath, "text": maskSecrets(string(b)), "etag": etagOf(b),
		"applied_etag": etagOf(u.d.Raw), "allow_edit": u.d.Cfg.UI.AllowEdit, "allow_restart": u.d.Cfg.UI.AllowRestart}, http.StatusOK, nil
}

func (u *UI) getConfig(w http.ResponseWriter, r *http.Request) {
	body, status, err := u.configBody()
	if err != nil {
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, body)
}

type configRequest struct {
	Text string `json:"text"`
	ETag string `json:"etag"`
}

func readRequest(w http.ResponseWriter, r *http.Request) (configRequest, bool) {
	var req configRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20+1)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body: " + err.Error()})
		return req, false
	}
	if len(req.Text) > 1<<20 {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "config is limited to 1 MiB"})
		return req, false
	}
	return req, true
}

// current returns the file text, or "" when it cannot be read.
func (u *UI) current() string {
	b, _ := os.ReadFile(u.d.ConfigPath)
	return string(b)
}

func (u *UI) validate(w http.ResponseWriter, r *http.Request) {
	req, ok := readRequest(w, r)
	if !ok {
		return
	}
	if _, _, err := config.Parse([]byte(unmaskSecrets(req.Text, u.current()))); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (u *UI) putConfig(w http.ResponseWriter, r *http.Request) {
	if !u.d.Cfg.UI.AllowEdit {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "editing is disabled: set ui.allow_edit = true in the config file and restart"})
		return
	}
	req, ok := readRequest(w, r)
	if !ok {
		return
	}
	cur, err := os.ReadFile(u.d.ConfigPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	text := unmaskSecrets(req.Text, string(cur))
	if _, _, err := config.Parse([]byte(text)); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.ETag != etagOf(cur) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the config file changed on disk since the page loaded it: reload to see the new version"})
		return
	}
	if err := writeFile(u.d.ConfigPath, []byte(text)); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot write the config file: " + err.Error()})
		return
	}
	u.d.Log.Info("config saved from the console", "bytes", len(text))
	body, status, err := u.configBody()
	if err != nil {
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// writeFile replaces the file atomically and keeps its mode (the file holds the API key: 0600).
func writeFile(path string, data []byte) error {
	mode := os.FileMode(0o600)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.toml")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(name, mode)
	}
	if werr == nil {
		werr = os.Rename(name, path)
	}
	if werr != nil {
		os.Remove(name)
		// a single file bind-mounted into a container cannot be renamed over: rewrite it in place
		if os.WriteFile(path, data, mode) == nil {
			return nil
		}
	}
	return werr
}

func (u *UI) restart(w http.ResponseWriter, r *http.Request) {
	if !u.d.Cfg.UI.AllowRestart || u.d.Restart == nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "restart is disabled: set ui.allow_restart = true, or restart the service yourself"})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "stopping"})
	u.d.Log.Info("restart requested from the console")
	go func() { time.Sleep(300 * time.Millisecond); u.d.Restart() }()
}
