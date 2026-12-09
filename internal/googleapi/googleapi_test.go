package googleapi

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ervinpopescu/herdr-plugin-quota/internal/config"
)

func TestCollectSkipsWhenAutoAndNoKey(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	dir := t.TempDir()
	cfg := config.PiGoogleAPIConfig{Enabled: "auto", DailyUSDCap: 50, DailyRPD: 10000}
	pq, ok := Collect(cfg, Options{
		SessionDir: dir,
		AuthPath:   filepath.Join(dir, "missing-auth.json"),
		Now:        time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC),
	})
	if ok || pq != nil {
		t.Fatalf("expected skip when no key exists, got ok=%v pq=%+v", ok, pq)
	}
}

func TestCollectSpendAndEnvOverridesAndRecent429(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("GOOGLE_DAILY_USD", "20")
	t.Setenv("GOOGLE_RPD", "100")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	sessFile := filepath.Join(dir, "s1.jsonl")

	// 1 message from yesterday (ignored), 2 messages today totaling $5 (25% used -> 75% remaining).
	yesterdayMs := now.Add(-25 * time.Hour).UnixMilli()
	todayMs1 := now.Add(-30 * time.Minute).UnixMilli()
	todayMs2 := now.Add(-5 * time.Minute).UnixMilli()

	lines := fmt.Sprintf(
		`{"type":"message","message":{"role":"assistant","provider":"google","usage":{"cost":{"total":10.0}},"timestamp":%d}}`+"\n"+
			`{"type":"message","message":{"role":"assistant","provider":"google","usage":{"cost":{"total":2.5}},"timestamp":%d}}`+"\n"+
			`{"type":"message","message":{"role":"assistant","provider":"google","usage":{"cost":{"total":2.5}},"timestamp":%d}}`+"\n",
		yesterdayMs, todayMs1, todayMs2,
	)
	if err := os.WriteFile(sessFile, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(sessFile, now, now)

	cfg := config.PiGoogleAPIConfig{Enabled: "auto", DailyUSDCap: 50, DailyRPD: 10000}
	pq, ok := Collect(cfg, Options{SessionDir: dir, Now: now})
	if !ok || pq == nil {
		t.Fatalf("expected googleapi collection to succeed")
	}
	if len(pq.Scopes) != 1 || *pq.Scopes[0].EffectivePercentRemaining != 75.0 {
		t.Fatalf("expected 75%% remaining ($5/$20), got %+v", pq.Scopes)
	}
	if pq.Scopes[0].Recent429 {
		t.Fatalf("did not expect recent 429 yet")
	}

	// Now append a 429 error within the last 10 minutes -> must flag depleted (0%).
	errLine := fmt.Sprintf(
		`{"type":"message","message":{"role":"assistant","provider":"google","stopReason":"error","errorMessage":"429 RESOURCE_EXHAUSTED","timestamp":%d}}`+"\n",
		now.Add(-2*time.Minute).UnixMilli(),
	)
	if err := os.WriteFile(sessFile, []byte(lines+errLine), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(sessFile, now, now)

	pq2, ok2 := Collect(cfg, Options{SessionDir: dir, Now: now})
	if !ok2 || pq2 == nil {
		t.Fatalf("expected collection after 429")
	}
	if !pq2.Scopes[0].Recent429 || *pq2.Scopes[0].EffectivePercentRemaining != 0 {
		t.Fatalf("expected recent429 and 0%% remaining, got %+v", pq2.Scopes[0])
	}
	if pq2.Status != "rate_limited" {
		t.Fatalf("expected status rate_limited, got %q", pq2.Status)
	}
}
