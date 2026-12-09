# herdr-plugin-quota

Live AI coding agent quota popup, docked split pane, and tiered alerting plugin for [Herdr](https://herdr.dev) (0.9.0+, macOS and Linux), backed by `quota-axi --json` and Herdr's socket API.

## Features

- **Instant popup & docked split**: Opens immediately from cached `snapshot.json`, showing remaining headroom, burn pace, reset countdowns, projected exhaustion ETA, and open Herdr agent panes bound to each provider.
- **Background daemon**: Single-instance `flock`-guarded daemon subscribed to Herdr lifecycle events (`events.subscribe`) with adaptive polling (60s active / 300s idle / 15s turn-end debounce).
- **Tiered alerts**:
  - Tier 1 (Herdr toast): warning thresholds (`25%`, `15%`), rapid drops (`>= 15pt`), short projected runway (`<= 2h`), and `rate_limited`/`auth_required` transitions.
  - Tier 2 (focus-safe auto-popup): critical (`<= 5%`), depleted (`0%` / `exhausted_now` / Google API 429), and turn-end catch, with hysteresis, cooldown, snooze, split-visible downgrade, `ui_busy` toast fallback, and 400ms input-ignore grace window.
- **Declarative config hygiene**: Never edits `~/.config/herdr/config.toml` (compatible with read-only Nix Home Manager symlinks).

## Installation

```bash
herdr plugin link /path/to/herdr-plugin-quota
herdr plugin action invoke herdr-plugin-quota.setup
```

Or from GitHub:

```bash
herdr plugin install ervinpopescu/herdr-plugin-quota
```

## Keybindings

Add to `~/.config/herdr/config.toml`:

```toml
[[keys.command]]
key = "prefix+q"
type = "plugin_action"
command = "herdr-plugin-quota.open"
description = "open agent quota popup"

[[keys.command]]
key = "prefix+shift+q"
type = "plugin_action"
command = "herdr-plugin-quota.split"
description = "toggle agent quota split pane"
```

## TUI Shortcuts

- `j`/`k` or arrows: move selection across providers and agent panes
- `Enter`: focus selected agent pane (`agent.focus`, closes popup)
- `s`: cycle snooze (`1h` -> `until reset` -> `clear`)
- `p`: switch popup to non-focus-stealing split pane (or close split)
- `r`: force uncached refresh (`quota-axi --json --max-age 0`)
- `a`: toggle active-only vs all detected providers
- `o`: cycle sort order (active-first / lowest-headroom / default)
- `q` / `Esc`: close
