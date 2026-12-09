package triggers

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/ervinpopescu/herdr-plugin-quota/internal/config"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/state"
)

type ActionKind string

const (
	ActionToast ActionKind = "toast"
	ActionPopup ActionKind = "popup"
)

type Action struct {
	Kind             ActionKind
	Provider         string
	Scope            string
	Reason           string
	Title            string
	Body             string
	PercentRemaining *float64
	AffectedPanes    []string
	IsDepletion      bool
}

type EvalContext struct {
	Now                 time.Time
	ActiveProviders     map[string]bool
	ActivePanes         []state.PaneBinding
	SplitVisibleInFocus bool
	TurnEndProvider     string // non-empty when triggered by working -> idle/done/blocked
	TurnEndScope        string
}

// ScopeKey builds a stable key for (provider, scope) alert tracking.
func ScopeKey(provider, scope string) string {
	if scope == "" {
		scope = "all_models"
	}
	return provider + "/" + scope
}

// Evaluate inspects normalized provider snapshots against cfg and mutates alertState in place.
// Returns prioritized actions (toasts / auto-popups) to execute.
func Evaluate(
	cfg config.TriggerConfig,
	providers []state.ProviderQuota,
	alertState *state.AlertState,
	ectx EvalContext,
) []Action {
	if alertState == nil {
		return nil
	}
	if alertState.Scopes == nil {
		alertState.Scopes = make(map[string]*state.ScopeAlertState)
	}
	if alertState.Snoozes == nil {
		alertState.Snoozes = make(map[string]*state.SnoozeEntry)
	}
	now := ectx.Now
	if now.IsZero() {
		now = time.Now()
	}

	// Build sorted descending toast thresholds.
	thresholds := append([]int(nil), cfg.ToastThresholds...)
	sort.Sort(sort.Reverse(sort.IntSlice(thresholds)))

	var actions []Action

	for _, pq := range providers {
		if !ectx.ActiveProviders[pq.Provider] {
			continue
		}
		if pq.NotSetUp {
			continue
		}

		// Determine primary reset anchor for snooze rollover check.
		primaryReset := primaryResetAnchor(pq)
		if isSnoozed(alertState, pq.Provider, primaryReset, now) {
			// Still update baseline remaining while snoozed so un-snoozing doesn't emit stale jumps.
			updateBaselinesOnly(pq, alertState)
			continue
		}

		affected := affectedPaneIDs(ectx.ActivePanes, pq.Provider, "")

		// Check provider status transition into rate_limited or auth_required.
		provKey := ScopeKey(pq.Provider, "_provider")
		provState := getOrCreateScopeState(alertState, provKey)
		if (pq.Status == "rate_limited" || pq.Status == "auth_required") && provState.LastProviderStatus != pq.Status {
			provState.LastProviderStatus = pq.Status
			actions = append(actions, Action{
				Kind:          ActionToast,
				Provider:      pq.Provider,
				Scope:         "all_models",
				Reason:        "status:" + pq.Status,
				Title:         fmt.Sprintf("%s quota %s", pq.Label, strings.ReplaceAll(pq.Status, "_", " ")),
				Body:          formatToastBody(pq.Error, affected),
				AffectedPanes: affected,
			})
		} else if pq.Status != provState.LastProviderStatus {
			provState.LastProviderStatus = pq.Status
		}

		// Skip depletion/threshold evaluation on stale/error provider readings (except Google API 429 which is fresh/rate_limited).
		if pq.Stale || pq.Status == "error" || pq.Status == "stale" {
			continue
		}

		for _, sc := range pq.Scopes {
			if sc.BoundConflict != nil {
				continue
			}
			if sc.EffectivePercentRemaining == nil && !sc.Recent429 && !sc.DailyCapReached {
				continue
			}

			key := ScopeKey(pq.Provider, sc.Scope)
			st := getOrCreateScopeState(alertState, key)

			// Reset rollover re-arms all alerts for this scope.
			if sc.ResetsAt != "" && st.LastResetsAt != "" && sc.ResetsAt != st.LastResetsAt {
				resetScopeState(st, sc.ResetsAt)
			} else if sc.ResetsAt != "" && st.LastResetsAt == "" {
				st.LastResetsAt = sc.ResetsAt
			}

			rem := 0.0
			if sc.EffectivePercentRemaining != nil {
				rem = *sc.EffectivePercentRemaining
			}
			remCopy := rem

			// Hysteresis re-arming when quota recovers.
			hyst := float64(cfg.HysteresisPoints)
			if st.FiredDepleted && rem > hyst {
				st.FiredDepleted = false
				st.TurnEndAcknowledged = false
			}
			if st.FiredCritical && rem > float64(cfg.CriticalThreshold)+hyst {
				st.FiredCritical = false
				st.TurnEndAcknowledged = false
			}
			for th := range st.FiredThresholds {
				if rem > float64(th)+hyst {
					delete(st.FiredThresholds, th)
				}
			}
			if st.FiredRunway && (sc.Runway == nil || sc.Runway.Status != "projected_exhaustion") {
				st.FiredRunway = false
			}

			scopePanes := affectedPaneIDs(ectx.ActivePanes, pq.Provider, sc.Scope)
			if len(scopePanes) == 0 {
				scopePanes = affected
			}

			isDepleted := (sc.EffectivePercentRemaining != nil && rem <= 0) ||
				(sc.Runway != nil && sc.Runway.Status == "exhausted_now") ||
				sc.Recent429 || sc.DailyCapReached
			isCritical := !isDepleted && sc.EffectivePercentRemaining != nil && rem <= float64(cfg.CriticalThreshold)

			// Turn-end catch: if a pane just finished a turn on a critical/depleted provider,
			// pop up once if not yet acknowledged in this cycle.
			isTurnEndMatch := ectx.TurnEndProvider != "" &&
				ectx.TurnEndProvider == pq.Provider &&
				(ectx.TurnEndScope == "" || ectx.TurnEndScope == sc.Scope || sc.Scope == "all_models")

			if isDepleted && cfg.AutoPopupOnDepleted && !st.FiredDepleted {
				st.FiredDepleted = true
				st.FiredCritical = true
				st.TurnEndAcknowledged = true
				markAllThresholdsFired(st, thresholds, rem)
				reason := "depleted"
				if sc.Recent429 {
					reason = "recent_429"
				} else if sc.DailyCapReached {
					reason = "daily_cap_reached"
				}
				actions = append(actions, buildTier2Action(
					cfg, alertState, now, ectx.SplitVisibleInFocus, true,
					pq, sc, remCopy, reason, scopePanes,
				))
				st.LastRemaining = &remCopy
				continue
			}

			if isCritical && cfg.AutoPopupOnCritical && !st.FiredCritical {
				st.FiredCritical = true
				st.TurnEndAcknowledged = true
				markAllThresholdsFired(st, thresholds, rem)
				actions = append(actions, buildTier2Action(
					cfg, alertState, now, ectx.SplitVisibleInFocus, false,
					pq, sc, remCopy, fmt.Sprintf("critical <= %d%%", cfg.CriticalThreshold), scopePanes,
				))
				st.LastRemaining = &remCopy
				continue
			}

			if isTurnEndMatch && cfg.AutoPopupOnTurnEnd && (isDepleted || isCritical) && !st.TurnEndAcknowledged {
				st.TurnEndAcknowledged = true
				actions = append(actions, buildTier2Action(
					cfg, alertState, now, ectx.SplitVisibleInFocus, isDepleted,
					pq, sc, remCopy, "turn_end_low_quota", scopePanes,
				))
				st.LastRemaining = &remCopy
				continue
			}

			// Tier 1 - Warning threshold crossings (highest-severity / lowest-threshold wins).
			var crossedThreshold *int
			for _, th := range thresholds {
				if rem <= float64(th) && !st.FiredThresholds[th] {
					t := th
					crossedThreshold = &t
					st.FiredThresholds[th] = true
				}
			}
			if crossedThreshold != nil {
				actions = append(actions, Action{
					Kind:             ActionToast,
					Provider:         pq.Provider,
					Scope:            sc.Scope,
					Reason:           fmt.Sprintf("threshold <= %d%%", *crossedThreshold),
					Title:            fmt.Sprintf("%s %s at %.0f%%", pq.Label, scopeDisplay(sc.Scope), rem),
					Body:             formatToastBody(sc.Detail, scopePanes),
					PercentRemaining: &remCopy,
					AffectedPanes:    scopePanes,
				})
				st.LastRemaining = &remCopy
				continue
			}

			// Tier 1 - Rapid drop between consecutive fresh samples in the same reset cycle.
			if cfg.RapidDropPoints > 0 && st.LastRemaining != nil {
				drop := *st.LastRemaining - rem
				if drop >= float64(cfg.RapidDropPoints) {
					actions = append(actions, Action{
						Kind:             ActionToast,
						Provider:         pq.Provider,
						Scope:            sc.Scope,
						Reason:           fmt.Sprintf("rapid_drop -%.0fpt", drop),
						Title:            fmt.Sprintf("%s dropped %.0fpt to %.0f%%", pq.Label, math.Round(drop), rem),
						Body:             formatToastBody(sc.Detail, scopePanes),
						PercentRemaining: &remCopy,
						AffectedPanes:    scopePanes,
					})
					st.LastRemaining = &remCopy
					continue
				}
			}

			// Tier 1 - Established projected exhaustion within runway_toast_seconds.
			if cfg.RunwayToastSeconds > 0 && !st.FiredRunway && sc.Runway != nil &&
				sc.Runway.Status == "projected_exhaustion" &&
				sc.Runway.ProjectionConfidence == "established" &&
				sc.Runway.UsableRunwaySeconds != nil &&
				*sc.Runway.UsableRunwaySeconds <= int64(cfg.RunwayToastSeconds) {
				st.FiredRunway = true
				eta := formatDurationShort(time.Duration(*sc.Runway.UsableRunwaySeconds) * time.Second)
				actions = append(actions, Action{
					Kind:             ActionToast,
					Provider:         pq.Provider,
					Scope:            sc.Scope,
					Reason:           "runway_short:" + eta,
					Title:            fmt.Sprintf("%s projected empty in %s", pq.Label, eta),
					Body:             formatToastBody(fmt.Sprintf("%.0f%% remaining", rem), scopePanes),
					PercentRemaining: &remCopy,
					AffectedPanes:    scopePanes,
				})
			}

			st.LastRemaining = &remCopy
		}
	}

	return actions
}

func buildTier2Action(
	cfg config.TriggerConfig,
	alertState *state.AlertState,
	now time.Time,
	splitVisible bool,
	isDepletion bool,
	pq state.ProviderQuota,
	sc state.ScopeAvailability,
	rem float64,
	reason string,
	panes []string,
) Action {
	remCopy := rem
	title := fmt.Sprintf("%s %s critical (%.0f%%)", pq.Label, scopeDisplay(sc.Scope), rem)
	if isDepletion {
		title = fmt.Sprintf("%s %s depleted (0%%)", pq.Label, scopeDisplay(sc.Scope))
	}

	// Downgrade to toast if split pane is visible in focused tab.
	if splitVisible && cfg.SuppressPopupWhenSplitVisible {
		return Action{
			Kind:             ActionToast,
			Provider:         pq.Provider,
			Scope:            sc.Scope,
			Reason:           reason,
			Title:            title,
			Body:             formatToastBody(sc.Detail, panes),
			PercentRemaining: &remCopy,
			AffectedPanes:    panes,
			IsDepletion:      isDepletion,
		}
	}

	// Cooldown check: non-depletion popups respect auto_popup_cooldown_seconds;
	// newly depleted scopes bypass cooldown once per cycle.
	cooldown := time.Duration(cfg.AutoPopupCooldownSeconds) * time.Second
	if !isDepletion && cooldown > 0 && !alertState.LastAutoPopupAt.IsZero() && now.Sub(alertState.LastAutoPopupAt) < cooldown {
		return Action{
			Kind:             ActionToast,
			Provider:         pq.Provider,
			Scope:            sc.Scope,
			Reason:           reason + " (cooldown)",
			Title:            title,
			Body:             formatToastBody(sc.Detail, panes),
			PercentRemaining: &remCopy,
			AffectedPanes:    panes,
			IsDepletion:      false,
		}
	}

	alertState.LastAutoPopupAt = now
	return Action{
		Kind:             ActionPopup,
		Provider:         pq.Provider,
		Scope:            sc.Scope,
		Reason:           reason,
		Title:            title,
		Body:             formatToastBody(sc.Detail, panes),
		PercentRemaining: &remCopy,
		AffectedPanes:    panes,
		IsDepletion:      isDepletion,
	}
}

func getOrCreateScopeState(as *state.AlertState, key string) *state.ScopeAlertState {
	st, ok := as.Scopes[key]
	if !ok || st == nil {
		st = &state.ScopeAlertState{
			FiredThresholds: make(map[int]bool),
		}
		as.Scopes[key] = st
	}
	if st.FiredThresholds == nil {
		st.FiredThresholds = make(map[int]bool)
	}
	return st
}

func resetScopeState(st *state.ScopeAlertState, newResetsAt string) {
	st.LastResetsAt = newResetsAt
	st.LastRemaining = nil
	st.FiredThresholds = make(map[int]bool)
	st.FiredCritical = false
	st.FiredDepleted = false
	st.FiredRunway = false
	st.TurnEndAcknowledged = false
}

func markAllThresholdsFired(st *state.ScopeAlertState, thresholds []int, rem float64) {
	for _, th := range thresholds {
		if rem <= float64(th) {
			st.FiredThresholds[th] = true
		}
	}
}

func isSnoozed(as *state.AlertState, provider, resetAnchor string, now time.Time) bool {
	sn, ok := as.Snoozes[provider]
	if !ok || sn == nil {
		return false
	}
	switch sn.Mode {
	case "until_reset":
		if sn.ResetAnchor != "" && resetAnchor != "" && resetAnchor != sn.ResetAnchor {
			delete(as.Snoozes, provider)
			return false
		}
		if !sn.Until.IsZero() && now.After(sn.Until) {
			delete(as.Snoozes, provider)
			return false
		}
		return true
	default: // "1h" or timed snooze
		if !sn.Until.IsZero() && now.After(sn.Until) {
			delete(as.Snoozes, provider)
			return false
		}
		return true
	}
}

func updateBaselinesOnly(pq state.ProviderQuota, as *state.AlertState) {
	for _, sc := range pq.Scopes {
		if sc.EffectivePercentRemaining == nil {
			continue
		}
		st := getOrCreateScopeState(as, ScopeKey(pq.Provider, sc.Scope))
		v := *sc.EffectivePercentRemaining
		st.LastRemaining = &v
		if sc.ResetsAt != "" {
			st.LastResetsAt = sc.ResetsAt
		}
	}
}

func primaryResetAnchor(pq state.ProviderQuota) string {
	for _, sc := range pq.Scopes {
		if sc.ResetsAt != "" {
			return sc.ResetsAt
		}
	}
	for _, w := range pq.Windows {
		if w.ResetsAt != "" {
			return w.ResetsAt
		}
	}
	return ""
}

func affectedPaneIDs(panes []state.PaneBinding, provider, scope string) []string {
	var labels []string
	seen := make(map[string]bool)
	for _, p := range panes {
		if p.Provider != provider {
			continue
		}
		if scope != "" && scope != "all_models" && p.Scope != "" && p.Scope != scope {
			continue
		}
		label := p.DisplayLabel()
		if label != "" && !seen[label] {
			seen[label] = true
			labels = append(labels, label)
		}
	}
	return labels
}

func scopeDisplay(scope string) string {
	if scope == "" || scope == "all_models" {
		return "quota"
	}
	return strings.ReplaceAll(scope, "_", " ")
}

func formatToastBody(detail string, panes []string) string {
	var parts []string
	if detail != "" {
		parts = append(parts, detail)
	}
	if len(panes) > 0 {
		parts = append(parts, fmt.Sprintf("panes: %s", strings.Join(panes, ", ")))
	}
	return strings.Join(parts, " | ")
}

func formatDurationShort(d time.Duration) string {
	if d <= 0 {
		return "0m"
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	if h > 0 {
		return fmt.Sprintf("%dh%02dm", h, m)
	}
	return fmt.Sprintf("%dm", m)
}
