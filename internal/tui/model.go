package tui

import (
	"context"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/ervinpopescu/herdr-plugin-quota/internal/config"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/daemon"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/herdr"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/state"
)

type Mode string

const (
	ModePopup Mode = "popup"
	ModeSplit Mode = "split"
)

type SortOrder int

const (
	SortActiveFirst SortOrder = iota
	SortLowestHeadroom
	SortDefault
)

type Actions interface {
	FocusPane(paneID string) error
	OpenSplit() error
	CloseSplit() error
	Refresh() error
}

type DefaultActions struct {
	Client   *herdr.Client
	StateDir string
	Cfg      config.Config
}

func (a *DefaultActions) FocusPane(paneID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return a.Client.AgentFocus(ctx, paneID)
}

func (a *DefaultActions) OpenSplit() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	focus := false
	ss, _ := a.Client.SessionSnapshot(ctx)
	targetPane := os.Getenv("HERDR_PANE_ID")
	tabID := os.Getenv("HERDR_TAB_ID")
	if ss != nil {
		if targetPane == "" {
			targetPane = ss.FocusedPaneID
		}
		if tabID == "" {
			tabID = ss.FocusedTabID
		}
	}
	paneID, err := a.Client.PluginPaneOpen(ctx, herdr.PluginPaneOpenParams{
		PluginID:     config.PluginID,
		Entrypoint:   "split",
		Placement:    "split",
		TargetPaneID: targetPane,
		Direction:    a.Cfg.UI.SplitDirection,
		Focus:        &focus,
	})
	if err != nil {
		return err
	}
	if paneID != "" && tabID != "" {
		var sp state.SplitState
		if err := state.ReadJSON(state.SplitPath(a.StateDir), &sp); err != nil || sp.TabPanes == nil {
			sp = *state.NewSplitState()
		}
		sp.TabPanes[tabID] = paneID
		_ = state.WriteAtomicJSON(state.SplitPath(a.StateDir), sp)
	}
	return nil
}

func (a *DefaultActions) CloseSplit() error {
	paneID := os.Getenv("HERDR_PANE_ID")
	if paneID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return a.Client.PluginPaneClose(ctx, paneID)
}

func (a *DefaultActions) Refresh() error {
	return daemon.RequestRefresh(a.StateDir)
}

type rowItem struct {
	isPane   bool
	provider string
	pane     state.PaneBinding
}

type tickMsg time.Time
type refreshDoneMsg struct{ err error }

type Model struct {
	Mode          Mode
	StateDir      string
	Cfg           config.Config
	Actions       Actions
	TriggerReason string
	NowFunc       func() time.Time

	startedAt     time.Time
	graceUntil    time.Time
	width         int
	height        int
	snapshot      state.Snapshot
	snapshotMtime time.Time
	alerts        *state.AlertState
	rows          []rowItem
	cursor        int
	activeOnly    bool
	sortOrder     SortOrder
	refreshing    bool
	statusMsg     string
}

func NewModel(mode Mode, stateDir string, cfg config.Config, actions Actions, triggerReason string) Model {
	now := time.Now()
	m := Model{
		Mode:          mode,
		StateDir:      stateDir,
		Cfg:           cfg,
		Actions:       actions,
		TriggerReason: triggerReason,
		NowFunc:       time.Now,
		startedAt:     now,
		width:         80,
		height:        24,
		alerts:        state.NewAlertState(),
	}
	if mode == ModePopup && triggerReason != "" && cfg.Triggers.InputGraceMs > 0 {
		m.graceUntil = now.Add(time.Duration(cfg.Triggers.InputGraceMs) * time.Millisecond)
	}
	m.reloadFromDisk(true)
	return m
}

func (m *Model) now() time.Time {
	if m.NowFunc != nil {
		return m.NowFunc()
	}
	return time.Now()
}

func (m Model) Init() tea.Cmd {
	return tickEverySecond()
}

func tickEverySecond() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

func (m *Model) reloadFromDisk(force bool) {
	snapPath := state.SnapshotPath(m.StateDir)
	if info, err := os.Stat(snapPath); err == nil {
		if force || !info.ModTime().Equal(m.snapshotMtime) {
			var snap state.Snapshot
			if err := state.ReadJSON(snapPath, &snap); err == nil {
				m.snapshot = snap
				m.snapshotMtime = info.ModTime()
			}
		}
	}
	var al state.AlertState
	if err := state.ReadJSON(state.AlertsPath(m.StateDir), &al); err == nil {
		if al.Scopes == nil {
			al.Scopes = make(map[string]*state.ScopeAlertState)
		}
		if al.Snoozes == nil {
			al.Snoozes = make(map[string]*state.SnoozeEntry)
		}
		m.alerts = &al
	}
	m.rebuildRows()
}

func (m *Model) visibleProviders() []state.ProviderQuota {
	activeSet := make(map[string]bool, len(m.snapshot.ActiveProviders))
	for _, p := range m.snapshot.ActiveProviders {
		activeSet[p] = true
	}

	var list []state.ProviderQuota
	for _, p := range m.snapshot.Providers {
		if p.NotSetUp && !activeSet[p.Provider] {
			continue
		}
		if m.activeOnly && !activeSet[p.Provider] {
			continue
		}
		list = append(list, p)
	}

	switch m.sortOrder {
	case SortActiveFirst:
		sort.SliceStable(list, func(i, j int) bool {
			ai, aj := activeSet[list[i].Provider], activeSet[list[j].Provider]
			if ai != aj {
				return ai
			}
			return minRemaining(list[i]) < minRemaining(list[j])
		})
	case SortLowestHeadroom:
		sort.SliceStable(list, func(i, j int) bool {
			return minRemaining(list[i]) < minRemaining(list[j])
		})
	case SortDefault:
		// preserve collector order
	}
	return list
}

func (m *Model) rebuildRows() {
	provs := m.visibleProviders()
	panesByProv := make(map[string][]state.PaneBinding)
	for _, pb := range m.snapshot.ActivePanes {
		if pb.Provider != "" {
			panesByProv[pb.Provider] = append(panesByProv[pb.Provider], pb)
		}
	}

	var rows []rowItem
	for _, p := range provs {
		rows = append(rows, rowItem{provider: p.Provider})
		for _, pb := range panesByProv[p.Provider] {
			rows = append(rows, rowItem{isPane: true, provider: p.Provider, pane: pb})
		}
	}
	m.rows = rows
	if m.cursor >= len(m.rows) {
		m.cursor = max(0, len(m.rows)-1)
	}
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil

	case tickMsg:
		m.reloadFromDisk(false)
		return m, tickEverySecond()

	case refreshDoneMsg:
		m.refreshing = false
		if msg.err != nil {
			m.statusMsg = "refresh failed: " + msg.err.Error()
		} else {
			m.statusMsg = "refreshed"
			m.reloadFromDisk(true)
		}
		return m, nil

	case tea.KeyMsg:
		// Input-ignore grace window for auto-opened popups so mid-sentence typing
		// does not accidentally dismiss or trigger actions.
		if !m.graceUntil.IsZero() && m.now().Before(m.graceUntil) {
			return m, nil
		}

		switch msg.String() {
		case "ctrl+c", "q", "esc":
			if m.Mode == ModeSplit && m.Actions != nil {
				_ = m.Actions.CloseSplit()
			}
			return m, tea.Quit

		case "j", "down":
			if len(m.rows) > 0 && m.cursor < len(m.rows)-1 {
				m.cursor++
			}
			return m, nil

		case "k", "up":
			if m.cursor > 0 {
				m.cursor--
			}
			return m, nil

		case "enter":
			if m.cursor >= 0 && m.cursor < len(m.rows) {
				row := m.rows[m.cursor]
				targetPane := ""
				if row.isPane {
					targetPane = row.pane.PaneID
				} else {
					for _, pb := range m.snapshot.ActivePanes {
						if pb.Provider == row.provider {
							targetPane = pb.PaneID
							break
						}
					}
				}
				if targetPane != "" && m.Actions != nil {
					if err := m.Actions.FocusPane(targetPane); err != nil {
						m.statusMsg = "focus failed: " + err.Error()
						return m, nil
					}
					if m.Mode == ModePopup {
						return m, tea.Quit
					}
					m.statusMsg = "focused " + targetPane
				}
			}
			return m, nil

		case "s":
			if m.cursor >= 0 && m.cursor < len(m.rows) {
				prov := m.rows[m.cursor].provider
				m.cycleSnooze(prov)
			}
			return m, nil

		case "p":
			if m.Mode == ModePopup {
				if m.Actions != nil {
					_ = m.Actions.OpenSplit()
				}
				return m, tea.Quit
			}
			if m.Mode == ModeSplit {
				if m.Actions != nil {
					_ = m.Actions.CloseSplit()
				}
				return m, tea.Quit
			}
			return m, nil

		case "r":
			if !m.refreshing && m.Actions != nil {
				m.refreshing = true
				m.statusMsg = "refreshing..."
				actions := m.Actions
				return m, func() tea.Msg {
					return refreshDoneMsg{err: actions.Refresh()}
				}
			}
			return m, nil

		case "a":
			m.activeOnly = !m.activeOnly
			m.rebuildRows()
			return m, nil

		case "o":
			m.sortOrder = (m.sortOrder + 1) % 3
			m.rebuildRows()
			return m, nil
		}
	}
	return m, nil
}

func (m *Model) cycleSnooze(provider string) {
	if m.alerts == nil {
		m.alerts = state.NewAlertState()
	}
	if m.alerts.Snoozes == nil {
		m.alerts.Snoozes = make(map[string]*state.SnoozeEntry)
	}
	cur := m.alerts.Snoozes[provider]
	now := m.now()
	switch {
	case cur == nil:
		m.alerts.Snoozes[provider] = &state.SnoozeEntry{
			Mode:  "1h",
			Until: now.Add(time.Hour),
		}
		m.statusMsg = fmt.Sprintf("snoozed %s for 1h", provider)
	case cur.Mode == "1h":
		resetAnchor := m.providerResetAnchor(provider)
		until := now.Add(24 * time.Hour)
		if t, err := time.Parse(time.RFC3339, resetAnchor); err == nil {
			until = t
		}
		m.alerts.Snoozes[provider] = &state.SnoozeEntry{
			Mode:        "until_reset",
			Until:       until,
			ResetAnchor: resetAnchor,
		}
		m.statusMsg = fmt.Sprintf("snoozed %s until reset", provider)
	default:
		delete(m.alerts.Snoozes, provider)
		m.statusMsg = fmt.Sprintf("cleared snooze for %s", provider)
	}
	_ = state.WriteAtomicJSON(state.AlertsPath(m.StateDir), m.alerts)
}

func (m *Model) providerResetAnchor(provider string) string {
	for _, p := range m.snapshot.Providers {
		if p.Provider != provider {
			continue
		}
		for _, sc := range p.Scopes {
			if sc.ResetsAt != "" {
				return sc.ResetsAt
			}
		}
		for _, w := range p.Windows {
			if w.ResetsAt != "" {
				return w.ResetsAt
			}
		}
	}
	return ""
}

// Styles
var (
	styleGreen  = lipgloss.NewStyle().Foreground(lipgloss.Color("#a6e3a1"))
	styleYellow = lipgloss.NewStyle().Foreground(lipgloss.Color("#f9e2af"))
	styleRed    = lipgloss.NewStyle().Foreground(lipgloss.Color("#f38ba8"))
	styleMuted  = lipgloss.NewStyle().Foreground(lipgloss.Color("#9399b2"))
	styleBold   = lipgloss.NewStyle().Bold(true)
	styleSel    = lipgloss.NewStyle().Foreground(lipgloss.Color("#89b4fa")).Bold(true)
	styleBanner = lipgloss.NewStyle().Foreground(lipgloss.Color("#1e1e2e")).Background(lipgloss.Color("#f38ba8")).Bold(true).Padding(0, 1)
)

func (m Model) View() string {
	provs := m.visibleProviders()
	if m.height <= 3 {
		return m.renderStrip(provs)
	}
	if m.width < 48 {
		return m.renderNarrow(provs)
	}
	return m.renderFull(provs)
}

func (m Model) renderStrip(provs []state.ProviderQuota) string {
	if len(provs) == 0 {
		return styleMuted.Render("quota: no data")
	}
	var parts []string
	for _, p := range provs {
		rem := minRemaining(p)
		badge := fmt.Sprintf("%s %s", p.Provider, m.formatPct(rem))
		if rem <= 0 {
			badge += "!"
		}
		parts = append(parts, colorForRemaining(rem).Render(badge))
	}
	return strings.Join(parts, "  ")
}

func (m Model) renderNarrow(provs []state.ProviderQuota) string {
	var b strings.Builder
	if m.snapshot.TriggerBanner != nil {
		b.WriteString(styleBanner.Render(fmt.Sprintf("! %s %s", m.snapshot.TriggerBanner.Provider, m.snapshot.TriggerBanner.Reason)))
		b.WriteByte('\n')
	}
	if len(provs) == 0 {
		b.WriteString(styleMuted.Render("No quota data yet. Press r."))
		return b.String()
	}
	for i, p := range provs {
		rem := minRemaining(p)
		winHint := shortestWindowLabel(p)
		prefix := " "
		if m.cursor < len(m.rows) && !m.rows[m.cursor].isPane && m.rows[m.cursor].provider == p.Provider {
			prefix = ">"
		}
		line := fmt.Sprintf("%s %-7s %4s %s", prefix, p.Provider, m.formatPct(rem), winHint)
		if rem <= 0 {
			line += " !"
		}
		b.WriteString(colorForRemaining(rem).Render(line))
		if i < len(provs)-1 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func (m Model) renderFull(provs []state.ProviderQuota) string {
	var b strings.Builder

	// Header
	title := styleBold.Render("Agent Quota")
	modeLabel := "popup"
	if m.Mode == ModeSplit {
		modeLabel = "split"
	}
	orderLabel := []string{"active-first", "lowest", "default"}[m.sortOrder]
	filterLabel := "all"
	if m.activeOnly {
		filterLabel = "active"
	}
	b.WriteString(fmt.Sprintf("%s  %s\n", title, styleMuted.Render(fmt.Sprintf("[%s | %s | %s]", modeLabel, filterLabel, orderLabel))))

	// Trigger banner
	if m.snapshot.TriggerBanner != nil && (m.TriggerReason != "" || m.Mode == ModeSplit) {
		tb := m.snapshot.TriggerBanner
		bannerText := fmt.Sprintf("ALERT: %s (%s) - %s", tb.Provider, tb.Scope, tb.Reason)
		if len(tb.AffectedPanes) > 0 {
			bannerText += " | panes: " + strings.Join(tb.AffectedPanes, ",")
		}
		b.WriteString(styleBanner.Render(bannerText))
		b.WriteString("\n")
	}

	if len(provs) == 0 {
		b.WriteString("\n" + styleMuted.Render("No quota data available yet. Press 'r' to refresh.") + "\n")
	}

	provMap := make(map[string]state.ProviderQuota, len(provs))
	for _, p := range provs {
		provMap[p.Provider] = p
	}

	for idx, row := range m.rows {
		sel := idx == m.cursor
		pointer := "  "
		if sel {
			pointer = styleSel.Render("> ")
		}

		if !row.isPane {
			p := provMap[row.provider]
			rem := minRemaining(p)
			pctStr := colorForRemaining(rem).Render(fmt.Sprintf("%4s", m.formatPct(rem)))
			bar := renderBar(rem, 16)

			var badges []string
			if p.Plan != "" {
				badges = append(badges, p.Plan)
			}
			if p.Stale {
				badges = append(badges, "stale")
			}
			if p.Status == "rate_limited" {
				badges = append(badges, "429")
			} else if p.Status == "auth_required" {
				badges = append(badges, "auth")
			}
			if sn := m.activeSnooze(p.Provider); sn != nil {
				badges = append(badges, "snoozed:"+sn.Mode)
			}
			badgeStr := ""
			if len(badges) > 0 {
				badgeStr = " " + styleMuted.Render("["+strings.Join(badges, ",")+"]")
			}

			meta := m.formatProviderMeta(p)
			name := styleBold.Render(p.Label)
			if sel {
				name = styleSel.Render(p.Label)
			}
			b.WriteString(fmt.Sprintf("%s%s%s  %s %s  %s\n", pointer, name, badgeStr, pctStr, bar, styleMuted.Render(meta)))
		} else {
			pb := row.pane
			paneLine := fmt.Sprintf("    └─ %s (%s:%s)", pb.DisplayLabel(), pb.Agent, pb.Status)
			if pb.ModelID != "" {
				paneLine += " " + pb.ModelID
			}
			if pb.Title != "" && pb.Title != pb.TabLabel && pb.Title != pb.DisplayLabel() {
				paneLine += " · " + pb.Title
			}
			if sel {
				b.WriteString(styleSel.Render("  " + strings.TrimLeft(paneLine, " ")) + "\n")
			} else {
				b.WriteString(styleMuted.Render(paneLine) + "\n")
			}
		}
	}

	// Footer
	b.WriteString("\n")
	if m.statusMsg != "" {
		b.WriteString(styleYellow.Render(m.statusMsg) + "\n")
	} else if m.snapshot.LastError != "" {
		b.WriteString(styleRed.Render("last error: "+m.snapshot.LastError) + "\n")
	}
	help := "j/k move · enter focus · s snooze · p split · r refresh · a active · o sort · q quit"
	b.WriteString(styleMuted.Render(help))
	return b.String()
}

func (m Model) formatProviderMeta(p state.ProviderQuota) string {
	var parts []string
	if len(p.Scopes) > 0 {
		sc := p.Scopes[0]
		for _, cand := range p.Scopes {
			if cand.EffectivePercentRemaining != nil && (sc.EffectivePercentRemaining == nil || *cand.EffectivePercentRemaining < *sc.EffectivePercentRemaining) {
				sc = cand
			}
		}
		if sc.Pace != nil {
			switch sc.Pace.Status {
			case "ahead":
				parts = append(parts, fmt.Sprintf("ahead %.0fpt", sc.Pace.WorstReservePercentPoints))
			case "behind":
				parts = append(parts, fmt.Sprintf("behind +%.0fpt", math.Abs(sc.Pace.WorstReservePercentPoints)))
			default:
				parts = append(parts, "on pace")
			}
		}
		if sc.ResetsAt != "" {
			if cd := m.countdown(sc.ResetsAt); cd != "" {
				parts = append(parts, "resets "+cd)
			}
		}
		if sc.Runway != nil && sc.Runway.Status == "projected_exhaustion" && sc.Runway.UsableRunwaySeconds != nil {
			parts = append(parts, "empty ~"+formatShortDur(time.Duration(*sc.Runway.UsableRunwaySeconds)*time.Second))
		} else if sc.Runway != nil && sc.Runway.Status == "exhausted_now" {
			parts = append(parts, "exhausted")
		}
		if sc.Detail != "" {
			parts = append(parts, sc.Detail)
		}
	}
	return strings.Join(parts, " · ")
}

func (m Model) countdown(iso string) string {
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		return ""
	}
	d := t.Sub(m.now())
	if d <= 0 {
		return "now"
	}
	return formatShortDur(d)
}

func (m Model) activeSnooze(provider string) *state.SnoozeEntry {
	if m.alerts == nil || m.alerts.Snoozes == nil {
		return nil
	}
	sn := m.alerts.Snoozes[provider]
	if sn == nil {
		return nil
	}
	if !sn.Until.IsZero() && m.now().After(sn.Until) {
		return nil
	}
	return sn
}

func (m Model) formatPct(remaining float64) string {
	if remaining < 0 {
		return "n/a"
	}
	if m.Cfg.UI.PercentMode == "used" {
		return fmt.Sprintf("%.0f%%", 100-remaining)
	}
	return fmt.Sprintf("%.0f%%", remaining)
}

func minRemaining(p state.ProviderQuota) float64 {
	best := -1.0
	for _, sc := range p.Scopes {
		if sc.EffectivePercentRemaining == nil {
			continue
		}
		v := *sc.EffectivePercentRemaining
		if best < 0 || v < best {
			best = v
		}
	}
	if best >= 0 {
		return best
	}
	for _, w := range p.Windows {
		if w.PercentRemaining == nil {
			continue
		}
		v := *w.PercentRemaining
		if best < 0 || v < best {
			best = v
		}
	}
	return best
}

func shortestWindowLabel(p state.ProviderQuota) string {
	for _, w := range p.Windows {
		switch w.ID {
		case "five_hour":
			return "5h"
		case "seven_day", "weekly":
			return "7d"
		case "daily_usd":
			return "day"
		}
		if w.Label != "" {
			return w.Label
		}
	}
	return ""
}

func colorForRemaining(rem float64) lipgloss.Style {
	if rem < 0 {
		return styleMuted
	}
	if rem >= 50 {
		return styleGreen
	}
	if rem >= 20 {
		return styleYellow
	}
	return styleRed
}

func renderBar(rem float64, width int) string {
	if rem < 0 {
		return styleMuted.Render(strings.Repeat("░", width))
	}
	filled := int(math.Round((rem / 100.0) * float64(width)))
	if filled < 0 {
		filled = 0
	}
	if filled > width {
		filled = width
	}
	return colorForRemaining(rem).Render(strings.Repeat("█", filled)) +
		styleMuted.Render(strings.Repeat("░", width-filled))
}

func formatShortDur(d time.Duration) string {
	if d <= 0 {
		return "0m"
	}
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	mins := int(d.Minutes()) % 60
	if days > 0 {
		return fmt.Sprintf("%dd%dh", days, hours)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh%02dm", hours, mins)
	}
	return fmt.Sprintf("%dm", mins)
}
