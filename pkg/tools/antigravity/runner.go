package antigravity

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultMaxSummaryBytes = 16384

// ConversationInfo represents a saved Antigravity conversation (from CLI or Desktop App).
type ConversationInfo struct {
	ID        string   `json:"id"`
	Source    string   `json:"source,omitempty"` // "cli" or "app"
	Size      string   `json:"size,omitempty"`
	Modified  string   `json:"modified,omitempty"`
	Status    string   `json:"status,omitempty"`
	Title     string   `json:"title,omitempty"`
	Artifacts []string `json:"artifacts,omitempty"`
}

// ListConversationsOptions configures listing Antigravity conversations.
type ListConversationsOptions struct {
	Workspace string
	Source    string // "all" (default), "cli", or "app"
	Sort      string // "recent" (default), "size", or "age"
	Limit     int    // default 20; 0 = all
	Query     string // optional case-insensitive substring match on ID, title, status, or artifact name
}

// RunRequest describes a single Antigravity execution task.
type RunRequest struct {
	Prompt         string
	Workspace      string
	ConversationID string
	ContinueLatest bool
	Project        string
	AllowedMCPs    []string
	Model          string
	Effort         string
	Timeout        time.Duration
}

// RunResult captures the final summarized output of an Antigravity run.
type RunResult struct {
	Summary   string `json:"summary"`
	ExitCode  int    `json:"exit_code"`
	Truncated bool   `json:"truncated,omitempty"`
}

// Runner abstracts how gemini-pc-mcp invokes the local Antigravity runtime
// (default: `agy` CLI headless mode; extensible to Python SDK later).
type Runner interface {
	Available(ctx context.Context) (ok bool, detail string)
	ListConversations(ctx context.Context, opts ListConversationsOptions) ([]ConversationInfo, string, error)
	Run(ctx context.Context, req RunRequest, onProgress func(line string)) (RunResult, error)
}

// CLIRunner invokes the Antigravity CLI (`agy`) in headless print mode (`-p`).
type CLIRunner struct {
	CLIPath         string
	MaxSummaryBytes int
}

// NewCLIRunner returns a Runner backed by the local `agy` CLI binary.
func NewCLIRunner(cliPath string, maxSummaryBytes int) *CLIRunner {
	if maxSummaryBytes <= 0 {
		maxSummaryBytes = defaultMaxSummaryBytes
	}
	return &CLIRunner{
		CLIPath:         strings.TrimSpace(cliPath),
		MaxSummaryBytes: maxSummaryBytes,
	}
}

func (r *CLIRunner) resolveBinary() (string, error) {
	if r.CLIPath != "" {
		if _, err := os.Stat(r.CLIPath); err != nil {
			return "", fmt.Errorf("configured antigravity.cli_path %q not found: %w", r.CLIPath, err)
		}
		return r.CLIPath, nil
	}
	if p, err := exec.LookPath("agy"); err == nil {
		return p, nil
	}
	var candidates []string
	if runtime.GOOS == "windows" {
		if localApp := os.Getenv("LOCALAPPDATA"); localApp != "" {
			candidates = append(candidates,
				filepath.Join(localApp, "agy", "bin", "agy.exe"),
				filepath.Join(localApp, "agy", "bin", "agy.cmd"),
				filepath.Join(localApp, "Programs", "Antigravity", "bin", "agy.exe"),
				filepath.Join(localApp, "Programs", "Antigravity", "bin", "agy.cmd"),
			)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates,
			filepath.Join(home, ".local", "bin", "agy"),
			filepath.Join(home, ".gemini", "antigravity", "bin", "agy.exe"),
			filepath.Join(home, ".gemini", "antigravity", "bin", "agy"),
		)
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c, nil
		}
	}
	return "", errors.New("agy CLI binary not found in PATH (install Antigravity CLI or set antigravity.cli_path in config.yaml)")
}

// Available reports whether `agy` is installed and signed in.
func (r *CLIRunner) Available(ctx context.Context) (bool, string) {
	bin, err := r.resolveBinary()
	if err != nil {
		return false, err.Error()
	}
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(checkCtx, bin, "login", "--status")
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return false, fmt.Sprintf("agy found at %s, but not authenticated (run `agy login`): %s", bin, msg)
	}
	return true, fmt.Sprintf("agy CLI ready (%s)", bin)
}

func buildConcisePrompt(req RunRequest) string {
	var b strings.Builder
	b.WriteString("You are executing a delegated task from a remote Gemini Spark client via gemini-pc-mcp.\n")
	b.WriteString("Rules:\n")
	b.WriteString("- Return a concise, structured summary (key results, numbers, modified file paths, or error reasons). Do NOT dump large raw JSON or verbose logs.\n")
	if len(req.AllowedMCPs) > 0 {
		b.WriteString("- Prefer using only these authorized local MCP servers if needed: ")
		b.WriteString(strings.Join(req.AllowedMCPs, ", "))
		b.WriteString(".\n")
	}
	b.WriteString("\nTask:\n")
	b.WriteString(strings.TrimSpace(req.Prompt))
	return b.String()
}

// conversationRowRx parses rows printed by `agy conversations list`:
// ID  SIZE  MODIFIED  STATUS  TITLE
var conversationRowRx = regexp.MustCompile(`^([0-9a-fA-F-]{8,})\s+(\S+\s+[KMGT]?B)\s+(\d{4}-\d{2}-\d{2}\s+\d{2}:\d{2})\s+(\S+)\s*(.*)$`)

func parseConversationsOutput(raw, query string) []ConversationInfo {
	q := strings.ToLower(strings.TrimSpace(query))
	var out []ConversationInfo
	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		m := conversationRowRx.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		info := ConversationInfo{
			ID:       m[1],
			Source:   ConversationSourceCLI,
			Size:     strings.TrimSpace(m[2]),
			Modified: strings.TrimSpace(m[3]),
			Status:   strings.TrimSpace(m[4]),
			Title:    strings.TrimSpace(m[5]),
		}
		if q != "" {
			if !strings.Contains(strings.ToLower(info.ID), q) &&
				!strings.Contains(strings.ToLower(info.Title), q) &&
				!strings.Contains(strings.ToLower(info.Status), q) {
				continue
			}
		}
		out = append(out, info)
	}
	return out
}

// ListConversations invokes `agy conversations list` (strictly read-only) and parses saved sessions.
func (r *CLIRunner) ListConversations(ctx context.Context, opts ListConversationsOptions) ([]ConversationInfo, string, error) {
	bin, err := r.resolveBinary()
	if err != nil {
		return nil, "", err
	}

	args := []string{"conversations", "list"}
	if s := strings.ToLower(strings.TrimSpace(opts.Sort)); s == "size" || s == "age" {
		args = append(args, "--sort", s)
	}
	if opts.Limit >= 0 {
		args = append(args, "--limit", strconv.Itoa(opts.Limit))
	}

	listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(listCtx, bin, args...)
	if strings.TrimSpace(opts.Workspace) != "" {
		cmd.Dir = opts.Workspace
	}
	outBytes, err := cmd.CombinedOutput()
	raw := strings.TrimSpace(string(outBytes))
	if err != nil {
		if raw != "" {
			return nil, raw, fmt.Errorf("agy conversations list failed: %s", raw)
		}
		return nil, "", fmt.Errorf("agy conversations list failed: %w", err)
	}
	parsed := parseConversationsOutput(raw, opts.Query)
	return parsed, raw, nil
}

func buildScopedSettingsFile(allowedMCPs []string) (string, func(), error) {
	var allowRules []string
	for _, m := range allowedMCPs {
		name := strings.TrimSpace(m)
		if name == "" || strings.ContainsAny(name, "/*()") {
			continue
		}
		allowRules = append(allowRules, fmt.Sprintf("mcp(%s/*)", name))
	}
	if len(allowRules) == 0 {
		return "", func() {}, nil
	}
	payload := map[string]any{
		"permissions": map[string]any{
			"allow": allowRules,
		},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", func() {}, err
	}
	f, err := os.CreateTemp("", "gemini-pc-mcp-agy-settings-*.json")
	if err != nil {
		return "", func() {}, err
	}
	path := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", func() {}, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", func() {}, err
	}
	return path, func() { _ = os.Remove(path) }, nil
}

// Run executes a single non-interactive Antigravity turn using `agy -p`.
func (r *CLIRunner) Run(ctx context.Context, req RunRequest, onProgress func(line string)) (RunResult, error) {
	bin, err := r.resolveBinary()
	if err != nil {
		return RunResult{}, err
	}

	args := []string{
		"-p", buildConcisePrompt(req),
		"--output-format", "text",
		"--disable-slash-commands",
	}
	settingsPath, cleanupSettings, err := buildScopedSettingsFile(req.AllowedMCPs)
	if err != nil {
		return RunResult{}, fmt.Errorf("create scoped agy settings: %w", err)
	}
	defer cleanupSettings()
	if settingsPath != "" {
		args = append(args, "--settings", settingsPath)
	}
	if cid := strings.TrimSpace(req.ConversationID); cid != "" {
		args = append(args, "--conversation", cid)
	} else if req.ContinueLatest {
		args = append(args, "--continue")
	}
	if proj := strings.TrimSpace(req.Project); proj != "" {
		args = append(args, "--project", proj)
	}
	if m := strings.TrimSpace(req.Model); m != "" {
		args = append(args, "--model", m)
	}
	if e := strings.TrimSpace(req.Effort); e != "" {
		args = append(args, "--effort", e)
	}
	if req.Timeout > 0 {
		args = append(args, "--print-timeout", req.Timeout.Round(time.Second).String())
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	if req.Workspace != "" {
		cmd.Dir = req.Workspace
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return RunResult{}, fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return RunResult{}, fmt.Errorf("stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return RunResult{}, fmt.Errorf("start agy CLI: %w", err)
	}

	var mu sync.Mutex
	var outBuf, errBuf bytes.Buffer
	maxCap := r.MaxSummaryBytes * 2

	readStream := func(rd io.Reader, dst *bytes.Buffer, report bool) {
		sc := bufio.NewScanner(rd)
		sc.Buffer(make([]byte, 0, 64*1024), 512*1024)
		for sc.Scan() {
			line := sc.Text()
			mu.Lock()
			if dst.Len() < maxCap {
				dst.WriteString(line)
				dst.WriteByte('\n')
			}
			mu.Unlock()
			if report && onProgress != nil {
				trimmed := strings.TrimSpace(line)
				if trimmed != "" {
					onProgress(trimmed)
				}
			}
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		readStream(stdout, &outBuf, true)
	}()
	go func() {
		defer wg.Done()
		readStream(stderr, &errBuf, false)
	}()

	wg.Wait()
	waitErr := cmd.Wait()

	var res RunResult
	text := strings.TrimSpace(outBuf.String())
	if text == "" {
		text = strings.TrimSpace(errBuf.String())
	}
	if len(text) > r.MaxSummaryBytes {
		text = text[:r.MaxSummaryBytes] + "\n...[truncated for token efficiency]..."
		res.Truncated = true
	}
	res.Summary = text

	if waitErr != nil {
		if ctx.Err() != nil {
			res.ExitCode = -1
			return res, ctx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			if res.Summary != "" {
				return res, fmt.Errorf("agy exited with code %d: %s", res.ExitCode, res.Summary)
			}
			return res, fmt.Errorf("agy exited with code %d", res.ExitCode)
		}
		return res, waitErr
	}
	return res, nil
}
