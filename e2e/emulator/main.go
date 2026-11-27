// Command emulator is a tiny deterministic Polygon aggregates API used by the e2e tests.
// GET /control/stats returns call counters; every call is counted.
package main

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // static binaries have no system zoneinfo
)

var (
	ny, _   = time.LoadLocation("America/New_York")
	mu      sync.Mutex
	total   int
	badAuth int
	byTick  = map[string]int{}
)

func bar(ticker string, d time.Time) map[string]any {
	h := fnv.New32a()
	fmt.Fprintf(h, "%s%s", ticker, d.Format("2006-01-02"))
	x := float64(h.Sum32()%10000) / 100
	ts := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, ny).UnixMilli()
	return map[string]any{"t": ts, "o": x, "h": x + 1, "l": x - 1, "c": x + .5, "vw": x, "v": x * 1000, "n": int(x)}
}

func main() {
	key := os.Getenv("EMU_KEY")
	http.HandleFunc("/control/stats", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"total": total, "bad_auth": badAuth, "by_ticker": byTick})
	})
	http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	http.HandleFunc("/v2/aggs/ticker/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		mu.Lock()
		total++
		if len(parts) == 9 {
			byTick[parts[3]]++
		}
		if r.Header.Get("Authorization") != "Bearer "+key || r.URL.Query().Get("apiKey") != "" {
			badAuth++
			mu.Unlock()
			w.WriteHeader(401)
			w.Write([]byte(`{"status":"ERROR","error":"bad key"}`))
			return
		}
		mu.Unlock()
		if len(parts) != 9 {
			w.WriteHeader(404)
			return
		}
		from, _ := time.ParseInLocation("2006-01-02", parts[7], ny)
		to, _ := time.ParseInLocation("2006-01-02", parts[8], ny)
		var res []map[string]any
		for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
			if d.Weekday() != time.Saturday && d.Weekday() != time.Sunday {
				res = append(res, bar(parts[3], d))
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"status": "OK", "ticker": parts[3], "results": res})
	})
	addr := os.Getenv("EMU_ADDR")
	if addr == "" {
		addr = ":9000"
	}
	http.ListenAndServe(addr, nil)
}
