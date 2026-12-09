package pisession

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

const MaxTailBytes = 8 * 1024 * 1024 // 8 MiB bounded read

type ResolvedModel struct {
	Provider string
	Scope    string
	ModelID  string
}

type cacheEntry struct {
	mtime time.Time
	size  int64
	res   ResolvedModel
	ok    bool
}

// Resolver caches active provider/scope resolutions from Pi/OMP JSONL v3 transcripts.
type Resolver struct {
	mu    sync.Mutex
	cache map[string]cacheEntry
}

func NewResolver() *Resolver {
	return &Resolver{
		cache: make(map[string]cacheEntry),
	}
}

// MapSingleProviderAgent maps single-provider Herdr agent kinds directly to (provider, scope).
func MapSingleProviderAgent(agent string) (provider, scope string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(agent)) {
	case "claude", "claude-code", "claude_code":
		return "claude", "all_models", true
	case "codex":
		return "codex", "all_models", true
	case "agy", "antigravity":
		return "agy", "gemini", true
	case "cursor", "cursor-agent":
		return "cursor", "all_models", true
	case "grok":
		return "grok", "all_models", true
	case "opencode":
		return "opencode", "all_models", true
	case "devin":
		return "devin", "all_models", true
	case "muse":
		return "muse", "all_models", true
	case "mimo":
		return "mimo", "all_models", true
	case "copilot", "github-copilot":
		return "copilot", "all_models", true
	default:
		return "", "", false
	}
}

// IsMultiProviderAgent reports whether the Herdr agent requires transcript inspection.
func IsMultiProviderAgent(agent string) bool {
	switch strings.ToLower(strings.TrimSpace(agent)) {
	case "pi", "omp":
		return true
	default:
		return false
	}
}

// MapPiProviderModel maps Pi JSONL provider + modelId to normalized (quotaProvider, scope).
func MapPiProviderModel(piProvider, modelID string) (provider, scope string) {
	p := strings.ToLower(strings.TrimSpace(piProvider))
	m := strings.ToLower(strings.TrimSpace(modelID))
	switch p {
	case "claude-bridge", "anthropic":
		return "claude", "all_models"
	case "openai-codex", "codex":
		return "codex", "all_models"
	case "antigravity", "agy":
		if strings.Contains(m, "claude") || strings.Contains(m, "gpt") || strings.Contains(m, "o1") || strings.Contains(m, "o3") || strings.Contains(m, "o4") {
			return "agy", "claude_gpt"
		}
		return "agy", "gemini"
	case "google", "gemini":
		return "google", "daily_budget"
	case "xai", "grok":
		return "grok", "all_models"
	case "deepseek":
		return "deepseek", "all_models"
	case "openrouter":
		return "openrouter", "all_models"
	case "kimi-coding", "kimi":
		return "kimi", "all_models"
	case "zai", "z.ai":
		return "zai", "all_models"
	case "minimax":
		return "minimax", "all_models"
	default:
		if p == "" {
			return "", ""
		}
		return p, "all_models"
	}
}

// ResolvePath extracts the latest active provider/model from a Pi JSONL v3 transcript,
// caching by (path, mtime, size) and bounding reads to MaxTailBytes.
func (r *Resolver) ResolvePath(path string) (ResolvedModel, bool) {
	if path == "" {
		return ResolvedModel{}, false
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return ResolvedModel{}, false
	}

	r.mu.Lock()
	if ent, ok := r.cache[path]; ok && ent.mtime.Equal(info.ModTime()) && ent.size == info.Size() {
		r.mu.Unlock()
		return ent.res, ent.ok
	}
	r.mu.Unlock()

	res, ok := readTailModel(path, info.Size())

	r.mu.Lock()
	r.cache[path] = cacheEntry{
		mtime: info.ModTime(),
		size:  info.Size(),
		res:   res,
		ok:    ok,
	}
	r.mu.Unlock()
	return res, ok
}

type transcriptEntry struct {
	Type     string `json:"type"`
	Provider string `json:"provider"`
	ModelID  string `json:"modelId"`
	Message  *struct {
		Role     string `json:"role"`
		Provider string `json:"provider"`
		Model    string `json:"model"`
		ModelID  string `json:"modelId"`
	} `json:"message"`
}

func readTailModel(path string, size int64) (ResolvedModel, bool) {
	f, err := os.Open(path)
	if err != nil {
		return ResolvedModel{}, false
	}
	defer f.Close()

	truncatedStart := false
	if size > MaxTailBytes {
		if _, err := f.Seek(size-MaxTailBytes, io.SeekStart); err != nil {
			return ResolvedModel{}, false
		}
		truncatedStart = true
	}

	data, err := io.ReadAll(io.LimitReader(f, MaxTailBytes))
	if err != nil {
		return ResolvedModel{}, false
	}
	if truncatedStart {
		// Drop partial first line when seeking mid-file.
		if idx := bytes.IndexByte(data, '\n'); idx >= 0 {
			data = data[idx+1:]
		} else {
			return ResolvedModel{}, false
		}
	}

	var latestProvider, latestModel string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	// Allow long JSONL lines (e.g. tool outputs) up to MaxTailBytes.
	scanner.Buffer(make([]byte, 64*1024), MaxTailBytes)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		// Fast-path filter before JSON unmarshal to keep scanning fast on huge sessions.
		if !bytes.Contains(line, []byte(`"model_change"`)) && !bytes.Contains(line, []byte(`"assistant"`)) {
			continue
		}
		var ent transcriptEntry
		if err := json.Unmarshal(line, &ent); err != nil {
			// Tolerate truncated trailing JSON lines.
			continue
		}
		switch ent.Type {
		case "model_change":
			if ent.Provider != "" {
				latestProvider = ent.Provider
				latestModel = ent.ModelID
			}
		case "message":
			if ent.Message != nil && ent.Message.Role == "assistant" && ent.Message.Provider != "" {
				latestProvider = ent.Message.Provider
				if ent.Message.Model != "" {
					latestModel = ent.Message.Model
				} else if ent.Message.ModelID != "" {
					latestModel = ent.Message.ModelID
				}
			}
		}
	}

	if latestProvider == "" {
		return ResolvedModel{}, false
	}
	prov, scope := MapPiProviderModel(latestProvider, latestModel)
	if prov == "" {
		return ResolvedModel{}, false
	}
	return ResolvedModel{
		Provider: prov,
		Scope:    scope,
		ModelID:  latestModel,
	}, true
}
