package ui

import (
	"strings"
	"testing"

	"github.com/larytet/polygon/internal/telemetry"
)

const sample = `[polygon]
api_key = "sekret-key"   # keep
base_url = "https://api.polygon.io"
[server]
admin_token = "tok"
client_token = ""
`

func TestMaskHidesSecretsAndKeepsEmpty(t *testing.T) {
	m := maskSecrets(sample)
	for _, leak := range []string{"sekret-key", `"tok"`} {
		if strings.Contains(m, leak) {
			t.Fatalf("masked text leaks %q:\n%s", leak, m)
		}
	}
	if !strings.Contains(m, `api_key = "***"   # keep`) || !strings.Contains(m, `client_token = ""`) {
		t.Fatalf("mask changed more than the secrets:\n%s", m)
	}
}

func TestUnmaskRestoresUntouchedAndKeepsNewSecrets(t *testing.T) {
	edited := strings.Replace(maskSecrets(sample), `admin_token = "***"`, `admin_token = "new-token"`, 1)
	got := unmaskSecrets(edited, sample)
	if !strings.Contains(got, `api_key = "sekret-key"`) || !strings.Contains(got, `admin_token = "new-token"`) {
		t.Fatalf("unmask wrong:\n%s", got)
	}
	if maskSecrets(sample) == sample || unmaskSecrets(maskSecrets(sample), sample) != sample {
		t.Fatal("mask then unmask must round-trip")
	}
}

func TestQuantile(t *testing.T) {
	var b [11]int64
	b[1], b[4] = 90, 10 // 90 requests <= 5ms, 10 <= 100ms
	if got := telemetry.Quantile(b, 0.5); got != 0.005 {
		t.Fatalf("p50 = %v", got)
	}
	if got := telemetry.Quantile(b, 0.95); got != 0.1 {
		t.Fatalf("p95 = %v", got)
	}
	if telemetry.Quantile([11]int64{}, 0.5) != 0 {
		t.Fatal("empty histogram must give 0")
	}
}
