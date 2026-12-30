package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ervinpopescu/herdr-plugin-quota/internal/config"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/googleapi"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/herdr"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/pisession"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/quota"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/state"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/triggers"
)

const (
	pingInterval        = 30 * time.Second
	maxConsecutivePings = 3
	activeGraceWindow   = 5 * time.Minute
)

type QuotaFetcher func(ctx context.Context, cfg config.Config, maxAgeSec int) ([]state.ProviderQuota, error)

type Daemon struct {
	StateDir    string
	ConfigPath  string
	Client      *herdr.Client
	Fetcher      QuotaFetcher
	NowFunc      func() time.Time
	PingInterval time.Duration
	DisableExec  bool // for tests

	mu              sync.Mutex
	cfg             config.Config
	resolver        *pisession.Resolver
	snapshot        state.Snapshot
	alerts          *state.AlertState
	paneStatus      map[string]string // pane_id -> last agent_status
	focusedTabID    string
	lastActiveAt    time.Time
	binPath         string
	binMtime        time.Time
	refreshMu       sync.Mutex
	pendingTurnEnd  *turnEndHint
}

type turnEndHint struct {
	provider string
	scope    string
}

func New(stateDir, configPath string, client *herdr.Client) *Daemon {
	cfg, _ := config.Load(configPath)
	d := &Daemon{
		StateDir:   stateDir,
		ConfigPath: configPath,
		Client:     client,
		NowFunc:    time.Now,
		cfg:        cfg,
		resolver:   pisession.NewResolver(),
		alerts:     state.NewAlertState(),
		paneStatus: make(map[string]string),
	}
	d.Fetcher = d.defaultFetch
	if exe, err := os.Executable(); err == nil {
		d.binPath = exe
		if info, err := os.Stat(exe); err == nil {
			d.binMtime = info.ModTime()
		}
	}
	// Seed from existing state files if present.
	_ = state.ReadJSON(state.SnapshotPath(stateDir), &d.snapshot)
	var existingAlerts state.AlertState
	if err := state.ReadJSON(state.AlertsPath(stateDir), &existingAlerts); err == nil {
		if existingAlerts.Scopes == nil {
			existingAlerts.Scopes = make(map[string]*state.ScopeAlertState)
		}
		if existingAlerts.Snoozes == nil {
			existingAlerts.Snoozes = make(map[string]*state.SnoozeEntry)
		}
		d.alerts = &existingAlerts
	}
	return d
}

func (d *Daemon) now() time.Time {
	if d.NowFunc != nil {
		return d.NowFunc()
	}
	return time.Now()
}

func (d *Daemon) defaultFetch(ctx context.Context, cfg config.Config, maxAgeSec int) ([]state.ProviderQuota, error) {
	providers, err := quota.Fetch(ctx, cfg.QuotaAxiCmd, maxAgeSec, cfg.Providers)
	if gq, ok := googleapi.Collect(cfg.Extras.PiGoogleAPI, googleapi.Options{Now: d.now()}); ok && gq != nil {
		providers = append(providers, *gq)
	}
	return providers, err
}

// Run starts the single-instance daemon loop until context cancellation or 3 failed pings.
func (d *Daemon) Run(ctx context.Context) error {
	lock, acquired, err := state.TryLockFile(state.DaemonLockPath(d.StateDir))
	if err != nil {
		return err
	}
	if !acquired {
		return nil // another daemon instance is already running
	}
	defer lock.Unlock()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Start local control socket for forced refreshes from TUI / CLI actions.
	ctrlListener, err := d.startControlSocket(ctx)
	if err == nil {
		defer func() {
			ctrlListener.Close()
			_ = os.Remove(state.ControlSockPath(d.StateDir))
		}()
	}

	// Initial reconcile + poll.
	d.Refresh(ctx, false)

	debounceCh := make(chan struct{}, 1)
	go d.eventLoop(ctx, debounceCh)

	pi := d.PingInterval
	if pi <= 0 {
		pi = pingInterval
	}
	pingTicker := time.NewTicker(pi)
	defer pingTicker.Stop()

	pollTimer := time.NewTimer(d.nextPollInterval())
	defer pollTimer.Stop()

	var debounceTimer *time.Timer
	var debounceC <-chan time.Time
	failedPings := 0

	for {
		select {
		case <-ctx.Done():
			return nil

		case <-debounceCh:
			d.mu.Lock()
			debSec := d.cfg.DebounceSeconds
			d.mu.Unlock()
			if debSec <= 0 {
				debSec = 15
			}
			if debounceTimer == nil {
				debounceTimer = time.NewTimer(time.Duration(debSec) * time.Second)
				debounceC = debounceTimer.C
			} else {
				if !debounceTimer.Stop() {
					select {
					case <-debounceTimer.C:
					default:
					}
				}
				debounceTimer.Reset(time.Duration(debSec) * time.Second)
			}

		case <-debounceC:
			debounceC = nil
			debounceTimer = nil
			d.Refresh(ctx, false)
			pollTimer.Reset(d.nextPollInterval())

		case <-pollTimer.C:
			d.Refresh(ctx, false)
			pollTimer.Reset(d.nextPollInterval())

		case <-pingTicker.C:
			if d.shouldReexec() {
				lock.Unlock()
				_ = os.Remove(state.ControlSockPath(d.StateDir))
				if err := syscall.Exec(d.binPath, os.Args, os.Environ()); err == nil {
					return nil
				}
				// Re-acquire lock if exec failed.
				lock, _, _ = state.TryLockFile(state.DaemonLockPath(d.StateDir))
			}
			if err := d.Client.Ping(ctx); err != nil {
				failedPings++
				if failedPings >= maxConsecutivePings {
					return nil
				}
			} else {
				failedPings = 0
			}
		}
	}
}

func (d *Daemon) shouldReexec() bool {
	if d.DisableExec || d.binPath == "" || d.binMtime.IsZero() {
		return false
	}
	info, err := os.Stat(d.binPath)
	if err != nil {
		return false
	}
	return !info.ModTime().Equal(d.binMtime)
}

func (d *Daemon) nextPollInterval() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	activeDur := time.Duration(d.cfg.PollActiveSeconds) * time.Second
	idleDur := time.Duration(d.cfg.PollIdleSeconds) * time.Second
	if activeDur <= 0 {
		activeDur = 60 * time.Second
	}
	if idleDur <= 0 {
		idleDur = 300 * time.Second
	}
	for _, st := range d.paneStatus {
		if st == "working" {
			return activeDur
		}
	}
	if !d.lastActiveAt.IsZero() && d.now().Sub(d.lastActiveAt) <= activeGraceWindow {
		return activeDur
	}
	return idleDur
}

// Refresh fetches Herdr session state + quota data, evaluates triggers, and persists state atomically.
func (d *Daemon) Refresh(ctx context.Context, force bool) error {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()

	cfg, err := config.Load(d.ConfigPath)
	if err == nil {
		d.mu.Lock()
		d.cfg = cfg
		d.mu.Unlock()
	} else {
		d.mu.Lock()
		cfg = d.cfg
		d.mu.Unlock()
	}

	// Reload alerts.json in case the TUI updated snoozes.
	var diskAlerts state.AlertState
	if err := state.ReadJSON(state.AlertsPath(d.StateDir), &diskAlerts); err == nil {
		if diskAlerts.Scopes == nil {
			diskAlerts.Scopes = make(map[string]*state.ScopeAlertState)
		}
		if diskAlerts.Snoozes == nil {
			diskAlerts.Snoozes = make(map[string]*state.SnoozeEntry)
		}
		d.mu.Lock()
		d.alerts = &diskAlerts
		d.mu.Unlock()
	}

	panes, focusedTab, err := d.reconcilePanes(ctx)
	if err != nil {
		// Keep previous pane list if snapshot fails transiently.
		d.mu.Lock()
		panes = d.snapshot.ActivePanes
		focusedTab = d.focusedTabID
		d.mu.Unlock()
	}

	maxAge := cfg.PollActiveSeconds
	if force {
		maxAge = 0
	}
	nextProviders, fetchErr := d.Fetcher(ctx, cfg, maxAge)

	d.mu.Lock()
	prevProviders := d.snapshot.Providers
	prevBanner := d.snapshot.TriggerBanner
	prevRefreshedAt := d.snapshot.RefreshedAt
	turnEnd := d.pendingTurnEnd
	d.pendingTurnEnd = nil
	d.mu.Unlock()

	if fetchErr != nil && len(nextProviders) == 0 && len(prevProviders) == 0 {
		// Avoid creating an empty snapshot.json when no data exists yet.
		return fetchErr
	}

	var merged []state.ProviderQuota
	if fetchErr != nil && len(nextProviders) == 0 {
		merged = markAllStale(prevProviders)
	} else {
		merged = quota.MergePreservingLastGood(prevProviders, nextProviders)
	}

	activeSet := computeActiveProviders(panes, cfg.Triggers.PinnedProviders)
	activeList := sortedKeys(activeSet)

	splitVisible := d.isSplitVisibleInTab(ctx, focusedTab)

	ectx := triggers.EvalContext{
		Now:                 d.now(),
		ActiveProviders:     activeSet,
		ActivePanes:         panes,
		SplitVisibleInFocus: splitVisible,
	}
	if turnEnd != nil {
		ectx.TurnEndProvider = turnEnd.provider
		ectx.TurnEndScope = turnEnd.scope
	}

	d.mu.Lock()
	actions := triggers.Evaluate(cfg.Triggers, merged, d.alerts, ectx)
	alertsCopy := d.alerts
	d.mu.Unlock()

	banner := prevBanner
	for _, act := range actions {
		if act.Kind == triggers.ActionPopup || (act.Kind == triggers.ActionToast && splitVisible && (act.IsDepletion || strings.Contains(act.Reason, "critical"))) {
			banner = &state.TriggerBanner{
				Provider:         act.Provider,
				Scope:            act.Scope,
				Reason:           act.Reason,
				Tier:             string(act.Kind),
				TriggeredAt:      d.now(),
				AffectedPanes:    act.AffectedPanes,
				PercentRemaining: act.PercentRemaining,
			}
		}
	}

	now := d.now()
	refreshedAt := now
	if fetchErr != nil && len(nextProviders) == 0 && !prevRefreshedAt.IsZero() {
		refreshedAt = prevRefreshedAt
	}
	snap := state.Snapshot{
		GeneratedAt:     now,
		RefreshedAt:     refreshedAt,
		Providers:       merged,
		ActivePanes:     panes,
		ActiveProviders: activeList,
		TriggerBanner:   banner,
	}
	if fetchErr != nil {
		snap.LastError = fetchErr.Error()
	}

	d.mu.Lock()
	d.snapshot = snap
	d.mu.Unlock()

	_ = state.WriteAtomicJSON(state.SnapshotPath(d.StateDir), snap)
	_ = state.WriteAtomicJSON(state.AlertsPath(d.StateDir), alertsCopy)

	for _, act := range actions {
		d.dispatchAction(ctx, cfg, act)
	}

	return fetchErr
}

func (d *Daemon) dispatchAction(ctx context.Context, cfg config.Config, act triggers.Action) {
	switch act.Kind {
	case triggers.ActionToast:
		_ = d.Client.NotificationShow(ctx, herdr.NotificationParams{
			Title: act.Title,
			Body:  act.Body,
			Sound: cfg.Triggers.ToastSound,
		})
	case triggers.ActionPopup:
		// If our popup is already open, snapshot.json was already updated in place.
		if state.IsLockHeld(state.PopupLockPath(d.StateDir)) {
			return
		}
		_, err := d.Client.PluginPaneOpen(ctx, herdr.PluginPaneOpenParams{
			PluginID:   config.PluginID,
			Entrypoint: "popup",
			Placement:  "popup",
			Env: map[string]string{
				"HERDR_QUOTA_TRIGGER_REASON": act.Reason,
			},
		})
		if err != nil && herdr.IsUIBusy(err) {
			// Fall back immediately to a non-blocking Herdr toast.
			_ = d.Client.NotificationShow(ctx, herdr.NotificationParams{
				Title: act.Title,
				Body:  act.Body,
				Sound: "request",
			})
		}
	}
}

func (d *Daemon) reconcilePanes(ctx context.Context) ([]state.PaneBinding, string, error) {
	ss, err := d.Client.SessionSnapshot(ctx)
	if err != nil {
		return nil, "", err
	}

	wsLabelByID := make(map[string]string, len(ss.Workspaces))
	for _, w := range ss.Workspaces {
		label := w.Label
		if label == "" {
			label = w.Name
		}
		if label != "" {
			wsLabelByID[w.WorkspaceID] = label
		}
	}
	tabLabelByID := make(map[string]string, len(ss.Tabs))
	for _, t := range ss.Tabs {
		if t.Label != "" {
			tabLabelByID[t.TabID] = t.Label
		}
	}

	bindings := make([]state.PaneBinding, 0, len(ss.Panes))
	newStatus := make(map[string]string)
	now := d.now()

	for _, p := range ss.Panes {
		if p.Agent == "" {
			continue
		}
		newStatus[p.PaneID] = p.AgentStatus
		if p.AgentStatus == "working" {
			d.mu.Lock()
			d.lastActiveAt = now
			d.mu.Unlock()
		}
		prov, scope, modelID := d.resolvePaneProvider(p)
		title := p.TerminalTitleStripped
		if title == "" {
			title = p.TerminalTitle
		}
		paneName := p.Label
		if paneName == "" {
			paneName = p.Name
		}
		bindings = append(bindings, state.PaneBinding{
			PaneID:        p.PaneID,
			WorkspaceID:   p.WorkspaceID,
			WorkspaceName: wsLabelByID[p.WorkspaceID],
			TabID:         p.TabID,
			TabLabel:      tabLabelByID[p.TabID],
			PaneName:      paneName,
			Agent:         p.Agent,
			Status:        p.AgentStatus,
			Title:         title,
			CWD:           p.CWD,
			Provider:      prov,
			Scope:         scope,
			ModelID:       modelID,
			Focused:       p.Focused,
		})
	}

	d.mu.Lock()
	d.paneStatus = newStatus
	d.focusedTabID = ss.FocusedTabID
	d.mu.Unlock()

	return bindings, ss.FocusedTabID, nil
}

func (d *Daemon) resolvePaneProvider(p herdr.PaneInfo) (provider, scope, modelID string) {
	if prov, sc, ok := pisession.MapSingleProviderAgent(p.Agent); ok {
		return prov, sc, ""
	}
	if pisession.IsMultiProviderAgent(p.Agent) && p.AgentSession != nil && p.AgentSession.Kind == "path" {
		if res, ok := d.resolver.ResolvePath(p.AgentSession.Value); ok {
			return res.Provider, res.Scope, res.ModelID
		}
	}
	return "", "", ""
}

func (d *Daemon) isSplitVisibleInTab(ctx context.Context, focusedTabID string) bool {
	if focusedTabID == "" {
		return false
	}
	var splitState state.SplitState
	if err := state.ReadJSON(state.SplitPath(d.StateDir), &splitState); err != nil {
		return false
	}
	paneID := splitState.TabPanes[focusedTabID]
	if paneID == "" {
		return false
	}
	_, err := d.Client.PaneGet(ctx, paneID)
	return err == nil
}

func (d *Daemon) eventLoop(ctx context.Context, debounceCh chan<- struct{}) {
	backoff := 500 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return
		}
		subs := d.buildSubscriptions()
		stream, err := d.Client.Subscribe(ctx, subs)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
				if backoff < 10*time.Second {
					backoff *= 2
				}
				continue
			}
		}
		backoff = 500 * time.Millisecond

		resubscribe := false
		for !resubscribe {
			ev, err := stream.Next(ctx)
			if err != nil {
				_ = stream.Close()
				if ctx.Err() != nil {
					return
				}
				// Reconcile state on events_lost or EOF before re-subscribing.
				_, _, _ = d.reconcilePanes(ctx)
				break
			}
			resubscribe = d.handleEvent(ev, debounceCh)
		}
		_ = stream.Close()
	}
}

func (d *Daemon) buildSubscriptions() []herdr.Subscription {
	subs := []herdr.Subscription{
		{Type: "pane.agent_detected"},
		{Type: "pane.closed"},
		{Type: "pane.focused"},
		{Type: "workspace.focused"},
		{Type: "tab.focused"},
	}
	d.mu.Lock()
	for paneID := range d.paneStatus {
		subs = append(subs, herdr.Subscription{
			Type:   "pane.agent_status_changed",
			PaneID: paneID,
		})
	}
	d.mu.Unlock()
	return subs
}

func (d *Daemon) handleEvent(ev *herdr.Event, debounceCh chan<- struct{}) (needResubscribe bool) {
	if ev == nil {
		return false
	}
	switch ev.Type {
	case "pane.agent_detected":
		d.mu.Lock()
		if ev.PaneID != "" {
			d.paneStatus[ev.PaneID] = ev.AgentStatus
			d.lastActiveAt = d.now()
		}
		d.mu.Unlock()
		signalNonBlocking(debounceCh)
		return true // re-subscribe to include pane.agent_status_changed for new pane

	case "pane.closed":
		d.mu.Lock()
		_, existed := d.paneStatus[ev.PaneID]
		delete(d.paneStatus, ev.PaneID)
		d.mu.Unlock()
		return existed

	case "pane.agent_status_changed":
		d.mu.Lock()
		prev := d.paneStatus[ev.PaneID]
		if ev.PaneID != "" {
			d.paneStatus[ev.PaneID] = ev.AgentStatus
		}
		if ev.AgentStatus == "working" {
			d.lastActiveAt = d.now()
		}
		turnedIdle := (prev == "working" || ev.PrevStatus == "working") &&
			(ev.AgentStatus == "idle" || ev.AgentStatus == "done" || ev.AgentStatus == "blocked")
		if turnedIdle {
			d.lastActiveAt = d.now()
			for _, pb := range d.snapshot.ActivePanes {
				if pb.PaneID == ev.PaneID && pb.Provider != "" {
					d.pendingTurnEnd = &turnEndHint{provider: pb.Provider, scope: pb.Scope}
					break
				}
			}
		}
		d.mu.Unlock()
		if turnedIdle {
			signalNonBlocking(debounceCh)
		}

	case "tab.focused":
		if ev.TabID != "" {
			d.mu.Lock()
			d.focusedTabID = ev.TabID
			d.mu.Unlock()
		}
	case "pane.focused":
		if ev.TabID != "" {
			d.mu.Lock()
			d.focusedTabID = ev.TabID
			d.mu.Unlock()
		}
	}
	return false
}

func (d *Daemon) startControlSocket(ctx context.Context) (net.Listener, error) {
	sockPath := state.ControlSockPath(d.StateDir)
	_ = os.Remove(sockPath)
	if err := os.MkdirAll(d.StateDir, 0o700); err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(sockPath, 0o600)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go d.handleControlConn(ctx, conn)
		}
	}()
	return ln, nil
}

func (d *Daemon) handleControlConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(45 * time.Second))
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return
	}
	var req struct {
		Cmd string `json:"cmd"`
	}
	if err := json.Unmarshal(line, &req); err != nil {
		return
	}
	switch req.Cmd {
	case "refresh":
		err := d.Refresh(ctx, true)
		resp := map[string]any{"ok": err == nil}
		if err != nil {
			resp["error"] = err.Error()
		}
		b, _ := json.Marshal(resp)
		_, _ = conn.Write(append(b, '\n'))
	case "ping":
		_, _ = conn.Write([]byte(`{"ok":true}` + "\n"))
	}
}

// RequestRefresh asks the running daemon over its local control socket to run a forced refresh.
func RequestRefresh(stateDir string) error {
	sockPath := state.ControlSockPath(stateDir)
	conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(35 * time.Second))
	if _, err := conn.Write([]byte(`{"cmd":"refresh"}` + "\n")); err != nil {
		return err
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return err
	}
	var resp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		return err
	}
	if !resp.OK && resp.Error != "" {
		return errors.New(resp.Error)
	}
	return nil
}

func computeActiveProviders(panes []state.PaneBinding, pinned []string) map[string]bool {
	set := make(map[string]bool)
	for _, p := range panes {
		if p.Provider != "" {
			set[p.Provider] = true
		}
	}
	for _, p := range pinned {
		if p = strings.TrimSpace(p); p != "" {
			set[p] = true
		}
	}
	return set
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func markAllStale(prev []state.ProviderQuota) []state.ProviderQuota {
	out := make([]state.ProviderQuota, len(prev))
	for i, p := range prev {
		p.Stale = true
		out[i] = p
	}
	return out
}

func signalNonBlocking(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// InjectSnapshotForTest allows tests to seed the daemon's last snapshot.
func (d *Daemon) InjectSnapshotForTest(snap state.Snapshot) {
	d.mu.Lock()
	d.snapshot = snap
	d.mu.Unlock()
}

// Snapshot returns a copy of the daemon's current snapshot.
func (d *Daemon) Snapshot() state.Snapshot {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.snapshot
}

func FormatDaemonError(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf("daemon: %v", err)
}
