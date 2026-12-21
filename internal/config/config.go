package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	AppName = "gemini-pc-mcp"

	ProfileFull     = "full"
	ProfileBalanced = "balanced"
	ProfileReadOnly = "readonly"
)

// Config holds all runtime configuration for gemini-pc-mcp.
type Config struct {
	Server      ServerConfig      `yaml:"server"`
	Tunnel      TunnelConfig      `yaml:"tunnel"`
	Auth        AuthConfig        `yaml:"auth"`
	Policy      PolicyConfig      `yaml:"policy"`
	UI          UIConfig          `yaml:"ui"`
	Antigravity AntigravityConfig `yaml:"antigravity"`
}

// AntigravityConfig configures the optional Antigravity CLI bridge for delegating
// complex local MCP workflows (e.g. Revit/BIM or multi-file tasks) from Gemini Web/Spark.
type AntigravityConfig struct {
	Enabled            *bool    `yaml:"enabled"`
	Backend            string   `yaml:"backend"`               // "cli" (default: agy)
	CLIPath            string   `yaml:"cli_path"`              // optional explicit path to agy executable
	DefaultWorkspace   string   `yaml:"default_workspace"`     // fallback working directory for jobs
	AllowedWorkspaces  []string `yaml:"allowed_workspaces"`    // optional allowlist of workspace roots
	AllowedMCPs        []string `yaml:"allowed_mcps"`          // advertised/allowed local MCP server names
	DefaultModel       string   `yaml:"default_model"`         // optional default model passed to agy --model
	DefaultEffort      string   `yaml:"default_effort"`        // optional reasoning effort (low, medium, high)
	MaxConcurrentJobs  int      `yaml:"max_concurrent_jobs"`   // max parallel Antigravity jobs (default 2)
	DefaultSyncWaitSec int      `yaml:"default_sync_wait_sec"` // sync wait before returning async job_id (default 25)
	DefaultTimeoutSec  int      `yaml:"default_timeout_sec"`   // max job execution timeout in seconds (default 300)
}

// EnabledActive returns whether the Antigravity bridge tool pack is enabled (defaults true).
func (a AntigravityConfig) EnabledActive() bool {
	if a.Enabled == nil {
		return true
	}
	return *a.Enabled
}

// UIConfig configures optional desktop overlay, system tray, and smooth mouse animation.
type UIConfig struct {
	OverlayEnabled       *bool  `yaml:"overlay_enabled"`
	OverlayMode          string `yaml:"overlay_mode"` // "gui" (default) or "all"
	HideOverlayInCapture bool   `yaml:"hide_overlay_in_capture"`
	SmoothMouse          *bool  `yaml:"smooth_mouse"`
	TrayEnabled          *bool  `yaml:"tray_enabled"`
	BorderColor          string `yaml:"border_color"`
	BorderThickness      int    `yaml:"border_thickness"`
	IdleHideSec          int    `yaml:"idle_hide_sec"`
}

// TrayActive returns whether the system tray icon is enabled (defaults false unless --tray or config).
func (u UIConfig) TrayActive() bool {
	if u.TrayEnabled == nil {
		return false
	}
	return *u.TrayEnabled
}

// OverlayActive returns whether the visual screen-edge overlay is enabled (defaults true).
func (u UIConfig) OverlayActive() bool {
	if u.OverlayEnabled == nil {
		return true
	}
	return *u.OverlayEnabled
}

// SmoothMouseActive returns whether smooth eased cursor movement is enabled (defaults true).
func (u UIConfig) SmoothMouseActive() bool {
	if u.SmoothMouse == nil {
		return true
	}
	return *u.SmoothMouse
}

// ServerConfig configures the local HTTP listener and external base URL.
type ServerConfig struct {
	Host      string `yaml:"host"`
	Port      int    `yaml:"port"`
	PublicURL string `yaml:"public_url"`
}

// TunnelConfig configures optional automatic HTTPS tunnel launching.
type TunnelConfig struct {
	Provider    string `yaml:"provider"`     // "none", "ngrok", "cloudflared", "tailscale"
	NgrokDomain string `yaml:"ngrok_domain"` // optional custom/static ngrok domain
}

// AuthConfig configures the embedded OAuth 2.1 server.
type AuthConfig struct {
	Passphrase         string `yaml:"passphrase"`
	AccessTokenTTL     string `yaml:"access_token_ttl"`
	RefreshTokenTTL    string `yaml:"refresh_token_ttl"`
	AllowDCR           bool   `yaml:"allow_dcr"`
	StaticClientID     string `yaml:"static_client_id"`
	StaticClientSecret string `yaml:"static_client_secret"`
}

// PolicyConfig configures safety guardrails, limits, and auditing.
type PolicyConfig struct {
	Profile                string   `yaml:"profile"`
	RateLimitPerMin        int      `yaml:"rate_limit_per_min"`
	DefaultShellTimeoutSec int      `yaml:"default_shell_timeout_sec"`
	MaxOutputBytes         int      `yaml:"max_output_bytes"`
	DisabledTools          []string `yaml:"disabled_tools"`
	AllowedPaths           []string `yaml:"allowed_paths"`
	DeniedPaths            []string `yaml:"denied_paths"`
	AuditLogPath           string   `yaml:"audit_log_path"`
}

// DataDir returns the platform-appropriate application data directory.
func DataDir() (string, error) {
	if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
		return filepath.Join(localAppData, AppName), nil
	}
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config dir: %w", err)
	}
	return filepath.Join(cfgDir, AppName), nil
}

// DefaultConfigPath returns the default config.yaml path.
func DefaultConfigPath() (string, error) {
	dir, err := DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.yaml"), nil
}

// DefaultDeniedPaths returns OS-specific sensitive directories blocked by default
// to protect credentials, browser sessions, and the server's own OAuth state.
func DefaultDeniedPaths() []string {
	var paths []string
	home, _ := os.UserHomeDir()
	if home != "" {
		paths = append(paths,
			filepath.Join(home, ".ssh"),
			filepath.Join(home, ".aws"),
			filepath.Join(home, ".gnupg"),
			filepath.Join(home, ".kube"),
			filepath.Join(home, ".docker"),
		)
	}
	if dataDir, err := DataDir(); err == nil && dataDir != "" {
		paths = append(paths, dataDir)
	}
	switch runtime.GOOS {
	case "windows":
		if localApp := os.Getenv("LOCALAPPDATA"); localApp != "" {
			paths = append(paths,
				filepath.Join(localApp, "Google", "Chrome", "User Data"),
				filepath.Join(localApp, "Microsoft", "Edge", "User Data"),
				filepath.Join(localApp, "BraveSoftware", "Brave-Browser", "User Data"),
				filepath.Join(localApp, "1Password"),
				filepath.Join(localApp, "KeePass"),
			)
		}
		if appData := os.Getenv("APPDATA"); appData != "" {
			paths = append(paths,
				filepath.Join(appData, "Mozilla", "Firefox", "Profiles"),
				filepath.Join(appData, "Bitwarden"),
			)
		}
	case "linux":
		if home != "" {
			paths = append(paths,
				filepath.Join(home, ".config", "google-chrome"),
				filepath.Join(home, ".config", "chromium"),
				filepath.Join(home, ".mozilla", "firefox"),
				filepath.Join(home, ".config", "Bitwarden"),
			)
		}
	}
	return paths
}

// DefaultConfig returns hardened production defaults using the balanced safety profile.
func DefaultConfig() *Config {
	t := true
	return &Config{
		Server: ServerConfig{
			Host: "127.0.0.1",
			Port: 8765,
		},
		Tunnel: TunnelConfig{
			Provider: "none",
		},
		Auth: AuthConfig{
			AccessTokenTTL:  "15m",
			RefreshTokenTTL: "720h",
			AllowDCR:        true,
		},
		Policy: PolicyConfig{
			Profile:                ProfileBalanced,
			RateLimitPerMin:        120,
			DefaultShellTimeoutSec: 60,
			MaxOutputBytes:         32768,
			DeniedPaths:            DefaultDeniedPaths(),
		},
		UI: UIConfig{
			OverlayEnabled:  &t,
			OverlayMode:     "gui",
			SmoothMouse:     &t,
			TrayEnabled:     &t,
			BorderColor:     "#1D6BF3",
			BorderThickness: 10,
			IdleHideSec:     7,
		},
		Antigravity: AntigravityConfig{
			Enabled:            &t,
			Backend:            "cli",
			AllowedMCPs:        []string{"deepbim-revit-2026", "deepbim-revit"},
			DefaultEffort:      "medium",
			MaxConcurrentJobs:  2,
			DefaultSyncWaitSec: 25,
			DefaultTimeoutSec:  300,
		},
	}
}

// Load reads configuration from path (if it exists), applies defaults and env overrides, and validates it.
func Load(path string) (*Config, error) {
	cfg := DefaultConfig()

	if path == "" {
		defaultPath, err := DefaultConfigPath()
		if err == nil {
			if _, statErr := os.Stat(defaultPath); statErr == nil {
				path = defaultPath
			}
		}
	}

	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("read config %q: %w", path, err)
			}
		} else {
			if err := yaml.Unmarshal(data, cfg); err != nil {
				return nil, fmt.Errorf("parse config %q: %w", path, err)
			}
		}
	}

	cfg.applyEnvOverrides()
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Save writes cfg as YAML to path, creating parent directories if needed.
func Save(path string, cfg *Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write config %q: %w", path, err)
	}
	return nil
}

func (c *Config) applyEnvOverrides() {
	if v := strings.TrimSpace(os.Getenv("GEMINI_PC_MCP_HOST")); v != "" {
		c.Server.Host = v
	}
	if v := strings.TrimSpace(os.Getenv("GEMINI_PC_MCP_PORT")); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			c.Server.Port = p
		}
	}
	if v := strings.TrimSpace(os.Getenv("GEMINI_PC_MCP_PUBLIC_URL")); v != "" {
		c.Server.PublicURL = v
	}
	if v := strings.TrimSpace(os.Getenv("GEMINI_PC_MCP_TUNNEL")); v != "" {
		c.Tunnel.Provider = v
	}
	if v := strings.TrimSpace(os.Getenv("GEMINI_PC_MCP_PASSPHRASE")); v != "" {
		c.Auth.Passphrase = v
	}
	if v := strings.TrimSpace(os.Getenv("GEMINI_PC_MCP_PROFILE")); v != "" {
		c.Policy.Profile = v
	}
}

func (c *Config) applyDefaults() {
	if c.Server.Host == "" {
		c.Server.Host = "127.0.0.1"
	}
	if c.Server.Port == 0 {
		c.Server.Port = 8765
	}
	c.Server.PublicURL = strings.TrimRight(strings.TrimSpace(c.Server.PublicURL), "/")
	if c.Tunnel.Provider == "" {
		c.Tunnel.Provider = "none"
	}
	c.Tunnel.Provider = strings.ToLower(strings.TrimSpace(c.Tunnel.Provider))
	if c.Auth.AccessTokenTTL == "" {
		c.Auth.AccessTokenTTL = "15m"
	}
	if c.Auth.RefreshTokenTTL == "" {
		c.Auth.RefreshTokenTTL = "720h"
	}
	if c.Policy.Profile == "" {
		c.Policy.Profile = ProfileBalanced
	}
	c.Policy.Profile = strings.ToLower(strings.TrimSpace(c.Policy.Profile))
	if c.Policy.Profile != ProfileFull && len(c.Policy.DeniedPaths) == 0 {
		c.Policy.DeniedPaths = DefaultDeniedPaths()
	}
	if c.Policy.DefaultShellTimeoutSec <= 0 {
		c.Policy.DefaultShellTimeoutSec = 60
	}
	if c.Policy.MaxOutputBytes <= 0 {
		c.Policy.MaxOutputBytes = 32768
	}
	if c.Policy.AuditLogPath == "" {
		if dir, err := DataDir(); err == nil {
			c.Policy.AuditLogPath = filepath.Join(dir, "audit.jsonl")
		}
	}
	if c.UI.OverlayMode == "" {
		c.UI.OverlayMode = "gui"
	}
	c.UI.OverlayMode = strings.ToLower(strings.TrimSpace(c.UI.OverlayMode))
	if c.UI.BorderColor == "" {
		c.UI.BorderColor = "#4285F4"
	}
	if c.UI.BorderThickness <= 0 {
		c.UI.BorderThickness = 10
	}
	if c.UI.IdleHideSec <= 0 {
		c.UI.IdleHideSec = 7
	}
	if c.Antigravity.Backend == "" {
		c.Antigravity.Backend = "cli"
	}
	c.Antigravity.Backend = strings.ToLower(strings.TrimSpace(c.Antigravity.Backend))
	if c.Antigravity.MaxConcurrentJobs <= 0 {
		c.Antigravity.MaxConcurrentJobs = 2
	}
	if c.Antigravity.DefaultSyncWaitSec <= 0 {
		c.Antigravity.DefaultSyncWaitSec = 25
	}
	if c.Antigravity.DefaultTimeoutSec <= 0 {
		c.Antigravity.DefaultTimeoutSec = 300
	}
}

// Validate checks configuration values for safety and correctness.
func (c *Config) Validate() error {
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("invalid server.port %d: must be 1-65535", c.Server.Port)
	}
	switch c.Tunnel.Provider {
	case "none", "ngrok", "cloudflared", "tailscale":
	default:
		return fmt.Errorf("invalid tunnel.provider %q: must be none, ngrok, cloudflared, or tailscale", c.Tunnel.Provider)
	}
	switch c.Policy.Profile {
	case ProfileFull, ProfileBalanced, ProfileReadOnly:
	default:
		return fmt.Errorf("invalid policy.profile %q: must be full, balanced, or readonly", c.Policy.Profile)
	}
	if _, err := c.AccessTokenDuration(); err != nil {
		return fmt.Errorf("invalid auth.access_token_ttl: %w", err)
	}
	if _, err := c.RefreshTokenDuration(); err != nil {
		return fmt.Errorf("invalid auth.refresh_token_ttl: %w", err)
	}
	if c.Policy.RateLimitPerMin < 0 {
		return fmt.Errorf("invalid policy.rate_limit_per_min %d: must be >= 0", c.Policy.RateLimitPerMin)
	}
	switch c.UI.OverlayMode {
	case "gui", "all":
	default:
		return fmt.Errorf("invalid ui.overlay_mode %q: must be gui or all", c.UI.OverlayMode)
	}
	switch c.Antigravity.Backend {
	case "cli":
	default:
		return fmt.Errorf("invalid antigravity.backend %q: must be cli", c.Antigravity.Backend)
	}
	if c.Antigravity.MaxConcurrentJobs < 1 || c.Antigravity.MaxConcurrentJobs > 10 {
		return fmt.Errorf("invalid antigravity.max_concurrent_jobs %d: must be 1-10", c.Antigravity.MaxConcurrentJobs)
	}
	return nil
}

// AccessTokenDuration parses auth.access_token_ttl.
func (c *Config) AccessTokenDuration() (time.Duration, error) {
	d, err := time.ParseDuration(c.Auth.AccessTokenTTL)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("must be a positive duration (got %q)", c.Auth.AccessTokenTTL)
	}
	return d, nil
}

// RefreshTokenDuration parses auth.refresh_token_ttl.
func (c *Config) RefreshTokenDuration() (time.Duration, error) {
	d, err := time.ParseDuration(c.Auth.RefreshTokenTTL)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("must be a positive duration (got %q)", c.Auth.RefreshTokenTTL)
	}
	return d, nil
}

// ListenAddr returns host:port.
func (c *Config) ListenAddr() string {
	return fmt.Sprintf("%s:%d", c.Server.Host, c.Server.Port)
}
