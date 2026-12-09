package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/ervinpopescu/herdr-plugin-quota/internal/config"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/state"
)

type fakeActions struct {
	focusedPane string
	openedSplit bool
	closedSplit bool
	refreshed   bool
}

func (f *fakeActions) FocusPane(id string) error { f.focusedPane = id; return nil }
func (f *fakeActions) OpenSplit() error          { f.openedSplit = true; return nil }
func (f *fakeActions) CloseSplit() error         { f.closedSplit = true; return nil }
func (f *fakeActions) Refresh() error            { f.refreshed = true; return nil }

func seedSnapshot(t *testing.T, stateDir string) {
	t.Helper()
	rem14 := 14.0
	rem87 := 87.0
	snap := state.Snapshot{
		GeneratedAt:     time.Now(),
		RefreshedAt:     time.Now(),
		ActiveProviders: []string{"claude", "codex"},
		Providers: []state.ProviderQuota{
			{
				Provider: "claude",
				Label:    "Claude",
				Plan:     "pro",
				Status:   "fresh",
				Windows:  []state.WindowQuota{{ID: "five_hour", Label: "session", PercentRemaining: &rem14, ResetsAt: "2026-12-09T15:00:00Z"}},
				Scopes:   []state.ScopeAvailability{{Scope: "all_models", EffectivePercentRemaining: &rem14, ResetsAt: "2026-12-09T15:00:00Z"}},
			},
			{
				Provider: "codex",
				Label:    "Codex",
				Plan:     "plus",
				Status:   "fresh",
				Windows:  []state.WindowQuota{{ID: "five_hour", Label: "session", PercentRemaining: &rem87, ResetsAt: "2026-12-09T16:00:00Z"}},
				Scopes:   []state.ScopeAvailability{{Scope: "all_models", EffectivePercentRemaining: &rem87, ResetsAt: "2026-12-09T16:00:00Z"}},
			},
		},
		ActivePanes: []state.PaneBinding{
			{PaneID: "w1:p1", Agent: "pi", Status: "working", Provider: "claude", ModelID: "claude-opus-5-5"},
		},
		TriggerBanner: &state.TriggerBanner{
			Provider:      "claude",
			Scope:         "all_models",
			Reason:        "critical <= 5%",
			Tier:          "popup",
			AffectedPanes: []string{"w1:p1"},
		},
	}
	if err := state.WriteAtomicJSON(state.SnapshotPath(stateDir), snap); err != nil {
		t.Fatal(err)
	}
}

func TestPopupInputGraceFocusSnoozeSplitAndResponsiveViews(t *testing.T) {
	stateDir := t.TempDir()
	seedSnapshot(t, stateDir)

	cfg := config.Default()
	act := &fakeActions{}
	baseNow := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	m := NewModel(ModePopup, stateDir, cfg, act, "critical <= 5%")
	m.NowFunc = func() time.Time { return baseNow }
	m.graceUntil = baseNow.Add(400 * time.Millisecond)

	// Press 'q' during 400ms grace window -> must be ignored (no Quit cmd).
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if cmd != nil {
		t.Fatalf("expected keypress ignored during 400ms grace window")
	}
	m = next.(Model)

	// Advance past grace window.
	m.NowFunc = func() time.Time { return baseNow.Add(500 * time.Millisecond) }

	// Press 's' -> snoozes claude for 1h and persists alerts.json.
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	m = next.(Model)
	var al state.AlertState
	if err := state.ReadJSON(state.AlertsPath(stateDir), &al); err != nil {
		t.Fatalf("expected alerts.json persisted on snooze: %v", err)
	}
	if al.Snoozes["claude"] == nil || al.Snoozes["claude"].Mode != "1h" {
		t.Fatalf("expected claude 1h snooze, got %+v", al.Snoozes)
	}

	// Move down to pane row and press Enter -> calls FocusPane("w1:p1") and quits popup.
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	m = next.(Model)
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if act.focusedPane != "w1:p1" || cmd == nil {
		t.Fatalf("expected Enter to focus w1:p1 and quit popup, got pane=%q cmd=%v", act.focusedPane, cmd)
	}

	// Press 'p' -> opens split and quits popup.
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'p'}})
	if !act.openedSplit || cmd == nil {
		t.Fatalf("expected 'p' to open split and quit popup")
	}

	// Responsive rendering checks: full popup, narrow split, and 2-row strip.
	m.width, m.height = 90, 24
	full := m.View()
	if !strings.Contains(full, "Agent Quota") || !strings.Contains(full, "ALERT: claude") {
		t.Fatalf("unexpected full view:\n%s", full)
	}

	m.width, m.height = 36, 12
	narrow := m.View()
	if !strings.Contains(narrow, "claude") || !strings.Contains(narrow, "codex") {
		t.Fatalf("unexpected narrow view:\n%s", narrow)
	}

	m.width, m.height = 60, 2
	strip := m.View()
	if strings.Contains(strip, "\n") || !strings.Contains(strip, "claude") {
		t.Fatalf("expected single-line strip view, got:\n%s", strip)
	}
}
