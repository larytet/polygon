// Command polygonproxy is a caching proxy for the Polygon.io REST API.
package main

import (
	"crypto/subtle"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/larytet/polygon/internal/config"
	"github.com/larytet/polygon/internal/evict"
	"github.com/larytet/polygon/internal/proxy"
	"github.com/larytet/polygon/internal/store"
	"github.com/larytet/polygon/internal/telemetry"
	"github.com/larytet/polygon/internal/ui"
	"github.com/larytet/polygon/internal/upstream"
)

const version = "0.1.0"

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: polygonproxy serve|stats|version [--config file]")
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	cfgPath := fs.String("config", "./polygonproxy.toml", "config file")
	listen := fs.String("listen", "", "override listen address")
	fs.Parse(os.Args[2:])
	if cmd == "version" {
		fmt.Println(version)
		return
	}
	cfg, res, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if config.InsecurePerms(*cfgPath) {
		log.Warn("config file is readable by group or others; expected mode 0600")
	}
	st, err := store.Open(cfg.Cache.Dir, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	switch cmd {
	case "stats":
		fmt.Printf("segments=%d bytes=%d\n", len(st.Snapshot()), st.Size())
	case "serve":
		serve(cfg, res, st, log, *listen, *cfgPath)
	default:
		fmt.Fprintln(os.Stderr, "unknown command", cmd)
		os.Exit(2)
	}
}

func serve(cfg *config.Config, res *config.Resolved, st *store.Store, log *slog.Logger, listen, cfgPath string) {
	tel := telemetry.New(cfg.Telemetry)
	tel.ObserveCache(func() (int64, int, int64) { return st.Size(), len(st.Snapshot()), res.MaxBytes })
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() { <-sig; tel.Shutdown(5 * time.Second); os.Exit(0) }()
	up := upstream.New(upstream.Options{
		BaseURL: cfg.Polygon.BaseURL, APIKey: cfg.Polygon.APIKey, RPS: cfg.RateLimit.CallsPerSecond,
		Burst: cfg.RateLimit.Burst, Concurrency: cfg.RateLimit.UpstreamConcurrency,
		MaxRetries: cfg.RateLimit.MaxRetries, WaitTimeout: res.ClientWaitTimeout, Telemetry: tel,
	})
	p := proxy.New(proxy.Options{Store: st, Upstream: up, FinalizeDelay: res.FinalizeDelay,
		ClientToken: cfg.Server.ClientToken, MaxBytes: res.MaxBytes, Log: log, Telemetry: tel})
	ev := evict.New(st, evict.Options{MaxBytes: res.MaxBytes, Soft: cfg.Cache.SoftWatermark,
		Low: cfg.Cache.LowWatermark, BytesPerMinute: res.EvictBytesPerMinute,
		FilesPerMinute: cfg.Evict.FilesPerMinute, MaxSeriesFrac: cfg.Evict.MaxSeriesEvictFraction,
		ProtectRecent: time.Duration(cfg.Evict.ProtectRecentDays) * 24 * time.Hour, Telemetry: tel})
	// Separate background worker: wakes up every evict.interval, never runs in the write path.
	go ev.Run(make(chan struct{}), res.EvictInterval)

	admin := http.NewServeMux()
	guard := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			want := "Bearer " + cfg.Server.AdminToken
			if cfg.Server.AdminToken == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(want)) != 1 {
				http.Error(w, "unauthorized", 401)
				return
			}
			h(w, r)
		}
	}
	admin.HandleFunc("/healthz", guard(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) }))
	admin.HandleFunc("/admin/config", guard(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(cfg.Redacted())
	}))
	admin.HandleFunc("/admin/stats", guard(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"segments": len(st.Snapshot()), "bytes": st.Size(),
			"upstream_calls": up.Calls(), "requests": p.M.Requests.Load(), "hits": p.M.Hits.Load()})
	}))
	admin.HandleFunc("/metrics", guard(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "requests_total %d\ncache_hits_total %d\ncache_partial_total %d\ncache_miss_total %d\nbypass_total %d\nupstream_calls_total %d\ncache_bytes %d\ncorrupt_segments_total %d\ncache_write_skipped_total %d\nevicted_files_total %d\nevicted_bytes_total %d\n",
			p.M.Requests.Load(), p.M.Hits.Load(), p.M.Partial.Load(), p.M.Miss.Load(), p.M.Bypass.Load(),
			up.Calls(), st.Size(), p.M.CorruptSegments.Load(), p.M.WriteSkipped.Load(), ev.Files.Load(), ev.Bytes.Load())
	}))
	raw, _ := os.ReadFile(cfgPath)
	console := ui.New(ui.Deps{ConfigPath: cfgPath, Cfg: cfg, Res: res, Raw: raw, Store: st, Proxy: p, Up: up, Ev: ev,
		Tel: tel, Version: version, SampleEvery: res.UISampleEvery, Started: time.Now(), Log: log,
		// exit code 3 is a failure for systemd Restart=on-failure, so the supervisor starts the process with the saved config
		Restart: func() { tel.Shutdown(2 * time.Second); os.Exit(3) }})
	console.Register(admin, guard)
	go func() { log.Error("admin server", "error", http.ListenAndServe(cfg.Server.AdminListen, admin)) }()

	addr := cfg.Server.Listen
	if listen != "" {
		addr = listen
	}
	log.Info("listening", "addr", addr)
	log.Error("server", "error", http.ListenAndServe(addr, p))
	os.Exit(1)
}
