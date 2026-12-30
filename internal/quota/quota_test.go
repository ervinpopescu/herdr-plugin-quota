package quota

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ervinpopescu/herdr-plugin-quota/internal/state"
)

func TestDecodeSchemaV5MultiWindowAndScopes(t *testing.T) {
	payload := []byte(`{
		"generatedAt": "2026-12-09T10:10:56Z",
		"schemaVersion": 5,
		"providers": [
			{
				"provider": "claude",
				"plan": "pro",
				"windows": [
					{"id": "five_hour", "label": "session", "kind": "session", "percentRemaining": 47, "resetsAt": "2026-12-09T12:49:59Z"},
					{"id": "seven_day", "label": "week", "kind": "weekly", "percentRemaining": 14, "resetsAt": "2026-12-10T22:59:59Z"}
				],
				"state": {"status": "fresh", "stale": false, "refreshedAt": "2026-12-09T10:10:40Z"},
				"quotaSemantics": {
					"status": "known",
					"effectiveAvailability": [
						{
							"scope": "all_models",
							"status": "known",
							"effectivePercentRemaining": 14,
							"boundedBy": ["five_hour", "seven_day"],
							"limitingWindowIds": ["seven_day"],
							"pace": {"status": "ahead", "worstReservePercentPoints": -7.9, "worstReserveWindowId": "seven_day"},
							"runway": {"status": "projected_exhaustion", "usableRunwaySeconds": 7000, "projectionConfidence": "established"},
							"selection": {"status": "known", "spendPriority": -0.45}
						}
					]
				}
			},
			{
				"provider": "agy",
				"windows": [
					{"id": "gemini_weekly", "label": "Gemini weekly", "percentRemaining": 0, "resetsAt": "2026-12-13T09:58:31Z"},
					{"id": "claude_gpt_weekly", "label": "Claude/GPT weekly", "percentRemaining": 25, "resetsAt": "2026-12-10T08:21:07Z"}
				],
				"state": {"status": "fresh", "stale": false},
				"quotaSemantics": {
					"status": "known",
					"effectiveAvailability": [
						{
							"scope": "gemini",
							"status": "known",
							"effectivePercentRemaining": 0,
							"limitingWindowIds": ["gemini_weekly"],
							"boundConflict": "mixed_reset_windows"
						},
						{
							"scope": "claude_gpt",
							"status": "known",
							"effectivePercentRemaining": 25,
							"limitingWindowIds": ["claude_gpt_weekly"]
						}
					]
				}
			}
		]
	}`)

	got, err := Decode(payload)
	if err != nil {
		t.Fatalf("Decode failed: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 providers, got %d", len(got))
	}

	claude := got[0]
	if claude.Provider != "claude" || claude.Plan != "pro" || len(claude.Scopes) != 1 {
		t.Fatalf("unexpected claude decode: %+v", claude)
	}
	sc := claude.Scopes[0]
	if sc.EffectivePercentRemaining == nil || *sc.EffectivePercentRemaining != 14 {
		t.Fatalf("expected 14%% remaining, got %v", sc.EffectivePercentRemaining)
	}
	if sc.ResetsAt != "2026-12-10T22:59:59Z" {
		t.Fatalf("expected limiting window resetsAt, got %q", sc.ResetsAt)
	}
	if sc.SpendPriority == nil || *sc.SpendPriority != -0.45 {
		t.Fatalf("expected spendPriority -0.45, got %v", sc.SpendPriority)
	}

	agy := got[1]
	if len(agy.Scopes) != 2 {
		t.Fatalf("expected 2 agy scopes, got %d", len(agy.Scopes))
	}
	if agy.Scopes[0].BoundConflict == nil || *agy.Scopes[0].BoundConflict != "mixed_reset_windows" {
		t.Fatalf("expected boundConflict preserved, got %v", agy.Scopes[0].BoundConflict)
	}
}

func TestMergePreservingLastGood(t *testing.T) {
	rem42 := 42.0
	prev := []state.ProviderQuota{
		{
			Provider: "claude",
			Label:    "Claude",
			Status:   "fresh",
			Scopes: []state.ScopeAvailability{
				{Scope: "all_models", EffectivePercentRemaining: &rem42},
			},
		},
		{
			Provider: "codex",
			Label:    "Codex",
			Status:   "fresh",
			Scopes: []state.ScopeAvailability{
				{Scope: "all_models", EffectivePercentRemaining: &rem42},
			},
		},
	}

	// Next refresh returns claude as rate_limited with empty scopes, and omits codex.
	next := []state.ProviderQuota{
		{
			Provider: "claude",
			Label:    "Claude",
			Status:   "rate_limited",
			Error:    "429 from upstream",
			Scopes:   nil,
		},
	}

	merged := MergePreservingLastGood(prev, next)
	if len(merged) != 2 {
		t.Fatalf("expected 2 providers after merge, got %d", len(merged))
	}
	if merged[0].Provider != "claude" || !merged[0].Stale || merged[0].Status != "rate_limited" {
		t.Fatalf("expected claude stale+rate_limited, got %+v", merged[0])
	}
	if len(merged[0].Scopes) != 1 || *merged[0].Scopes[0].EffectivePercentRemaining != 42.0 {
		t.Fatalf("expected claude to preserve last good 42%% (not coerce to 0), got %+v", merged[0].Scopes)
	}
	if merged[1].Provider != "codex" || !merged[1].Stale {
		t.Fatalf("expected omitted codex preserved as stale, got %+v", merged[1])
	}
}

func TestResolveCommandMissingPrerequisite(t *testing.T) {
	t.Setenv("PATH", "")

	if _, _, err := ResolveCommand(""); !errors.Is(err, ErrMissingCommand) {
		t.Fatalf("expected ErrMissingCommand, got %v", err)
	} else if !strings.Contains(err.Error(), "quota-axi") || !strings.Contains(err.Error(), "npx") || !strings.Contains(err.Error(), "quota_axi_cmd") {
		t.Fatalf("error missing actionable guidance: %v", err)
	}

	missingPath := filepath.Join(t.TempDir(), "no-such-quota-axi")
	if _, _, err := ResolveCommand(missingPath); err == nil || !strings.Contains(err.Error(), "quota_axi_cmd") {
		t.Fatalf("expected missing quota_axi_cmd error, got %v", err)
	}

	exe := filepath.Join(t.TempDir(), "quota-axi")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin, args, err := ResolveCommand(exe + " --flag")
	if err != nil {
		t.Fatalf("unexpected error for explicit quota_axi_cmd: %v", err)
	}
	if bin != exe || len(args) != 1 || args[0] != "--flag" {
		t.Fatalf("got (%q, %v), want (%q, [--flag])", bin, args, exe)
	}
}
