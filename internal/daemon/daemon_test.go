package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ervinpopescu/herdr-plugin-quota/internal/config"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/herdr"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/quota"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/state"
)

func TestDaemonUIBusyFallsBackToToast(t *testing.T) {
	sockDir, err := os.MkdirTemp("", "hq-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "h.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var openCalls, toastCalls int

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req struct {
					ID     string `json:"id"`
					Method string `json:"method"`
				}
				_ = json.Unmarshal(line, &req)
				switch req.Method {
				case "session.snapshot":
					_, _ = c.Write([]byte(`{"id":"` + req.ID + `","result":{"type":"snapshot","snapshot":{"focused_tab_id":"w1:t1","panes":[{"pane_id":"w1:p1","tab_id":"w1:t1","agent":"claude","agent_status":"working"}]}}}` + "\n"))
				case "plugin.pane.open":
					mu.Lock()
					openCalls++
					mu.Unlock()
					_, _ = c.Write([]byte(`{"id":"` + req.ID + `","error":{"code":"ui_busy","message":"copy mode"}}` + "\n"))
				case "notification.show":
					mu.Lock()
					toastCalls++
					mu.Unlock()
					_, _ = c.Write([]byte(`{"id":"` + req.ID + `","result":{"type":"ok"}}` + "\n"))
				}
			}(conn)
		}
	}()

	stateDir := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	d := New(stateDir, cfgPath, herdr.NewClient(sock))
	d.DisableExec = true
	rem0 := 0.0
	d.Fetcher = func(ctx context.Context, cfg config.Config, maxAgeSec int) ([]state.ProviderQuota, error) {
		return []state.ProviderQuota{
			{
				Provider: "claude",
				Label:    "Claude",
				Status:   "fresh",
				Scopes: []state.ScopeAvailability{
					{Scope: "all_models", EffectivePercentRemaining: &rem0, ResetsAt: "2026-12-09T15:00:00Z"},
				},
			},
		}, nil
	}

	if err := d.Refresh(context.Background(), true); err != nil {
		t.Fatalf("Refresh failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if openCalls != 1 {
		t.Fatalf("expected 1 plugin.pane.open call, got %d", openCalls)
	}
	if toastCalls != 1 {
		t.Fatalf("expected 1 fallback notification.show toast on ui_busy, got %d", toastCalls)
	}

	// Verify snapshot.json persisted atomically with active pane binding.
	var snap state.Snapshot
	if err := state.ReadJSON(state.SnapshotPath(stateDir), &snap); err != nil {
		t.Fatalf("read snapshot.json failed: %v", err)
	}
	if len(snap.ActivePanes) != 1 || snap.ActivePanes[0].Provider != "claude" {
		t.Fatalf("expected claude active pane in snapshot, got %+v", snap.ActivePanes)
	}
	if snap.TriggerBanner == nil || snap.TriggerBanner.Provider != "claude" {
		t.Fatalf("expected trigger banner in snapshot, got %+v", snap.TriggerBanner)
	}
}

func TestDaemonExitsAfterThreeFailedPings(t *testing.T) {
	// Point to a non-existent socket so pings fail immediately.
	sock := filepath.Join(t.TempDir(), "dead.sock")
	stateDir := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")

	d := New(stateDir, cfgPath, herdr.NewClient(sock))
	d.DisableExec = true
	d.PingInterval = 15 * time.Millisecond
	d.Fetcher = func(ctx context.Context, cfg config.Config, maxAgeSec int) ([]state.ProviderQuota, error) {
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected clean exit after 3 failed pings, got err: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("daemon did not exit after 3 failed pings")
	}
}

func TestRefreshFailureAfterGoodRefreshMarksStaleAndRecordsError(t *testing.T) {
	stateDir := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	snapPath := state.SnapshotPath(stateDir)
	wantErr := errors.New("quota-axi failed")

	t1 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)
	now := t1

	d := New(stateDir, cfgPath, herdr.NewClient(""))
	d.NowFunc = func() time.Time { return now }
	d.Fetcher = func(ctx context.Context, cfg config.Config, maxAgeSec int) ([]state.ProviderQuota, error) {
		return nil, wantErr
	}

	// Initial failure with no prior data and no partial results must not write an empty snapshot.
	if err := d.Refresh(context.Background(), true); !errors.Is(err, wantErr) {
		t.Fatalf("expected %v, got %v", wantErr, err)
	}
	if _, err := os.Stat(snapPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no snapshot.json after initial failure, got err=%v", err)
	}

	// Populate a good refresh first.
	rem47 := 47.0
	d.Fetcher = func(ctx context.Context, cfg config.Config, maxAgeSec int) ([]state.ProviderQuota, error) {
		return []state.ProviderQuota{
			{
				Provider: "claude",
				Label:    "Claude",
				Status:   "fresh",
				Scopes:   []state.ScopeAvailability{{Scope: "all_models", EffectivePercentRemaining: &rem47}},
			},
		}, nil
	}
	if err := d.Refresh(context.Background(), false); err != nil {
		t.Fatalf("good refresh failed: %v", err)
	}

	// A subsequent background failure must keep readings, mark stale, preserve RefreshedAt, and record LastError.
	now = t2
	d.Fetcher = func(ctx context.Context, cfg config.Config, maxAgeSec int) ([]state.ProviderQuota, error) {
		return nil, wantErr
	}
	if err := d.Refresh(context.Background(), false); !errors.Is(err, wantErr) {
		t.Fatalf("expected %v, got %v", wantErr, err)
	}

	var snap state.Snapshot
	if err := state.ReadJSON(snapPath, &snap); err != nil {
		t.Fatalf("read snapshot.json: %v", err)
	}
	if snap.LastError != wantErr.Error() {
		t.Fatalf("last_error = %q, want %q", snap.LastError, wantErr.Error())
	}
	if !snap.RefreshedAt.Equal(t1) {
		t.Fatalf("refreshed_at = %v, want %v", snap.RefreshedAt, t1)
	}
	if len(snap.Providers) != 1 || snap.Providers[0].Provider != "claude" {
		t.Fatalf("unexpected providers: %+v", snap.Providers)
	}
	if !snap.Providers[0].Stale {
		t.Fatalf("expected claude marked stale after failed refresh")
	}
	if len(snap.Providers[0].Scopes) != 1 || *snap.Providers[0].Scopes[0].EffectivePercentRemaining != 47.0 {
		t.Fatalf("expected last good reading 47%% preserved, got %+v", snap.Providers[0].Scopes)
	}
}

func TestRefreshFailureKeepsLocalGoogle429(t *testing.T) {
	t.Setenv("PATH", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GEMINI_API_KEY", "test-key")
	sessDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", sessDir)

	now := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	sessFile := filepath.Join(sessDir, "s1.jsonl")
	errLine := fmt.Sprintf(
		`{"type":"message","message":{"role":"assistant","provider":"google","stopReason":"error","errorMessage":"429 RESOURCE_EXHAUSTED","timestamp":%d}}`+"\n",
		now.Add(-2*time.Minute).UnixMilli(),
	)
	if err := os.WriteFile(sessFile, []byte(errLine), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(sessFile, now, now)

	stateDir := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	d := New(stateDir, cfgPath, herdr.NewClient(""))
	d.NowFunc = func() time.Time { return now }

	// Seed a prior good claude reading so we verify stale preservation alongside fresh local Google 429.
	rem47 := 47.0
	d.InjectSnapshotForTest(state.Snapshot{
		Providers: []state.ProviderQuota{
			{
				Provider: "claude",
				Status:   "fresh",
				Scopes:   []state.ScopeAvailability{{Scope: "all_models", EffectivePercentRemaining: &rem47}},
			},
		},
	})

	err := d.Refresh(context.Background(), false)
	if !errors.Is(err, quota.ErrMissingCommand) {
		t.Fatalf("expected ErrMissingCommand, got %v", err)
	}

	var snap state.Snapshot
	if err := state.ReadJSON(state.SnapshotPath(stateDir), &snap); err != nil {
		t.Fatalf("read snapshot.json: %v", err)
	}
	if !strings.Contains(snap.LastError, "quota-axi") {
		t.Fatalf("expected last_error to mention quota-axi, got %q", snap.LastError)
	}

	byID := make(map[string]state.ProviderQuota, len(snap.Providers))
	for _, p := range snap.Providers {
		byID[p.Provider] = p
	}
	claude, ok := byID["claude"]
	if !ok || !claude.Stale || len(claude.Scopes) != 1 || *claude.Scopes[0].EffectivePercentRemaining != 47.0 {
		t.Fatalf("expected stale claude 47%%, got %+v", claude)
	}
	google, ok := byID["google"]
	if !ok {
		t.Fatalf("expected local google reading preserved, got %+v", snap.Providers)
	}
	if google.Stale || google.Status != "rate_limited" {
		t.Fatalf("expected fresh rate_limited google, got %+v", google)
	}
	if len(google.Scopes) != 1 || google.Scopes[0].EffectivePercentRemaining == nil || *google.Scopes[0].EffectivePercentRemaining != 0 || !google.Scopes[0].Recent429 {
		t.Fatalf("expected google 0%% remaining with recent429, got %+v", google.Scopes)
	}
}
