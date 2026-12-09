package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ervinpopescu/herdr-plugin-quota/internal/config"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/herdr"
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
