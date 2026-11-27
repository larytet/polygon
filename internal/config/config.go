// Package config loads and validates the TOML configuration.
package config

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/larytet/polygon/internal/telemetry"
)

type Config struct {
	Polygon   Polygon          `toml:"polygon"`
	Server    Server           `toml:"server"`
	RateLimit RateLimit        `toml:"rate_limit"`
	Cache     Cache            `toml:"cache"`
	Evict     Evict            `toml:"evict"`
	Telemetry telemetry.Config `toml:"telemetry"`
	UI        UI               `toml:"ui"`
}

// UI configures the web console served on the admin listener under /ui/.
type UI struct {
	AllowEdit    bool   `toml:"allow_edit"`      // the console may save the config file
	AllowRestart bool   `toml:"allow_restart"`   // the console may stop the process so its supervisor restarts it
	SampleEvery  string `toml:"sample_interval"` // chart sampling interval (default 10s)
}

type Polygon struct {
	APIKey  string `toml:"api_key"`
	BaseURL string `toml:"base_url"`
}

type Server struct {
	Listen      string `toml:"listen"`
	AdminListen string `toml:"admin_listen"`
	AdminToken  string `toml:"admin_token"`
	ClientToken string `toml:"client_token"`
}

type RateLimit struct {
	CallsPerSecond      float64 `toml:"calls_per_second"`
	Burst               int     `toml:"burst"`
	UpstreamConcurrency int     `toml:"upstream_concurrency"`
	MaxRetries          int     `toml:"max_retries"`
	ClientWaitTimeout   string  `toml:"client_wait_timeout"`
}

type Cache struct {
	Dir           string  `toml:"dir"`
	MaxBytes      string  `toml:"max_bytes"`
	SoftWatermark float64 `toml:"soft_watermark"`
	LowWatermark  float64 `toml:"low_watermark"`
	MinFreeDisk   string  `toml:"min_free_disk"`
	FinalizeDelay string  `toml:"finalize_delay"`
}

type Evict struct {
	Interval               string   `toml:"interval"`
	BytesPerMinute         string   `toml:"bytes_per_minute"`
	FilesPerMinute         int      `toml:"files_per_minute"`
	ProtectRecentDays      int      `toml:"protect_recent_days"`
	MaxSeriesEvictFraction float64  `toml:"max_series_evict_fraction"`
	Pin                    []string `toml:"pin"`
}

// Resolved holds parsed numeric values.
type Resolved struct {
	MaxBytes, MinFreeDisk, EvictBytesPerMinute      int64
	ClientWaitTimeout, FinalizeDelay, EvictInterval time.Duration
	UISampleEvery                                   time.Duration
}

func Defaults() Config {
	return Config{
		Polygon: Polygon{BaseURL: "https://api.polygon.io"},
		Server:  Server{Listen: "127.0.0.1:8080", AdminListen: "127.0.0.1:8081"},
		RateLimit: RateLimit{CallsPerSecond: 30, Burst: 30, UpstreamConcurrency: 8,
			MaxRetries: 5, ClientWaitTimeout: "30s"},
		Cache: Cache{Dir: "/var/lib/polygonproxy", MaxBytes: "50GiB", SoftWatermark: 0.85,
			LowWatermark: 0.80, MinFreeDisk: "20GiB", FinalizeDelay: "24h"},
		Evict: Evict{Interval: "60s", BytesPerMinute: "1GiB", FilesPerMinute: 120, ProtectRecentDays: 7,
			MaxSeriesEvictFraction: 0.10, Pin: []string{"grouped/*", "reference/*"}},
		UI: UI{SampleEvery: "10s"},
	}
}

// Load reads path, applies defaults and validates. Errors never contain the key.
func Load(path string) (*Config, *Resolved, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read config: %w", err)
	}
	cfg, err := decode(raw, path)
	if err != nil {
		return nil, nil, err
	}
	r, err := cfg.validate(true)
	if err != nil {
		return nil, nil, err
	}
	return cfg, r, nil
}

func decode(raw []byte, name string) (*Config, error) {
	cfg := Defaults()
	dec := toml.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %s", name, redact(err.Error(), cfg.Polygon.APIKey))
	}
	return &cfg, nil
}

// Parse decodes and checks raw config text without touching the disk (the console validates edits with it).
func Parse(raw []byte) (*Config, *Resolved, error) {
	cfg, err := decode(raw, "config")
	if err != nil {
		return nil, nil, err
	}
	r, err := cfg.validate(false)
	if err != nil {
		return nil, nil, err
	}
	return cfg, r, nil
}

// InsecurePerms reports whether the file is accessible by group or others.
func InsecurePerms(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().Perm()&0o077 != 0
}

func (c *Config) Validate() (*Resolved, error) { return c.validate(true) }

// validate checks the values; touchDisk also creates and writes the cache directory.
func (c *Config) validate(touchDisk bool) (*Resolved, error) {
	var r Resolved
	var err error
	if strings.TrimSpace(c.Polygon.APIKey) == "" || c.Polygon.APIKey == "REPLACE_ME" {
		return nil, fmt.Errorf("config: polygon.api_key is missing or empty")
	}
	if c.Polygon.BaseURL == "" {
		return nil, fmt.Errorf("config: polygon.base_url is empty")
	}
	if c.Cache.Dir == "" {
		return nil, fmt.Errorf("config: cache.dir is empty")
	}
	if r.MaxBytes, err = ParseSize(c.Cache.MaxBytes); err != nil || r.MaxBytes <= 0 {
		return nil, fmt.Errorf("config: cache.max_bytes %q invalid", c.Cache.MaxBytes)
	}
	if r.MinFreeDisk, err = ParseSize(c.Cache.MinFreeDisk); err != nil {
		return nil, fmt.Errorf("config: cache.min_free_disk %q invalid", c.Cache.MinFreeDisk)
	}
	if r.EvictBytesPerMinute, err = ParseSize(c.Evict.BytesPerMinute); err != nil || r.EvictBytesPerMinute <= 0 {
		return nil, fmt.Errorf("config: evict.bytes_per_minute %q invalid", c.Evict.BytesPerMinute)
	}
	if !(c.Cache.LowWatermark > 0 && c.Cache.LowWatermark < c.Cache.SoftWatermark && c.Cache.SoftWatermark <= 1) {
		return nil, fmt.Errorf("config: need 0 < low_watermark < soft_watermark <= 1")
	}
	if c.RateLimit.CallsPerSecond <= 0 || c.RateLimit.Burst <= 0 || c.RateLimit.UpstreamConcurrency <= 0 || c.RateLimit.MaxRetries < 0 {
		return nil, fmt.Errorf("config: rate_limit values must be positive")
	}
	if c.Evict.FilesPerMinute <= 0 || c.Evict.ProtectRecentDays < 0 ||
		c.Evict.MaxSeriesEvictFraction <= 0 || c.Evict.MaxSeriesEvictFraction > 1 {
		return nil, fmt.Errorf("config: evict values invalid")
	}
	if r.EvictInterval, err = time.ParseDuration(c.Evict.Interval); err != nil || r.EvictInterval <= 0 {
		return nil, fmt.Errorf("config: evict.interval invalid")
	}
	if r.ClientWaitTimeout, err = time.ParseDuration(c.RateLimit.ClientWaitTimeout); err != nil {
		return nil, fmt.Errorf("config: rate_limit.client_wait_timeout invalid")
	}
	if r.FinalizeDelay, err = time.ParseDuration(c.Cache.FinalizeDelay); err != nil || r.FinalizeDelay < 0 {
		return nil, fmt.Errorf("config: cache.finalize_delay invalid")
	}
	if r.UISampleEvery, err = time.ParseDuration(c.UI.SampleEvery); err != nil || r.UISampleEvery < time.Second {
		return nil, fmt.Errorf("config: ui.sample_interval invalid (at least 1s)")
	}
	if err := c.Telemetry.Normalize(); err != nil {
		return nil, fmt.Errorf("config: %v", err)
	}
	if !touchDisk {
		return &r, nil
	}
	if err := os.MkdirAll(c.Cache.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("config: cache.dir not creatable: %v", err)
	}
	probe, err := os.CreateTemp(c.Cache.Dir, ".probe-*")
	if err != nil {
		return nil, fmt.Errorf("config: cache.dir not writable: %v", err)
	}
	probe.Close()
	os.Remove(probe.Name())
	return &r, nil
}

// Redacted returns a copy with secrets replaced by ***.
func (c Config) Redacted() Config {
	c.Polygon.APIKey = "***"
	if c.Server.AdminToken != "" {
		c.Server.AdminToken = "***"
	}
	if c.Server.ClientToken != "" {
		c.Server.ClientToken = "***"
	}
	return c
}

// String never reveals the key.
func (c Config) String() string {
	type plain Config
	return fmt.Sprintf("%+v", plain(c.Redacted()))
}

func redact(s, key string) string {
	if key == "" {
		return s
	}
	return strings.ReplaceAll(s, key, "***")
}

var sizeRe = regexp.MustCompile(`^\s*([0-9]+(?:\.[0-9]+)?)\s*([KMGT]I?B|B)?\s*$`)

// ParseSize parses "50GiB", "1GB", "123".
func ParseSize(s string) (int64, error) {
	m := sizeRe.FindStringSubmatch(strings.ToUpper(s))
	if m == nil {
		return 0, fmt.Errorf("bad size %q", s)
	}
	f, _ := strconv.ParseFloat(m[1], 64)
	mult := map[string]float64{"": 1, "B": 1, "KB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12,
		"KIB": 1 << 10, "MIB": 1 << 20, "GIB": 1 << 30, "TIB": 1 << 40}[m[2]]
	return int64(f * mult), nil
}
