package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

type Snapshot struct {
	GeneratedAt     time.Time       `json:"generated_at"`
	RefreshedAt     time.Time       `json:"refreshed_at"`
	Providers       []ProviderQuota `json:"providers"`
	ActivePanes     []PaneBinding   `json:"active_panes"`
	ActiveProviders []string        `json:"active_providers"`
	TriggerBanner   *TriggerBanner  `json:"trigger_banner,omitempty"`
	LastError       string          `json:"last_error,omitempty"`
}

type ProviderQuota struct {
	Provider    string              `json:"provider"`
	Label       string              `json:"label,omitempty"`
	Plan        string              `json:"plan,omitempty"`
	Status      string              `json:"status"`
	Stale       bool                `json:"stale"`
	NotSetUp    bool                `json:"not_set_up,omitempty"`
	Error       string              `json:"error,omitempty"`
	RefreshedAt string              `json:"refreshed_at,omitempty"`
	Windows     []WindowQuota       `json:"windows,omitempty"`
	Scopes      []ScopeAvailability `json:"scopes,omitempty"`
}

type WindowQuota struct {
	ID               string    `json:"id"`
	Label            string    `json:"label"`
	Kind             string    `json:"kind,omitempty"`
	PercentRemaining *float64  `json:"percent_remaining,omitempty"`
	ResetsAt         string    `json:"resets_at,omitempty"`
	ResetText        string    `json:"reset_text,omitempty"`
	Pace             *PaceInfo `json:"pace,omitempty"`
}

type PaceInfo struct {
	Status               string  `json:"status"`
	ReservePercentPoints float64 `json:"reserve_percent_points"`
	BurnMultiple         float64 `json:"burn_multiple,omitempty"`
}

type ScopeAvailability struct {
	Scope                     string      `json:"scope"`
	Status                    string      `json:"status"`
	EffectivePercentRemaining *float64    `json:"effective_percent_remaining,omitempty"`
	BoundConflict             *string     `json:"bound_conflict,omitempty"`
	BoundedBy                 []string    `json:"bounded_by,omitempty"`
	LimitingWindowIDs         []string    `json:"limiting_window_ids,omitempty"`
	ResetsAt                  string      `json:"resets_at,omitempty"`
	Pace                      *ScopePace  `json:"pace,omitempty"`
	Runway                    *RunwayInfo `json:"runway,omitempty"`
	SpendPriority             *float64    `json:"spend_priority,omitempty"`
	Recent429                 bool        `json:"recent_429,omitempty"`
	DailyCapReached           bool        `json:"daily_cap_reached,omitempty"`
	Detail                    string      `json:"detail,omitempty"`
}

type ScopePace struct {
	Status                    string   `json:"status"`
	AheadWindowIDs            []string `json:"ahead_window_ids,omitempty"`
	WorstReservePercentPoints float64  `json:"worst_reserve_percent_points"`
	WorstReserveWindowID      string   `json:"worst_reserve_window_id,omitempty"`
}

type RunwayInfo struct {
	Status               string `json:"status"`
	UsableRunwaySeconds  *int64 `json:"usable_runway_seconds,omitempty"`
	ProjectedExhaustedAt string `json:"projected_exhausted_at,omitempty"`
	LimitingWindowID     string `json:"limiting_window_id,omitempty"`
	ProjectionConfidence string `json:"projection_confidence,omitempty"`
}

type PaneBinding struct {
	PaneID        string `json:"pane_id"`
	WorkspaceID   string `json:"workspace_id"`
	WorkspaceName string `json:"workspace_name,omitempty"`
	TabID         string `json:"tab_id"`
	TabLabel      string `json:"tab_label,omitempty"`
	PaneName      string `json:"pane_name,omitempty"`
	Agent         string `json:"agent"`
	Status        string `json:"status"`
	Title         string `json:"title,omitempty"`
	CWD           string `json:"cwd,omitempty"`
	Provider      string `json:"provider,omitempty"`
	Scope         string `json:"scope,omitempty"`
	ModelID       string `json:"model_id,omitempty"`
	Focused       bool   `json:"focused,omitempty"`
}

// DisplayLabel formats a human-readable "<workspace label>/<pane name>" identifier for toasts and UI.
func (p PaneBinding) DisplayLabel() string {
	ws := p.WorkspaceName
	if ws == "" {
		ws = p.WorkspaceID
	}
	pane := p.PaneName
	if pane == "" {
		pane = p.TabLabel
	}
	if pane == "" {
		pane = p.Title
	}
	if pane == "" {
		pane = p.PaneID
	}
	if ws != "" && pane != "" && ws != pane {
		return ws + "/" + pane
	}
	if pane != "" {
		return pane
	}
	return p.PaneID
}

type TriggerBanner struct {
	Provider         string    `json:"provider"`
	Scope            string    `json:"scope"`
	Reason           string    `json:"reason"`
	Tier             string    `json:"tier"`
	TriggeredAt      time.Time `json:"triggered_at"`
	AffectedPanes    []string  `json:"affected_panes,omitempty"`
	PercentRemaining *float64  `json:"percent_remaining,omitempty"`
}

type AlertState struct {
	Scopes          map[string]*ScopeAlertState `json:"scopes"`
	Snoozes         map[string]*SnoozeEntry     `json:"snoozes"`
	LastAutoPopupAt time.Time                   `json:"last_auto_popup_at,omitempty"`
}

type ScopeAlertState struct {
	LastRemaining       *float64     `json:"last_remaining,omitempty"`
	LastResetsAt        string       `json:"last_resets_at,omitempty"`
	LastProviderStatus  string       `json:"last_provider_status,omitempty"`
	FiredThresholds     map[int]bool `json:"fired_thresholds,omitempty"`
	FiredCritical       bool         `json:"fired_critical,omitempty"`
	FiredDepleted       bool         `json:"fired_depleted,omitempty"`
	FiredRunway         bool         `json:"fired_runway,omitempty"`
	TurnEndAcknowledged bool         `json:"turn_end_acknowledged,omitempty"`
}

type SnoozeEntry struct {
	Mode        string    `json:"mode"` // "1h" or "until_reset"
	Until       time.Time `json:"until,omitempty"`
	ResetAnchor string    `json:"reset_anchor,omitempty"`
}

type SplitState struct {
	TabPanes map[string]string `json:"tab_panes"`
}

func NewAlertState() *AlertState {
	return &AlertState{
		Scopes:  make(map[string]*ScopeAlertState),
		Snoozes: make(map[string]*SnoozeEntry),
	}
}

func NewSplitState() *SplitState {
	return &SplitState{
		TabPanes: make(map[string]string),
	}
}

func SnapshotPath(stateDir string) string   { return filepath.Join(stateDir, "snapshot.json") }
func AlertsPath(stateDir string) string     { return filepath.Join(stateDir, "alerts.json") }
func SplitPath(stateDir string) string      { return filepath.Join(stateDir, "split.json") }
func DaemonLockPath(stateDir string) string { return filepath.Join(stateDir, "daemon.lock") }
func PopupLockPath(stateDir string) string  { return filepath.Join(stateDir, "popup.lock") }
func ControlSockPath(stateDir string) string {
	return filepath.Join(stateDir, "daemon.sock")
}

func WriteAtomicJSON(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".tmp-*.json")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, path)
}

func ReadJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// FileLock holds an exclusive non-blocking flock on a state lock file.
type FileLock struct {
	file *os.File
}

func TryLockFile(path string) (*FileLock, bool, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, err
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	return &FileLock{file: f}, true, nil
}

func (l *FileLock) Unlock() {
	if l == nil || l.file == nil {
		return
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}

func IsLockHeld(path string) bool {
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}
