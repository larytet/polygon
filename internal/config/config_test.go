package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, body string, mode os.FileMode) string {
	p := filepath.Join(t.TempDir(), "c.toml")
	os.WriteFile(p, []byte(body), mode)
	return p
}

func TestLoadOK(t *testing.T) {
	d := t.TempDir()
	p := write(t, "[polygon]\napi_key=\"abc123\"\n[cache]\ndir=\""+d+"\"\nmax_bytes=\"1GiB\"\n", 0o600)
	c, r, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if r.MaxBytes != 1<<30 || c.RateLimit.CallsPerSecond != 30 {
		t.Fatalf("%+v", r)
	}
	if strings.Contains(c.String(), "abc123") || c.Redacted().Polygon.APIKey != "***" {
		t.Fatal("key printed")
	}
	if InsecurePerms(p) {
		t.Fatal("0600 flagged")
	}
}

func TestErrors(t *testing.T) {
	d := t.TempDir()
	cases := map[string]string{
		"missing key":     "[cache]\ndir=\"" + d + "\"\n",
		"unknown key":     "[polygon]\napi_key=\"k\"\nbogus=1\n[cache]\ndir=\"" + d + "\"\n",
		"watermarks":      "[polygon]\napi_key=\"k\"\n[cache]\ndir=\"" + d + "\"\nsoft_watermark=0.5\nlow_watermark=0.9\n",
		"bad size":        "[polygon]\napi_key=\"k\"\n[cache]\ndir=\"" + d + "\"\nmax_bytes=\"lots\"\n",
		"negative rate":   "[polygon]\napi_key=\"k\"\n[cache]\ndir=\"" + d + "\"\n[rate_limit]\ncalls_per_second=-1\n",
		"placeholder key": "[polygon]\napi_key=\"REPLACE_ME\"\n[cache]\ndir=\"" + d + "\"\n",
	}
	for name, body := range cases {
		if _, _, err := Load(write(t, body, 0o600)); err == nil {
			t.Errorf("%s: expected error", name)
		} else if strings.Contains(err.Error(), "\"k\"") {
			t.Errorf("%s: error leaks", name)
		}
	}
}

func TestInsecurePerms(t *testing.T) {
	if !InsecurePerms(write(t, "x", 0o644)) {
		t.Fatal("0644 not flagged")
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"50GiB": 50 << 30, "1GB": 1e9, "10": 10, "2 MiB": 2 << 20} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("%s: %d %v", in, got, err)
		}
	}
}
