package triggers

import (
	"testing"
	"time"

	"github.com/ervinpopescu/herdr-plugin-quota/internal/config"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/state"
)

func makeProvider(prov string, rem float64, resetsAt string) state.ProviderQuota {
	r := rem
	return state.ProviderQuota{
		Provider: prov,
		Label:    prov,
		Status:   "fresh",
		Scopes: []state.ScopeAvailability{
			{
				Scope:                     "all_models",
				Status:                    "known",
				EffectivePercentRemaining: &r,
				ResetsAt:                  resetsAt,
			},
		},
	}
}

func TestStepwiseDescent(t *testing.T) {
	cfg := config.Default().Triggers
	cfg.AutoPopupCooldownSeconds = 0 // test pure threshold progression
	as := state.NewAlertState()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	ectx := EvalContext{Now: now, ActiveProviders: map[string]bool{"claude": true}}

	// 50% -> nothing
	if acts := Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 50, "R1")}, as, ectx); len(acts) != 0 {
		t.Fatalf("expected no actions at 50%%, got %+v", acts)
	}
	// 24% -> toast
	acts := Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 24, "R1")}, as, ectx)
	if len(acts) != 1 || acts[0].Kind != ActionToast {
		t.Fatalf("expected 1 toast at 24%%, got %+v", acts)
	}
	// 14% -> toast
	acts = Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 14, "R1")}, as, ectx)
	if len(acts) != 1 || acts[0].Kind != ActionToast {
		t.Fatalf("expected 1 toast at 14%%, got %+v", acts)
	}
	// 4% -> auto-popup (critical)
	acts = Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 4, "R1")}, as, ectx)
	if len(acts) != 1 || acts[0].Kind != ActionPopup {
		t.Fatalf("expected 1 popup at 4%%, got %+v", acts)
	}
	// 0% -> auto-popup (depleted)
	acts = Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 0, "R1")}, as, ectx)
	if len(acts) != 1 || acts[0].Kind != ActionPopup || !acts[0].IsDepletion {
		t.Fatalf("expected 1 depletion popup at 0%%, got %+v", acts)
	}
}

func TestDirectJumpEmitsOnlyHighestSeverity(t *testing.T) {
	cfg := config.Default().Triggers
	as := state.NewAlertState()
	ectx := EvalContext{Now: time.Now(), ActiveProviders: map[string]bool{"claude": true}}

	_ = Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 40, "R1")}, as, ectx)
	acts := Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 3, "R1")}, as, ectx)
	if len(acts) != 1 || acts[0].Kind != ActionPopup {
		t.Fatalf("expected single auto-popup on 40%%->3%% jump, got %+v", acts)
	}
	// Subsequent poll at 3% must not fire intermediate toasts or repeat popup.
	acts = Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 3, "R1")}, as, ectx)
	if len(acts) != 0 {
		t.Fatalf("expected 0 actions on steady 3%%, got %+v", acts)
	}
}

func TestHysteresisAndResetRearming(t *testing.T) {
	cfg := config.Default().Triggers
	as := state.NewAlertState()
	ectx := EvalContext{Now: time.Now(), ActiveProviders: map[string]bool{"claude": true}}

	// Cross 15% threshold -> toast
	acts := Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 14, "R1")}, as, ectx)
	if len(acts) != 1 || acts[0].Kind != ActionToast {
		t.Fatalf("expected toast at 14%%, got %+v", acts)
	}
	// Hover 16% -> 14% must NOT re-fire (+10 hysteresis needs >25%).
	_ = Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 16, "R1")}, as, ectx)
	acts = Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 14, "R1")}, as, ectx)
	if len(acts) != 0 {
		t.Fatalf("expected hysteresis suppression at 14%%->16%%->14%%, got %+v", acts)
	}
	// Recover to 26% (> 15 + 10) -> re-arms 15% threshold.
	_ = Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 26, "R1")}, as, ectx)
	acts = Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 14, "R1")}, as, ectx)
	if len(acts) != 1 || acts[0].Kind != ActionToast {
		t.Fatalf("expected re-armed toast after 26%% recovery, got %+v", acts)
	}
	// New reset cycle R2 re-arms immediately.
	acts = Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 14, "R2")}, as, ectx)
	if len(acts) != 1 || acts[0].Kind != ActionToast {
		t.Fatalf("expected re-armed toast on new reset cycle R2, got %+v", acts)
	}
}

func TestRapidDropAndRunwayToast(t *testing.T) {
	cfg := config.Default().Triggers
	as := state.NewAlertState()
	ectx := EvalContext{Now: time.Now(), ActiveProviders: map[string]bool{"claude": true}}

	_ = Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 80, "R1")}, as, ectx)
	// Rapid drop 80 -> 60 (-20pt >= 15pt) -> toast
	acts := Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 60, "R1")}, as, ectx)
	if len(acts) != 1 || acts[0].Kind != ActionToast {
		t.Fatalf("expected rapid drop toast, got %+v", acts)
	}

	// Established projected exhaustion <= 2h -> toast
	pq := makeProvider("claude", 58, "R1")
	sec := int64(3600)
	pq.Scopes[0].Runway = &state.RunwayInfo{
		Status:               "projected_exhaustion",
		ProjectionConfidence: "established",
		UsableRunwaySeconds:  &sec,
	}
	acts = Evaluate(cfg, []state.ProviderQuota{pq}, as, ectx)
	if len(acts) != 1 || acts[0].Kind != ActionToast {
		t.Fatalf("expected runway toast, got %+v", acts)
	}
}

func TestBoundConflictAndStaleNeverFalseDeplete(t *testing.T) {
	cfg := config.Default().Triggers
	as := state.NewAlertState()
	ectx := EvalContext{Now: time.Now(), ActiveProviders: map[string]bool{"agy": true, "claude": true}}

	conflict := "window_mismatch"
	agy := makeProvider("agy", 0, "R1")
	agy.Scopes[0].BoundConflict = &conflict

	claude := makeProvider("claude", 0, "R1")
	claude.Stale = true

	acts := Evaluate(cfg, []state.ProviderQuota{agy, claude}, as, ectx)
	if len(acts) != 0 {
		t.Fatalf("expected 0 actions on boundConflict/stale, got %+v", acts)
	}
}

func TestInactiveProvidersIgnoredSnoozeSplitDowngradeAndCooldown(t *testing.T) {
	cfg := config.Default().Triggers
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	// Non-active provider ignored.
	as := state.NewAlertState()
	acts := Evaluate(cfg, []state.ProviderQuota{makeProvider("codex", 0, "R1")}, as, EvalContext{
		Now:             now,
		ActiveProviders: map[string]bool{"claude": true},
	})
	if len(acts) != 0 {
		t.Fatalf("expected inactive codex ignored, got %+v", acts)
	}

	// Snoozed provider suppressed until expiry.
	as.Snoozes["claude"] = &state.SnoozeEntry{Mode: "1h", Until: now.Add(time.Hour)}
	acts = Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 0, "R1")}, as, EvalContext{
		Now:             now,
		ActiveProviders: map[string]bool{"claude": true},
	})
	if len(acts) != 0 {
		t.Fatalf("expected snoozed claude suppressed, got %+v", acts)
	}

	// Split visible downgrades auto-popup to toast.
	as2 := state.NewAlertState()
	acts = Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 0, "R1")}, as2, EvalContext{
		Now:                 now,
		ActiveProviders:     map[string]bool{"claude": true},
		SplitVisibleInFocus: true,
	})
	if len(acts) != 1 || acts[0].Kind != ActionToast {
		t.Fatalf("expected split-visible downgrade to toast, got %+v", acts)
	}

	// Cooldown suppresses second non-depletion popup, but allows newly depleted scope once.
	as3 := state.NewAlertState()
	acts = Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 4, "R1")}, as3, EvalContext{
		Now:             now,
		ActiveProviders: map[string]bool{"claude": true, "codex": true},
	})
	if len(acts) != 1 || acts[0].Kind != ActionPopup {
		t.Fatalf("expected first critical popup, got %+v", acts)
	}
	// 10s later, codex hits critical (4%) -> suppressed to toast by cooldown.
	acts = Evaluate(cfg, []state.ProviderQuota{makeProvider("codex", 4, "R1")}, as3, EvalContext{
		Now:             now.Add(10 * time.Second),
		ActiveProviders: map[string]bool{"claude": true, "codex": true},
	})
	if len(acts) != 1 || acts[0].Kind != ActionToast {
		t.Fatalf("expected cooldown to downgrade non-depletion popup to toast, got %+v", acts)
	}
	// 20s later, codex hits depletion (0%) -> bypasses cooldown once!
	acts = Evaluate(cfg, []state.ProviderQuota{makeProvider("codex", 0, "R1")}, as3, EvalContext{
		Now:             now.Add(20 * time.Second),
		ActiveProviders: map[string]bool{"claude": true, "codex": true},
	})
	if len(acts) != 1 || acts[0].Kind != ActionPopup || !acts[0].IsDepletion {
		t.Fatalf("expected depletion to bypass cooldown once, got %+v", acts)
	}
}

func TestToastUsesWorkspaceLabelAndPaneName(t *testing.T) {
	cfg := config.Default().Triggers
	as := state.NewAlertState()
	ectx := EvalContext{
		Now:             time.Now(),
		ActiveProviders: map[string]bool{"claude": true},
		ActivePanes: []state.PaneBinding{
			{
				PaneID:        "w6:pY",
				WorkspaceID:   "w6",
				WorkspaceName: "dots",
				TabID:         "w6:tV",
				TabLabel:      "herdr plugins",
				Provider:      "claude",
			},
			{
				PaneID:        "w4:pH",
				WorkspaceID:   "w4",
				WorkspaceName: "shh",
				PaneName:      "reviewer",
				TabLabel:      "steal",
				Provider:      "claude",
			},
		},
	}

	acts := Evaluate(cfg, []state.ProviderQuota{makeProvider("claude", 24, "R1")}, as, ectx)
	if len(acts) != 1 || acts[0].Kind != ActionToast {
		t.Fatalf("expected 1 toast, got %+v", acts)
	}
	want := "panes: dots/herdr plugins, shh/reviewer"
	if acts[0].Body != want {
		t.Fatalf("expected toast body %q, got %q", want, acts[0].Body)
	}
}
