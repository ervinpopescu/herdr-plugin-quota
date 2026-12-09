package googleapi

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ervinpopescu/herdr-plugin-quota/internal/config"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/state"
)

const recent429Window = 10 * time.Minute

type Options struct {
	SessionDir string
	AuthPath   string
	Now        time.Time
}

// Collect scans today's UTC Pi sessions for Google API spend, request count, and recent 429s.
// Returns (nil, false) when disabled or when auto-detection finds no Google API key.
func Collect(cfg config.PiGoogleAPIConfig, opts Options) (*state.ProviderQuota, bool) {
	mode := strings.ToLower(strings.TrimSpace(cfg.Enabled))
	if mode == "false" || mode == "off" || mode == "0" {
		return nil, false
	}

	home, _ := os.UserHomeDir()
	authPath := opts.AuthPath
	if authPath == "" {
		authPath = filepath.Join(home, ".pi", "agent", "auth.json")
	}

	if mode != "true" {
		// "auto": enable only when GEMINI_API_KEY is set or auth.json has a non-empty google key.
		if strings.TrimSpace(os.Getenv("GEMINI_API_KEY")) == "" && !hasGoogleAuthKey(authPath) {
			return nil, false
		}
	}

	usdCap := cfg.DailyUSDCap
	if v := strings.TrimSpace(os.Getenv("GOOGLE_DAILY_USD")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			usdCap = f
		}
	}
	if usdCap <= 0 {
		usdCap = 50.0
	}

	rpdCap := cfg.DailyRPD
	if v := strings.TrimSpace(os.Getenv("GOOGLE_RPD")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			rpdCap = n
		}
	}
	if rpdCap <= 0 {
		rpdCap = 10000
	}

	sessionDir := opts.SessionDir
	if sessionDir == "" {
		if d := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_SESSION_DIR")); d != "" {
			sessionDir = d
		} else {
			sessionDir = filepath.Join(home, ".pi", "agent", "sessions")
		}
	}

	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	dayEnd := dayStart.Add(24 * time.Hour)
	cutoff429 := now.Add(-recent429Window)

	var totalUSD float64
	var totalReqs int
	var recent429 bool

	_ = filepath.WalkDir(sessionDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.ModTime().UTC().Before(dayStart) {
			return nil
		}
		usd, reqs, hit429 := scanSessionFile(path, dayStart, cutoff429)
		totalUSD += usd
		totalReqs += reqs
		if hit429 {
			recent429 = true
		}
		return nil
	})

	usdRemPct := clampPct((1.0 - totalUSD/usdCap) * 100.0)
	rpdRemPct := clampPct((1.0 - float64(totalReqs)/float64(rpdCap)) * 100.0)
	effRem := math.Min(usdRemPct, rpdRemPct)
	dailyCapReached := totalUSD >= usdCap || totalReqs >= rpdCap
	if recent429 || dailyCapReached {
		effRem = 0
	}
	effRem = math.Round(effRem*10) / 10

	resetsAt := dayEnd.Format(time.RFC3339)
	status := "fresh"
	var errText string
	var runway *state.RunwayInfo
	if recent429 {
		status = "rate_limited"
		errText = "recent 429 / RESOURCE_EXHAUSTED"
		zero := int64(0)
		runway = &state.RunwayInfo{
			Status:              "exhausted_now",
			UsableRunwaySeconds: &zero,
			LimitingWindowID:    "daily_budget",
		}
	} else if dailyCapReached {
		zero := int64(0)
		runway = &state.RunwayInfo{
			Status:              "exhausted_now",
			UsableRunwaySeconds: &zero,
			LimitingWindowID:    "daily_budget",
		}
	} else {
		runway = &state.RunwayInfo{
			Status: "through_reset",
		}
	}

	detail := fmt.Sprintf("$%.2f/$%.0f · %d/%d reqs", totalUSD, usdCap, totalReqs, rpdCap)
	if recent429 {
		detail += " · 429!"
	}

	usdRemCopy := math.Round(usdRemPct*10) / 10
	rpdRemCopy := math.Round(rpdRemPct*10) / 10
	effRemCopy := effRem

	return &state.ProviderQuota{
		Provider:    "google",
		Label:       "Google API",
		Plan:        "api",
		Status:      status,
		Stale:       false,
		Error:       errText,
		RefreshedAt: now.Format(time.RFC3339),
		Windows: []state.WindowQuota{
			{
				ID:               "daily_usd",
				Label:            fmt.Sprintf("$%.2f/$%.0f", totalUSD, usdCap),
				Kind:             "daily",
				PercentRemaining: &usdRemCopy,
				ResetsAt:         resetsAt,
			},
			{
				ID:               "daily_rpd",
				Label:            fmt.Sprintf("%d/%d req", totalReqs, rpdCap),
				Kind:             "daily",
				PercentRemaining: &rpdRemCopy,
				ResetsAt:         resetsAt,
			},
		},
		Scopes: []state.ScopeAvailability{
			{
				Scope:                     "daily_budget",
				Status:                    "known",
				EffectivePercentRemaining: &effRemCopy,
				BoundedBy:                 []string{"daily_usd", "daily_rpd"},
				LimitingWindowIDs:         []string{"daily_usd"},
				ResetsAt:                  resetsAt,
				Runway:                    runway,
				Recent429:                 recent429,
				DailyCapReached:           dailyCapReached,
				Detail:                    detail,
			},
		},
	}, true
}

func hasGoogleAuthKey(authPath string) bool {
	data, err := os.ReadFile(authPath)
	if err != nil {
		return false
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return false
	}
	raw, ok := root["google"]
	if !ok || raw == nil {
		return false
	}
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v) != ""
	case map[string]any:
		for _, k := range []string{"key", "apiKey", "api_key", "token", "access"} {
			if s, ok := v[k].(string); ok && strings.TrimSpace(s) != "" {
				return true
			}
		}
	}
	return false
}

type sessionLine struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Message   *struct {
		Role         string `json:"role"`
		Provider     string `json:"provider"`
		StopReason   string `json:"stopReason"`
		ErrorMessage string `json:"errorMessage"`
		Timestamp    int64  `json:"timestamp"`
		Usage        *struct {
			Cost *struct {
				Total float64 `json:"total"`
			} `json:"cost"`
		} `json:"usage"`
	} `json:"message"`
}

func scanSessionFile(path string, dayStart, cutoff429 time.Time) (usd float64, reqs int, recent429 bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if !bytes.Contains(line, []byte(`"google"`)) || !bytes.Contains(line, []byte(`"assistant"`)) {
			continue
		}
		var sl sessionLine
		if err := json.Unmarshal(line, &sl); err != nil {
			continue
		}
		if sl.Type != "message" || sl.Message == nil || sl.Message.Role != "assistant" || sl.Message.Provider != "google" {
			continue
		}
		ts := parseEntryTime(sl.Timestamp, sl.Message.Timestamp)
		if ts.IsZero() || ts.Before(dayStart) {
			continue
		}
		reqs++
		if sl.Message.Usage != nil && sl.Message.Usage.Cost != nil && sl.Message.Usage.Cost.Total > 0 {
			usd += sl.Message.Usage.Cost.Total
		}
		if !ts.Before(cutoff429) && is429Error(sl.Message.ErrorMessage, sl.Message.StopReason) {
			recent429 = true
		}
	}
	return usd, reqs, recent429
}

func parseEntryTime(iso string, ms int64) time.Time {
	if ms > 0 {
		return time.UnixMilli(ms).UTC()
	}
	if iso != "" {
		if t, err := time.Parse(time.RFC3339Nano, iso); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func is429Error(errMsg, stopReason string) bool {
	if errMsg == "" {
		return false
	}
	upper := strings.ToUpper(errMsg)
	return strings.Contains(upper, "429") || strings.Contains(upper, "RESOURCE_EXHAUSTED")
}

func clampPct(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}
