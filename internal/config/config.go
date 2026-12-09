package config

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"
)

const PluginID = "herdr-plugin-quota"

type Config struct {
	QuotaAxiCmd       string        `toml:"quota_axi_cmd"`
	Providers         []string      `toml:"providers"`
	PollActiveSeconds int           `toml:"poll_active_seconds"`
	PollIdleSeconds   int           `toml:"poll_idle_seconds"`
	DebounceSeconds   int           `toml:"debounce_seconds"`
	Triggers          TriggerConfig `toml:"triggers"`
	Extras            ExtrasConfig  `toml:"extras"`
	UI                UIConfig      `toml:"ui"`
}

type TriggerConfig struct {
	PinnedProviders              []string `toml:"pinned_providers"`
	ToastThresholds              []int    `toml:"toast_thresholds"`
	CriticalThreshold            int      `toml:"critical_threshold"`
	HysteresisPoints             int      `toml:"hysteresis_points"`
	RapidDropPoints              int      `toml:"rapid_drop_points"`
	RunwayToastSeconds           int      `toml:"runway_toast_seconds"`
	AutoPopupOnCritical          bool     `toml:"auto_popup_on_critical"`
	AutoPopupOnDepleted          bool     `toml:"auto_popup_on_depleted"`
	AutoPopupOnTurnEnd           bool     `toml:"auto_popup_on_turn_end"`
	AutoPopupCooldownSeconds     int      `toml:"auto_popup_cooldown_seconds"`
	InputGraceMs                 int      `toml:"input_grace_ms"`
	SuppressPopupWhenSplitVisible bool    `toml:"suppress_popup_when_split_visible"`
	ToastSound                   string   `toml:"toast_sound"`
}

type ExtrasConfig struct {
	PiGoogleAPI PiGoogleAPIConfig `toml:"pi_google_api"`
}

type PiGoogleAPIConfig struct {
	Enabled     string  `toml:"enabled"`
	DailyUSDCap float64 `toml:"daily_usd_cap"`
	DailyRPD    int     `toml:"daily_rpd"`
}

type UIConfig struct {
	PercentMode    string  `toml:"percent_mode"`
	SplitDirection string  `toml:"split_direction"`
	SplitRatio     float64 `toml:"split_ratio"`
}

func Default() Config {
	return Config{
		QuotaAxiCmd:       "",
		Providers:         nil,
		PollActiveSeconds: 60,
		PollIdleSeconds:   300,
		DebounceSeconds:   15,
		Triggers: TriggerConfig{
			PinnedProviders:               nil,
			ToastThresholds:               []int{25, 15},
			CriticalThreshold:             5,
			HysteresisPoints:              10,
			RapidDropPoints:               15,
			RunwayToastSeconds:            7200,
			AutoPopupOnCritical:           true,
			AutoPopupOnDepleted:           true,
			AutoPopupOnTurnEnd:            true,
			AutoPopupCooldownSeconds:      300,
			InputGraceMs:                  400,
			SuppressPopupWhenSplitVisible: true,
			ToastSound:                    "request",
		},
		Extras: ExtrasConfig{
			PiGoogleAPI: PiGoogleAPIConfig{
				Enabled:     "auto",
				DailyUSDCap: 50.0,
				DailyRPD:    10000,
			},
		},
		UI: UIConfig{
			PercentMode:    "remaining",
			SplitDirection: "right",
			SplitRatio:     0.35,
		},
	}
}

func ConfigDir() string {
	if d := os.Getenv("HERDR_PLUGIN_CONFIG_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "herdr", "plugins", "config", PluginID)
}

func StateDir() string {
	if d := os.Getenv("HERDR_PLUGIN_STATE_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "herdr", "plugins", PluginID)
}

func ConfigPath() string {
	return filepath.Join(ConfigDir(), "config.toml")
}

func Load(path string) (Config, error) {
	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return cfg, err
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return cfg, err
	}
	normalize(&cfg)
	return cfg, nil
}

func normalize(cfg *Config) {
	if cfg.PollActiveSeconds <= 0 {
		cfg.PollActiveSeconds = 60
	}
	if cfg.PollIdleSeconds <= 0 {
		cfg.PollIdleSeconds = 300
	}
	if cfg.DebounceSeconds <= 0 {
		cfg.DebounceSeconds = 15
	}
	if cfg.Triggers.HysteresisPoints < 0 {
		cfg.Triggers.HysteresisPoints = 10
	}
	if cfg.Triggers.InputGraceMs < 0 {
		cfg.Triggers.InputGraceMs = 400
	}
	if cfg.Triggers.ToastSound == "" {
		cfg.Triggers.ToastSound = "request"
	}
	if cfg.Extras.PiGoogleAPI.Enabled == "" {
		cfg.Extras.PiGoogleAPI.Enabled = "auto"
	}
	if cfg.Extras.PiGoogleAPI.DailyUSDCap <= 0 {
		cfg.Extras.PiGoogleAPI.DailyUSDCap = 50.0
	}
	if cfg.Extras.PiGoogleAPI.DailyRPD <= 0 {
		cfg.Extras.PiGoogleAPI.DailyRPD = 10000
	}
	if cfg.UI.PercentMode != "used" {
		cfg.UI.PercentMode = "remaining"
	}
	if cfg.UI.SplitDirection != "down" {
		cfg.UI.SplitDirection = "right"
	}
	if cfg.UI.SplitRatio <= 0 || cfg.UI.SplitRatio >= 1 {
		cfg.UI.SplitRatio = 0.35
	}
}

const DefaultConfigTemplate = `# herdr-plugin-quota configuration
# All fields are optional; defaults shown below.

quota_axi_cmd = ""
providers = []
poll_active_seconds = 60
poll_idle_seconds = 300
debounce_seconds = 15

[triggers]
pinned_providers = []
toast_thresholds = [25, 15]
critical_threshold = 5
hysteresis_points = 10
rapid_drop_points = 15
runway_toast_seconds = 7200
auto_popup_on_critical = true
auto_popup_on_depleted = true
auto_popup_on_turn_end = true
auto_popup_cooldown_seconds = 300
input_grace_ms = 400
suppress_popup_when_split_visible = true
toast_sound = "request"

[extras.pi_google_api]
enabled = "auto"
daily_usd_cap = 50.0
daily_rpd = 10000

[ui]
percent_mode = "remaining"
split_direction = "right"
split_ratio = 0.35
`

// SeedIfAbsent creates config.toml with defaults if it does not already exist.
// Returns created=true if the file was written.
func SeedIfAbsent(path string) (bool, error) {
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	if err := os.WriteFile(path, []byte(DefaultConfigTemplate), 0o600); err != nil {
		return false, err
	}
	return true, nil
}
