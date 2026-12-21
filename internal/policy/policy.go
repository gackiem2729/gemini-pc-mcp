package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
)

var (
	ErrPaused      = errors.New("remote access is currently paused by the host kill-switch")
	ErrRateLimited = errors.New("rate limit exceeded; slow down tool calls")
	ErrToolDenied  = errors.New("tool is disabled or not permitted under the active policy profile")
	ErrPathDenied  = errors.New("path is not permitted under the active policy")
	ErrCmdDenied   = errors.New("command blocked by balanced safety profile")
)

// AuditEvent captures a single tool invocation for structured logging and UI inspection.
type AuditEvent struct {
	Timestamp  time.Time `json:"ts"`
	ClientID   string    `json:"client_id,omitempty"`
	Transport  string    `json:"transport"`
	Tool       string    `json:"tool"`
	Args       string    `json:"args,omitempty"`
	DurationMs int64     `json:"duration_ms"`
	OK         bool      `json:"ok"`
	Error      string    `json:"error,omitempty"`
}

// Engine enforces kill-switch, permission profiles, rate limits, path rules, and audit logging.
type Engine struct {
	cfg           config.PolicyConfig
	paused        atomic.Bool
	disabledTools map[string]struct{}
	allowedPaths  []string
	deniedPaths   []string
	balancedDeny  []*regexp.Regexp

	rateMu      sync.Mutex
	rateTokens  float64
	rateLastRef time.Time

	auditMu   sync.Mutex
	auditFile *os.File
	recent    []AuditEvent
	recentCap int

	pauseMu        sync.Mutex
	pauseListeners []func(bool)
}

// New creates a new policy engine and opens the JSONL audit log (if configured).
func New(cfg config.PolicyConfig) (*Engine, error) {
	e := &Engine{
		cfg:           cfg,
		disabledTools: make(map[string]struct{}, len(cfg.DisabledTools)),
		recentCap:     200,
		rateTokens:    float64(cfg.RateLimitPerMin),
		rateLastRef:   time.Now(),
	}

	for _, t := range cfg.DisabledTools {
		e.disabledTools[strings.ToLower(strings.TrimSpace(t))] = struct{}{}
	}
	for _, p := range cfg.AllowedPaths {
		if abs, err := normalizePath(p); err == nil {
			e.allowedPaths = append(e.allowedPaths, abs)
		}
	}
	for _, p := range cfg.DeniedPaths {
		if abs, err := normalizePath(p); err == nil {
			e.deniedPaths = append(e.deniedPaths, abs)
		}
	}

	if cfg.Profile == config.ProfileBalanced {
		e.balancedDeny = []*regexp.Regexp{
			// Disk, partition, and boot destruction
			regexp.MustCompile(`(?i)\bformat\s+[a-z]:`),
			regexp.MustCompile(`(?i)\bdiskpart\b`),
			regexp.MustCompile(`(?i)\bbcdedit\b`),
			regexp.MustCompile(`(?i)\b(clear-disk|initialize-disk|remove-partition|format-volume)\b`),
			regexp.MustCompile(`(?i)\bcipher\s+/w\b`),
			regexp.MustCompile(`(?i)\b(mkfs|fdisk|parted)\b`),
			regexp.MustCompile(`(?i)\bdd\s+if=`),

			// Registry, shadow copies, persistence, and privilege tampering
			regexp.MustCompile(`(?i)\breg\s+delete\b`),
			regexp.MustCompile(`(?i)\breg\s+add\b.*\\(run|runonce|services)\b`),
			regexp.MustCompile(`(?i)\bschtasks\s+/create\b`),
			regexp.MustCompile(`(?i)\bvssadmin\s+delete\s+shadows\b`),
			regexp.MustCompile(`(?i)\bwmic\s+shadowcopy\s+delete\b`),
			regexp.MustCompile(`(?i)\b(takeown|icacls)\b.*(/grant|/setowner)`),
			regexp.MustCompile(`(?i)\bnet\s+(user|localgroup\s+administrators)\b`),

			// Recursive/mass deletion of critical or broad directories
			regexp.MustCompile(`(?i)\brm\s+(-[a-z]*r[a-z]*f|-[a-z]*f[a-z]*r)\s+(/(\s|$)|~|\$home|\*)`),
			regexp.MustCompile(`(?i)\b(rmdir|rd)\s+/[sq]\s+/[sq]\s+[a-z]:\\`),
			regexp.MustCompile(`(?i)\bdel\s+/[fsq].*\s+[a-z]:\\`),
			regexp.MustCompile(`(?i)\bremove-item\b.*\b-recurse\b.*\b(c:\\windows|c:\\program files|c:\\users|c:\\\s*$|c:\\\*)`),

			// Remote code execution & obfuscated payloads (prompt-injection defense)
			regexp.MustCompile(`(?i)\b(iex|invoke-expression)\b`),
			regexp.MustCompile(`(?i)\b(downloadstring|downloadfile)\b`),
			regexp.MustCompile(`(?i)\b(curl|wget)\b.*\|\s*(sh|bash|zsh|pwsh|powershell)\b`),
			regexp.MustCompile(`(?i)\b(powershell|pwsh)(\.exe)?\b.*-(e|ec|enc|encodedcommand)\b`),

			// Disabling OS security controls
			regexp.MustCompile(`(?i)\b(set-mppreference|add-mppreference)\b`),
			regexp.MustCompile(`(?i)\bnetsh\s+advfirewall\s+set\b.*\bstate\s+off\b`),
			regexp.MustCompile(`(?i)\bsc(\.exe)?\s+(stop|delete|config)\s+windefend\b`),

			// System power disruption via shell
			regexp.MustCompile(`(?i)\b(shutdown|stop-computer|restart-computer|poweroff|reboot)\b`),
		}
	}

	if cfg.AuditLogPath != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.AuditLogPath), 0o700); err != nil {
			return nil, fmt.Errorf("create audit log dir: %w", err)
		}
		f, err := os.OpenFile(cfg.AuditLogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open audit log %q: %w", cfg.AuditLogPath, err)
		}
		e.auditFile = f
	}

	return e, nil
}

// Close flushes and closes the audit log file.
func (e *Engine) Close() error {
	e.auditMu.Lock()
	defer e.auditMu.Unlock()
	if e.auditFile != nil {
		err := e.auditFile.Close()
		e.auditFile = nil
		return err
	}
	return nil
}

// Profile returns the active permission profile name.
func (e *Engine) Profile() string {
	return e.cfg.Profile
}

// Config returns a copy of the policy configuration.
func (e *Engine) Config() config.PolicyConfig {
	return e.cfg
}

// Paused returns true if the kill-switch is engaged.
func (e *Engine) Paused() bool {
	return e.paused.Load()
}

// OnPause registers a callback invoked whenever the global kill-switch state changes.
func (e *Engine) OnPause(fn func(paused bool)) {
	if fn == nil {
		return
	}
	e.pauseMu.Lock()
	e.pauseListeners = append(e.pauseListeners, fn)
	e.pauseMu.Unlock()
}

// SetPaused toggles the global kill-switch and notifies registered listeners.
func (e *Engine) SetPaused(p bool) {
	prev := e.paused.Swap(p)
	if prev == p {
		return
	}
	e.pauseMu.Lock()
	listeners := append([]func(bool){}, e.pauseListeners...)
	e.pauseMu.Unlock()
	for _, fn := range listeners {
		fn(p)
	}
}

// ToolAllowed reports whether a tool is statically permitted by the active profile and disabled list.
// Tools that fail this check are neither advertised in tools/list nor callable.
func (e *Engine) ToolAllowed(toolName string, readOnly bool) bool {
	if _, disabled := e.disabledTools[strings.ToLower(toolName)]; disabled {
		return false
	}
	if e.cfg.Profile == config.ProfileReadOnly && !readOnly {
		return false
	}
	return true
}

// CheckTool verifies kill-switch, profile permissions, disabled list, and rate limit.
func (e *Engine) CheckTool(toolName string, readOnly bool) error {
	if e.paused.Load() {
		return ErrPaused
	}
	if _, disabled := e.disabledTools[strings.ToLower(toolName)]; disabled {
		return fmt.Errorf("%w: %s", ErrToolDenied, toolName)
	}
	if e.cfg.Profile == config.ProfileReadOnly && !readOnly {
		return fmt.Errorf("%w: %s requires write/exec permissions (current profile: readonly)", ErrToolDenied, toolName)
	}
	if !e.allowRate() {
		return ErrRateLimited
	}
	return nil
}

// CheckPath validates filesystem access against allowed_paths / denied_paths and profile rules.
func (e *Engine) CheckPath(target string, write bool) error {
	if e.paused.Load() {
		return ErrPaused
	}
	if write && e.cfg.Profile == config.ProfileReadOnly {
		return fmt.Errorf("%w: write denied in readonly profile", ErrPathDenied)
	}
	norm, err := normalizePath(target)
	if err != nil {
		return fmt.Errorf("invalid path %q: %w", target, err)
	}
	for _, denied := range e.deniedPaths {
		if pathHasPrefix(norm, denied) {
			return fmt.Errorf("%w: %s is in denied_paths", ErrPathDenied, target)
		}
	}
	if len(e.allowedPaths) > 0 {
		ok := false
		for _, allowed := range e.allowedPaths {
			if pathHasPrefix(norm, allowed) {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("%w: %s is outside allowed_paths", ErrPathDenied, target)
		}
	}
	if write && e.cfg.Profile == config.ProfileBalanced {
		switch runtime.GOOS {
		case "windows":
			for _, envKey := range []string{"WINDIR", "ProgramFiles", "ProgramFiles(x86)"} {
				if dir := os.Getenv(envKey); dir != "" {
					if normDir, err := normalizePath(dir); err == nil && pathHasPrefix(norm, normDir) {
						return fmt.Errorf("%w: writes to %s blocked in balanced profile", ErrPathDenied, dir)
					}
				}
			}
		case "linux":
			for _, protected := range []string{"/bin", "/boot", "/dev", "/etc", "/lib", "/lib64", "/proc", "/root", "/sbin", "/sys", "/usr"} {
				if pathHasPrefix(norm, protected) {
					return fmt.Errorf("%w: writes to %s blocked in balanced profile", ErrPathDenied, protected)
				}
			}
		}
	}
	return nil
}

// CheckCommand validates a shell command against profile safety rules.
func (e *Engine) CheckCommand(cmd string) error {
	if e.paused.Load() {
		return ErrPaused
	}
	if e.cfg.Profile == config.ProfileReadOnly {
		return fmt.Errorf("%w: shell execution disabled in readonly profile", ErrToolDenied)
	}
	for _, rx := range e.balancedDeny {
		if rx.MatchString(cmd) {
			return fmt.Errorf("%w: matched safety rule %q", ErrCmdDenied, rx.String())
		}
	}
	return nil
}

func (e *Engine) allowRate() bool {
	if e.cfg.RateLimitPerMin <= 0 {
		return true
	}
	e.rateMu.Lock()
	defer e.rateMu.Unlock()

	now := time.Now()
	elapsed := now.Sub(e.rateLastRef).Seconds()
	e.rateLastRef = now

	ratePerSec := float64(e.cfg.RateLimitPerMin) / 60.0
	e.rateTokens += elapsed * ratePerSec
	maxTokens := float64(e.cfg.RateLimitPerMin)
	if e.rateTokens > maxTokens {
		e.rateTokens = maxTokens
	}
	if e.rateTokens < 1.0 {
		return false
	}
	e.rateTokens -= 1.0
	return true
}

// RecordAudit writes an AuditEvent to the JSONL audit log and the in-memory ring buffer.
func (e *Engine) RecordAudit(ev AuditEvent) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	if len(ev.Args) > 512 {
		ev.Args = ev.Args[:512] + "...(truncated)"
	}

	e.auditMu.Lock()
	defer e.auditMu.Unlock()

	if len(e.recent) >= e.recentCap {
		copy(e.recent, e.recent[1:])
		e.recent[len(e.recent)-1] = ev
	} else {
		e.recent = append(e.recent, ev)
	}

	if e.auditFile != nil {
		if b, err := json.Marshal(ev); err == nil {
			_, _ = e.auditFile.Write(append(b, '\n'))
		}
	}
}

// RecentAudit returns up to n most recent audit events (newest last).
func (e *Engine) RecentAudit(n int) []AuditEvent {
	e.auditMu.Lock()
	defer e.auditMu.Unlock()

	if n <= 0 || n > len(e.recent) {
		n = len(e.recent)
	}
	out := make([]AuditEvent, n)
	copy(out, e.recent[len(e.recent)-n:])
	return out
}

var winEnvVarRx = regexp.MustCompile(`%([A-Za-z0-9_()]+)%`)

func expandPathVars(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return p
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			p = filepath.Join(home, p[1:])
		}
	}
	p = winEnvVarRx.ReplaceAllStringFunc(p, func(m string) string {
		key := m[1 : len(m)-1]
		if val, ok := os.LookupEnv(key); ok {
			return val
		}
		return m
	})
	return os.ExpandEnv(p)
}

func normalizePath(p string) (string, error) {
	p = expandPathVars(p)
	abs, err := filepath.Abs(filepath.Clean(p))
	if err != nil {
		return "", err
	}
	current := abs
	var missing []string
	for {
		resolved, resolveErr := filepath.EvalSymlinks(current)
		if resolveErr == nil {
			abs = resolved
			for i := len(missing) - 1; i >= 0; i-- {
				abs = filepath.Join(abs, missing[i])
			}
			break
		}
		if !errors.Is(resolveErr, os.ErrNotExist) {
			return "", fmt.Errorf("resolve path %q: %w", current, resolveErr)
		}
		if _, lstatErr := os.Lstat(current); lstatErr == nil {
			return "", fmt.Errorf("resolve existing path %q: %w", current, resolveErr)
		} else if !errors.Is(lstatErr, os.ErrNotExist) {
			return "", fmt.Errorf("inspect path %q: %w", current, lstatErr)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", fmt.Errorf("resolve path %q: %w", abs, resolveErr)
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
	if runtime.GOOS == "windows" {
		abs = strings.ToLower(abs)
	}
	return abs, nil
}

func pathHasPrefix(path, prefix string) bool {
	if path == prefix {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(prefix, sep) {
		prefix += sep
	}
	return strings.HasPrefix(path, prefix)
}
