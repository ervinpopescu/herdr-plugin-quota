package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/ervinpopescu/herdr-plugin-quota/internal/state"
)

const DefaultFetchTimeout = 30 * time.Second

// Raw schema v5 types from `quota-axi --json`.
type rawResponse struct {
	GeneratedAt   string        `json:"generatedAt"`
	SchemaVersion int           `json:"schemaVersion"`
	Providers     []rawProvider `json:"providers"`
}

type rawProvider struct {
	Provider       string             `json:"provider"`
	Label          string             `json:"label"`
	Plan           string             `json:"plan"`
	NotSetUp       bool               `json:"notSetUp"`
	Windows        []rawWindow        `json:"windows"`
	State          rawState           `json:"state"`
	QuotaSemantics *rawQuotaSemantics `json:"quotaSemantics"`
}

type rawState struct {
	Status      string `json:"status"`
	Stale       bool   `json:"stale"`
	Error       string `json:"error"`
	RefreshedAt string `json:"refreshedAt"`
}

type rawWindow struct {
	ID               string          `json:"id"`
	Label            string          `json:"label"`
	Kind             string          `json:"kind"`
	PercentRemaining *float64        `json:"percentRemaining"`
	ResetsAt         string          `json:"resetsAt"`
	ResetText        string          `json:"resetText"`
	Pace             *state.PaceInfo `json:"pace"`
}

type rawQuotaSemantics struct {
	Status                string                 `json:"status"`
	EffectiveAvailability []rawEffectiveAvail    `json:"effectiveAvailability"`
}

type rawEffectiveAvail struct {
	Scope                     string            `json:"scope"`
	Status                    string            `json:"status"`
	EffectivePercentRemaining *float64          `json:"effectivePercentRemaining"`
	BoundConflict             json.RawMessage   `json:"boundConflict"`
	BoundedBy                 []string          `json:"boundedBy"`
	LimitingWindowIDs         []string          `json:"limitingWindowIds"`
	Pace                      *state.ScopePace  `json:"pace"`
	Runway                    *state.RunwayInfo `json:"runway"`
	Selection                 *rawSelection     `json:"selection"`
}

type rawSelection struct {
	Status        string   `json:"status"`
	SpendPriority *float64 `json:"spendPriority"`
}

// ErrMissingCommand reports that neither quota-axi nor npx can be found on PATH.
var ErrMissingCommand = errors.New("missing prerequisite: neither quota-axi nor npx found in PATH; install quota-axi (npm i -g quota-axi), put Node 22.19+ npx on PATH, or set quota_axi_cmd in config.toml")

// ResolveCommand finds the quota-axi binary: config override -> PATH -> npx -y quota-axi.
func ResolveCommand(configCmd string) (string, []string, error) {
	if trimmed := strings.TrimSpace(configCmd); trimmed != "" {
		fields := strings.Fields(trimmed)
		if len(fields) > 0 {
			p, err := exec.LookPath(fields[0])
			if err != nil {
				return "", nil, fmt.Errorf("missing prerequisite: quota_axi_cmd %q not found: %w", fields[0], err)
			}
			return p, fields[1:], nil
		}
	}
	if p, err := exec.LookPath("quota-axi"); err == nil {
		return p, nil, nil
	}
	if p, err := exec.LookPath("npx"); err == nil {
		return p, []string{"-y", "quota-axi"}, nil
	}
	return "", nil, ErrMissingCommand
}

// Fetch executes quota-axi --json without keychain prompts and decodes schema v5.
func Fetch(ctx context.Context, configCmd string, maxAgeSeconds int, filterProviders []string) ([]state.ProviderQuota, error) {
	bin, baseArgs, err := ResolveCommand(configCmd)
	if err != nil {
		return nil, err
	}
	args := append([]string{}, baseArgs...)
	args = append(args, "--json")
	if maxAgeSeconds <= 0 {
		args = append(args, "--max-age", "0")
	} else {
		args = append(args, "--max-age", fmt.Sprintf("%ds", maxAgeSeconds))
	}
	for _, p := range filterProviders {
		if p = strings.TrimSpace(p); p != "" {
			args = append(args, "--provider", p)
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, DefaultFetchTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		// quota-axi may still emit valid JSON on partial errors; try decoding first.
		if stdout.Len() > 0 {
			if decoded, decErr := Decode(stdout.Bytes()); decErr == nil && len(decoded) > 0 {
				return decoded, nil
			}
		}
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return nil, fmt.Errorf("quota-axi failed: %w: %s", err, errMsg)
		}
		return nil, fmt.Errorf("quota-axi failed: %w", err)
	}
	return Decode(stdout.Bytes())
}

// Decode parses a quota-axi schema v5 JSON payload into normalized ProviderQuota records.
func Decode(raw []byte) ([]state.ProviderQuota, error) {
	var resp rawResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode quota-axi json: %w", err)
	}
	out := make([]state.ProviderQuota, 0, len(resp.Providers))
	for _, rp := range resp.Providers {
		pq := state.ProviderQuota{
			Provider:    rp.Provider,
			Label:       rp.Label,
			Plan:        rp.Plan,
			Status:      rp.State.Status,
			Stale:       rp.State.Stale,
			NotSetUp:    rp.NotSetUp,
			Error:       rp.State.Error,
			RefreshedAt: rp.State.RefreshedAt,
		}
		if pq.Label == "" {
			pq.Label = defaultLabel(rp.Provider)
		}
		if pq.Status == "" {
			pq.Status = "unknown"
		}

		winByID := make(map[string]state.WindowQuota, len(rp.Windows))
		for _, rw := range rp.Windows {
			wq := state.WindowQuota{
				ID:               rw.ID,
				Label:            rw.Label,
				Kind:             rw.Kind,
				PercentRemaining: rw.PercentRemaining,
				ResetsAt:         rw.ResetsAt,
				ResetText:        rw.ResetText,
				Pace:             rw.Pace,
			}
			pq.Windows = append(pq.Windows, wq)
			winByID[wq.ID] = wq
		}

		if rp.QuotaSemantics != nil {
			for _, ea := range rp.QuotaSemantics.EffectiveAvailability {
				sa := state.ScopeAvailability{
					Scope:                     ea.Scope,
					Status:                    ea.Status,
					EffectivePercentRemaining: ea.EffectivePercentRemaining,
					BoundConflict:             parseBoundConflict(ea.BoundConflict),
					BoundedBy:                 ea.BoundedBy,
					LimitingWindowIDs:         ea.LimitingWindowIDs,
					Pace:                      ea.Pace,
					Runway:                    ea.Runway,
				}
				if ea.Selection != nil {
					sa.SpendPriority = ea.Selection.SpendPriority
				}
				sa.ResetsAt = resolveScopeResetsAt(sa, winByID)
				pq.Scopes = append(pq.Scopes, sa)
			}
		}

		// Synthesize a single scope from windows when quotaSemantics is absent (e.g. older payload).
		if len(pq.Scopes) == 0 && len(pq.Windows) > 0 {
			if synth := synthesizeScope(pq.Windows); synth != nil {
				pq.Scopes = []state.ScopeAvailability{*synth}
			}
		}

		out = append(out, pq)
	}
	return out, nil
}

func parseBoundConflict(raw json.RawMessage) *string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s == "" {
			return nil
		}
		return &s
	}
	return &trimmed
}

func resolveScopeResetsAt(sa state.ScopeAvailability, winByID map[string]state.WindowQuota) string {
	for _, id := range sa.LimitingWindowIDs {
		if w, ok := winByID[id]; ok && w.ResetsAt != "" {
			return w.ResetsAt
		}
	}
	for _, id := range sa.BoundedBy {
		if w, ok := winByID[id]; ok && w.ResetsAt != "" {
			return w.ResetsAt
		}
	}
	return ""
}

func synthesizeScope(windows []state.WindowQuota) *state.ScopeAvailability {
	var minRem *float64
	var limitID, resetsAt string
	for _, w := range windows {
		if w.PercentRemaining == nil {
			continue
		}
		if minRem == nil || *w.PercentRemaining < *minRem {
			v := *w.PercentRemaining
			minRem = &v
			limitID = w.ID
			resetsAt = w.ResetsAt
		}
	}
	if minRem == nil {
		return nil
	}
	return &state.ScopeAvailability{
		Scope:                     "all_models",
		Status:                    "known",
		EffectivePercentRemaining: minRem,
		LimitingWindowIDs:         []string{limitID},
		ResetsAt:                  resetsAt,
	}
}

// MergePreservingLastGood preserves last-known good windows and scopes when a refresh
// returns stale, rate_limited, or transient error states without usable readings.
// Missing or stale data is never coerced into 0%.
func MergePreservingLastGood(prev, next []state.ProviderQuota) []state.ProviderQuota {
	prevByID := make(map[string]state.ProviderQuota, len(prev))
	for _, p := range prev {
		prevByID[p.Provider] = p
	}
	seen := make(map[string]bool, len(next))
	out := make([]state.ProviderQuota, 0, len(next))

	for _, cur := range next {
		seen[cur.Provider] = true
		old, hadPrev := prevByID[cur.Provider]
		if hadPrev && shouldPreservePrevReadings(cur) && hasGoodReadings(old) {
			merged := old
			merged.Status = cur.Status
			merged.Stale = true
			merged.Error = cur.Error
			if cur.Plan != "" {
				merged.Plan = cur.Plan
			}
			out = append(out, merged)
			continue
		}
		out = append(out, cur)
	}

	// Keep previously known non-notSetUp providers if omitted in a partial failure.
	for _, old := range prev {
		if !seen[old.Provider] && hasGoodReadings(old) {
			preserved := old
			preserved.Stale = true
			out = append(out, preserved)
		}
	}
	return out
}

func shouldPreservePrevReadings(p state.ProviderQuota) bool {
	if p.Stale {
		return !hasGoodReadings(p)
	}
	switch p.Status {
	case "stale", "rate_limited", "error":
		return !hasGoodReadings(p)
	default:
		return false
	}
}

func hasGoodReadings(p state.ProviderQuota) bool {
	for _, s := range p.Scopes {
		if s.EffectivePercentRemaining != nil {
			return true
		}
	}
	for _, w := range p.Windows {
		if w.PercentRemaining != nil {
			return true
		}
	}
	return false
}

func defaultLabel(provider string) string {
	switch provider {
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	case "agy":
		return "Antigravity"
	case "google":
		return "Google API"
	case "cursor":
		return "Cursor"
	case "copilot":
		return "Copilot"
	case "grok":
		return "Grok"
	case "opencode":
		return "OpenCode"
	case "kimi":
		return "Kimi"
	case "zai":
		return "Z.AI"
	default:
		if len(provider) == 0 {
			return provider
		}
		return strings.ToUpper(provider[:1]) + provider[1:]
	}
}
