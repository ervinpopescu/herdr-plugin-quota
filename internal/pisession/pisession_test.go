package pisession

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolvePathModelSwitchAndTruncatedTail(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "session.jsonl")
	content := strings.Join([]string{
		`{"type":"session","version":3}`,
		`{"type":"model_change","provider":"claude-bridge","modelId":"claude-opus-5-5"}`,
		`{"type":"message","message":{"role":"assistant","provider":"openai-codex","model":"gpt-6-luna"}}`,
		`{"type":"compaction","summary":"compacted"}`,
		`{"type":"model_change","provider":"antigravity","modelId":"claude-sonnet-4"}`,
		`{"type":"message","message":{"role":"assistant","provider":"broken-truncated`,
	}, "\n")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	r := NewResolver()
	res, ok := r.ResolvePath(p)
	if !ok {
		t.Fatalf("expected resolution to succeed")
	}
	if res.Provider != "agy" || res.Scope != "claude_gpt" || res.ModelID != "claude-sonnet-4" {
		t.Fatalf("unexpected resolved model: %+v", res)
	}

	// Cache hit on unchanged file.
	res2, ok2 := r.ResolvePath(p)
	if !ok2 || res2 != res {
		t.Fatalf("expected identical cached result, got %+v", res2)
	}

	// Update file with a switch to google -> cache must invalidate on size/mtime change.
	content2 := content + "\n" + `{"type":"model_change","provider":"google","modelId":"gemini-4-neon"}` + "\n"
	if err := os.WriteFile(p, []byte(content2), 0o600); err != nil {
		t.Fatal(err)
	}
	res3, ok3 := r.ResolvePath(p)
	if !ok3 || res3.Provider != "google" || res3.Scope != "daily_budget" {
		t.Fatalf("expected google/daily_budget after update, got %+v", res3)
	}
}

func TestResolvePathBoundedTailOver8MB(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "huge.jsonl")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	// Write an early model_change, then >8MB of padding, then a late model_change.
	_, _ = f.WriteString(`{"type":"model_change","provider":"claude-bridge","modelId":"claude-opus"}` + "\n")
	padLine := `{"type":"custom","data":"` + strings.Repeat("x", 4000) + `"}` + "\n"
	for i := 0; i < 2300; i++ { // ~9.2 MB
		_, _ = f.WriteString(padLine)
	}
	_, _ = f.WriteString(`{"type":"model_change","provider":"antigravity","modelId":"gemini-4-hydrogen"}` + "\n")
	f.Close()

	r := NewResolver()
	res, ok := r.ResolvePath(p)
	if !ok {
		t.Fatalf("expected resolution on >8MB file")
	}
	if res.Provider != "agy" || res.Scope != "gemini" {
		t.Fatalf("expected agy/gemini from tail, got %+v", res)
	}
}
