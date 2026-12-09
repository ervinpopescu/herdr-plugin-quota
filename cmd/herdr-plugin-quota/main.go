package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/ervinpopescu/herdr-plugin-quota/internal/config"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/daemon"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/herdr"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/quota"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/state"
	"github.com/ervinpopescu/herdr-plugin-quota/internal/tui"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: herdr-plugin-quota <daemon|ui|open|split|refresh|setup> [flags]")
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]

	var err error
	switch sub {
	case "daemon":
		err = runDaemon(args)
	case "ui":
		err = runUI(args)
	case "open":
		err = runOpen()
	case "split":
		err = runSplit()
	case "refresh":
		err = runRefresh()
	case "setup":
		err = runSetup()
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand: %s\n", sub)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	detach := fs.Bool("detach", false, "start daemon in background")
	ensure := fs.Bool("ensure", false, "ensure daemon is running in background")
	if err := fs.Parse(args); err != nil {
		return err
	}

	stateDir := config.StateDir()
	if *detach || *ensure {
		return ensureDaemon(stateDir)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	d := daemon.New(stateDir, config.ConfigPath(), herdr.NewClient(""))
	return d.Run(ctx)
}

func ensureDaemon(stateDir string) error {
	if state.IsLockHeld(state.DaemonLockPath(stateDir)) {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer devNull.Close()

	cmd := exec.Command(exe, "daemon")
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}

func runUI(args []string) error {
	fs := flag.NewFlagSet("ui", flag.ContinueOnError)
	modeStr := fs.String("mode", "popup", "ui mode: popup or split")
	if err := fs.Parse(args); err != nil {
		return err
	}

	mode := tui.ModePopup
	if *modeStr == "split" {
		mode = tui.ModeSplit
	}

	stateDir := config.StateDir()
	cfg, _ := config.Load(config.ConfigPath())
	client := herdr.NewClient("")

	if mode == tui.ModePopup {
		lock, _, err := state.TryLockFile(state.PopupLockPath(stateDir))
		if err == nil && lock != nil {
			defer lock.Unlock()
		}
	}

	actions := &tui.DefaultActions{
		Client:   client,
		StateDir: stateDir,
		Cfg:      cfg,
	}
	m := tui.NewModel(mode, stateDir, cfg, actions, os.Getenv("HERDR_QUOTA_TRIGGER_REASON"))
	p := tea.NewProgram(m, tea.WithAltScreen())
	_, err := p.Run()
	return err
}

func runOpen() error {
	stateDir := config.StateDir()
	_ = ensureDaemon(stateDir)

	client := herdr.NewClient("")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Retry ui_busy up to 4x150ms while the command palette closes.
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		_, err := client.PluginPaneOpen(ctx, herdr.PluginPaneOpenParams{
			PluginID:   config.PluginID,
			Entrypoint: "popup",
			Placement:  "popup",
		})
		if err == nil {
			return nil
		}
		lastErr = err
		if !herdr.IsUIBusy(err) {
			return err
		}
		time.Sleep(150 * time.Millisecond)
	}
	return lastErr
}

func runSplit() error {
	stateDir := config.StateDir()
	_ = ensureDaemon(stateDir)
	cfg, _ := config.Load(config.ConfigPath())
	client := herdr.NewClient("")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tabID := os.Getenv("HERDR_TAB_ID")
	targetPane := os.Getenv("HERDR_PANE_ID")
	if ss, err := client.SessionSnapshot(ctx); err == nil {
		if tabID == "" {
			tabID = ss.FocusedTabID
		}
		if targetPane == "" {
			targetPane = ss.FocusedPaneID
		}
	}

	var splitState state.SplitState
	if err := state.ReadJSON(state.SplitPath(stateDir), &splitState); err != nil || splitState.TabPanes == nil {
		splitState = *state.NewSplitState()
	}

	// If our tracked split pane already exists in the active tab, close it.
	if existingID := splitState.TabPanes[tabID]; existingID != "" {
		if _, err := client.PaneGet(ctx, existingID); err == nil {
			if err := client.PluginPaneClose(ctx, existingID); err != nil {
				return err
			}
			delete(splitState.TabPanes, tabID)
			return state.WriteAtomicJSON(state.SplitPath(stateDir), splitState)
		}
		delete(splitState.TabPanes, tabID)
	}

	focus := false
	paneID, err := client.PluginPaneOpen(ctx, herdr.PluginPaneOpenParams{
		PluginID:     config.PluginID,
		Entrypoint:   "split",
		Placement:    "split",
		TargetPaneID: targetPane,
		Direction:    cfg.UI.SplitDirection,
		Focus:        &focus,
	})
	if err != nil {
		return err
	}
	if paneID != "" && tabID != "" {
		splitState.TabPanes[tabID] = paneID
		_ = state.WriteAtomicJSON(state.SplitPath(stateDir), splitState)
	}
	return nil
}

func runRefresh() error {
	stateDir := config.StateDir()
	if err := daemon.RequestRefresh(stateDir); err == nil {
		return nil
	}
	// Fallback when daemon is not running: direct uncached refresh.
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	d := daemon.New(stateDir, config.ConfigPath(), herdr.NewClient(""))
	return d.Refresh(ctx, true)
}

func runSetup() error {
	cfgPath := config.ConfigPath()
	created, err := config.SeedIfAbsent(cfgPath)
	if err != nil {
		return fmt.Errorf("seed config: %w", err)
	}
	if created {
		fmt.Printf("Created plugin config: %s\n", cfgPath)
	} else {
		fmt.Printf("Existing plugin config preserved: %s\n", cfgPath)
	}

	cfg, _ := config.Load(cfgPath)
	bin, args, err := quota.ResolveCommand(cfg.QuotaAxiCmd)
	if err != nil {
		fmt.Printf("Warning: %v\n", err)
		fmt.Println("Install quota-axi (npm i -g quota-axi) or ensure Node 22.19+ npx is on PATH.")
	} else {
		fmt.Printf("Detected quota-axi command: %s %v\n", bin, args)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if provs, ferr := quota.Fetch(ctx, cfg.QuotaAxiCmd, 600, cfg.Providers); ferr == nil {
			for _, p := range provs {
				if p.Status == "keychain_access_required" {
					fmt.Printf("Notice: %s reported keychain_access_required. Run `quota-axi --allow-keychain-prompt` interactively once to approve.\n", p.Provider)
				}
			}
		}
	}

	fmt.Println()
	fmt.Println("Note: ~/.config/herdr/config.toml was NOT modified.")
	fmt.Println("Add these keybindings to your Herdr config (TOML):")
	fmt.Println()
	fmt.Println(`[[keys.command]]
key = "prefix+q"
type = "plugin_action"
command = "herdr-plugin-quota.open"
description = "open agent quota popup"

[[keys.command]]
key = "prefix+shift+q"
type = "plugin_action"
command = "herdr-plugin-quota.split"
description = "toggle agent quota split pane"`)
	fmt.Println()
	fmt.Println("Or in Nix Home Manager (settings.keys.command):")
	fmt.Println(`  { key = "prefix+q"; type = "plugin_action"; command = "herdr-plugin-quota.open"; description = "open agent quota popup"; }
  { key = "prefix+shift+q"; type = "plugin_action"; command = "herdr-plugin-quota.split"; description = "toggle agent quota split pane"; }`)
	return nil
}
