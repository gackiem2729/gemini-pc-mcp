package antigravity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

// Register adds the Antigravity bridge tool pack (agy_list_capabilities, agy_run_task,
// agy_task_status, agy_cancel_task) and connects it to the policy kill-switch.
// If runner is nil, a default CLIRunner is constructed from cfg.
func Register(srv *mcp.Server, deps tools.Dependencies, cfg config.AntigravityConfig, runner Runner) *JobManager {
	if !cfg.EnabledActive() {
		return nil
	}
	if runner == nil {
		runner = NewCLIRunner(cfg.CLIPath, defaultMaxSummaryBytes)
	}
	mgr := NewJobManager(runner, cfg.MaxConcurrentJobs)

	if deps.Policy != nil {
		deps.Policy.OnPause(func(paused bool) {
			if paused {
				mgr.CancelAll()
			}
		})
	}

	registerListCapabilities(srv, deps, cfg, runner, mgr)
	registerListConversations(srv, deps, cfg, runner)
	registerRunTask(srv, deps, cfg, mgr)
	registerTaskStatus(srv, deps, mgr)
	registerCancelTask(srv, deps, mgr)
	return mgr
}

type emptyInput struct{}

type capabilitiesOutput struct {
	Available          bool          `json:"available"`
	StatusDetail       string        `json:"status_detail"`
	Backend            string        `json:"backend"`
	AllowedMCPs        []string      `json:"allowed_mcps"`
	DefaultWorkspace   string        `json:"default_workspace,omitempty"`
	AllowedWorkspaces  []string      `json:"allowed_workspaces,omitempty"`
	DefaultModel       string        `json:"default_model,omitempty"`
	DefaultEffort      string        `json:"default_effort,omitempty"`
	MaxConcurrentJobs  int           `json:"max_concurrent_jobs"`
	DefaultSyncWaitSec int           `json:"default_sync_wait_sec"`
	RecentJobs         []JobSnapshot `json:"recent_jobs,omitempty"`
}

func registerListCapabilities(srv *mcp.Server, deps tools.Dependencies, cfg config.AntigravityConfig, runner Runner, mgr *JobManager) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "agy_list_capabilities",
		Title:       "List Antigravity Bridge Capabilities",
		Description: "Check whether the local Antigravity runtime is ready, list authorized local MCP servers (e.g. Revit/BIM) available via Antigravity, allowed workspaces, and recent jobs. Call this before delegating complex local MCP tasks via agy_run_task.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "List Antigravity Bridge Capabilities",
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, _ emptyInput) (capabilitiesOutput, error) {
		ok, detail := runner.Available(ctx)
		return capabilitiesOutput{
			Available:          ok,
			StatusDetail:       detail,
			Backend:            cfg.Backend,
			AllowedMCPs:        cfg.AllowedMCPs,
			DefaultWorkspace:   cfg.DefaultWorkspace,
			AllowedWorkspaces:  cfg.AllowedWorkspaces,
			DefaultModel:       cfg.DefaultModel,
			DefaultEffort:      cfg.DefaultEffort,
			MaxConcurrentJobs:  cfg.MaxConcurrentJobs,
			DefaultSyncWaitSec: cfg.DefaultSyncWaitSec,
			RecentJobs:         mgr.ListJobs(),
		}, nil
	})
}

type listConversationsInput struct {
	Workspace string `json:"workspace,omitempty" jsonschema:"Optional workspace directory to scope conversation listing"`
	Sort      string `json:"sort,omitempty" jsonschema:"Sort order: 'size' (default) or 'age'"`
	Limit     *int   `json:"limit,omitempty" jsonschema:"Maximum number of conversations to return (default 20; 0 = all)"`
	Query     string `json:"query,omitempty" jsonschema:"Optional case-insensitive substring filter on conversation ID, title, or status"`
}

type listConversationsOutput struct {
	Count         int                `json:"count"`
	Conversations []ConversationInfo `json:"conversations"`
	RawOutput     string             `json:"raw_output,omitempty"`
}

func registerListConversations(srv *mcp.Server, deps tools.Dependencies, cfg config.AntigravityConfig, runner Runner) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "agy_list_conversations",
		Title:       "List Antigravity Conversations",
		Description: "List saved Antigravity conversations (ID, title, status, modified time, size) so Gemini Spark can pick an exact conversation_id to resume via agy_run_task. Strictly read-only.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "List Antigravity Conversations",
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in listConversationsInput) (listConversationsOutput, error) {
		workspace := strings.TrimSpace(in.Workspace)
		if workspace == "" {
			workspace = strings.TrimSpace(cfg.DefaultWorkspace)
		}
		if workspace != "" {
			if err := deps.Policy.CheckPath(workspace, false); err != nil {
				return listConversationsOutput{}, fmt.Errorf("workspace denied by policy: %w", err)
			}
			if err := checkAllowedWorkspace(workspace, cfg.AllowedWorkspaces); err != nil {
				return listConversationsOutput{}, err
			}
		}

		sortBy := strings.ToLower(strings.TrimSpace(in.Sort))
		if sortBy != "" && sortBy != "size" && sortBy != "age" {
			return listConversationsOutput{}, fmt.Errorf("invalid sort %q: must be 'size' or 'age'", in.Sort)
		}

		limit := 20
		if in.Limit != nil {
			if *in.Limit < 0 {
				return listConversationsOutput{}, errors.New("limit must be >= 0")
			}
			limit = *in.Limit
		}

		convs, raw, err := runner.ListConversations(ctx, ListConversationsOptions{
			Workspace: workspace,
			Sort:      sortBy,
			Limit:     limit,
			Query:     in.Query,
		})
		if err != nil {
			return listConversationsOutput{}, err
		}
		out := listConversationsOutput{
			Count:         len(convs),
			Conversations: convs,
		}
		if len(convs) == 0 && raw != "" {
			out.RawOutput = raw
		}
		return out, nil
	})
}

type runTaskInput struct {
	Prompt         string   `json:"prompt" jsonschema:"Clear, self-contained task brief for Antigravity to execute using local MCP servers or workspace tools"`
	Workspace      string   `json:"workspace,omitempty" jsonschema:"Optional workspace directory path (defaults to antigravity.default_workspace or current dir)"`
	ConversationID string   `json:"conversation_id,omitempty" jsonschema:"Optional exact Antigravity conversation ID (from agy_list_conversations) to resume and continue in-place; omit for a fresh low-token context"`
	ContinueLatest bool     `json:"continue_latest,omitempty" jsonschema:"Resume the most recent conversation in the target workspace (cannot be combined with conversation_id)"`
	Project        string   `json:"project,omitempty" jsonschema:"Optional Antigravity project ID or name (--project)"`
	MCPs           []string `json:"mcps,omitempty" jsonschema:"Optional subset of allowed local MCP servers to scope this task to"`
	Model          string   `json:"model,omitempty" jsonschema:"Optional model override passed to Antigravity (e.g. flash for routine queries, pro for complex tasks)"`
	Effort         string   `json:"effort,omitempty" jsonschema:"Optional reasoning effort: low, medium, or high"`
	WaitSec        int      `json:"wait_sec,omitempty" jsonschema:"Seconds to wait synchronously before returning an async job_id (default 25, max 45; set 0 for immediate async)"`
	TimeoutSec     int      `json:"timeout_sec,omitempty" jsonschema:"Maximum execution timeout in seconds (default 300, max 1200)"`
}

func registerRunTask(srv *mcp.Server, deps tools.Dependencies, cfg config.AntigravityConfig, mgr *JobManager) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "agy_run_task",
		Title:       "Delegate Task to Antigravity",
		Description: "Delegate a complex multi-step or local-MCP task (such as Revit/BIM operations or multi-file analysis) to Antigravity on the host PC. Optionally target an existing session via conversation_id (from agy_list_conversations) or continue_latest=true; omit both for a fresh low-token context. Waits up to wait_sec (default 25s) synchronously and returns the final summary immediately if finished; otherwise returns status='running' with a job_id for agy_task_status polling.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Delegate Task to Antigravity",
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			IdempotentHint:  false,
			OpenWorldHint:   tools.BoolPtr(true),
		},
	}, func(ctx context.Context, in runTaskInput) (JobSnapshot, error) {
		prompt := strings.TrimSpace(in.Prompt)
		if prompt == "" {
			return JobSnapshot{}, errors.New("prompt is required")
		}
		convID := strings.TrimSpace(in.ConversationID)
		if convID != "" && in.ContinueLatest {
			return JobSnapshot{}, errors.New("conversation_id and continue_latest cannot both be set")
		}

		workspace := strings.TrimSpace(in.Workspace)
		if workspace == "" {
			workspace = strings.TrimSpace(cfg.DefaultWorkspace)
		}
		if workspace == "" {
			workspace, _ = os.Getwd()
		}
		if workspace != "" {
			if err := deps.Policy.CheckPath(workspace, false); err != nil {
				return JobSnapshot{}, fmt.Errorf("workspace denied by policy: %w", err)
			}
			if err := checkAllowedWorkspace(workspace, cfg.AllowedWorkspaces); err != nil {
				return JobSnapshot{}, err
			}
		}

		mcps, err := validateRequestedMCPs(in.MCPs, cfg.AllowedMCPs)
		if err != nil {
			return JobSnapshot{}, err
		}

		model := strings.TrimSpace(in.Model)
		if model == "" {
			model = cfg.DefaultModel
		}
		effort := strings.TrimSpace(in.Effort)
		if effort == "" {
			effort = cfg.DefaultEffort
		}

		waitSec := in.WaitSec
		if waitSec == 0 {
			waitSec = cfg.DefaultSyncWaitSec
		}
		if waitSec < 0 {
			waitSec = 0
		}
		if waitSec > 45 {
			waitSec = 45
		}

		timeoutSec := in.TimeoutSec
		if timeoutSec <= 0 {
			timeoutSec = cfg.DefaultTimeoutSec
		}
		if timeoutSec > 1200 {
			timeoutSec = 1200
		}

		return mgr.Start(ctx, RunRequest{
			Prompt:         prompt,
			Workspace:      workspace,
			ConversationID: convID,
			ContinueLatest: in.ContinueLatest,
			Project:        strings.TrimSpace(in.Project),
			AllowedMCPs:    mcps,
			Model:          model,
			Effort:         effort,
			Timeout:        time.Duration(timeoutSec) * time.Second,
		}, time.Duration(waitSec)*time.Second)
	})
}

type taskStatusInput struct {
	JobID   string `json:"job_id" jsonschema:"Job ID returned by agy_run_task"`
	WaitSec int    `json:"wait_sec,omitempty" jsonschema:"Optional long-poll wait in seconds until job finishes (default 20, max 45; set 0 for immediate status)"`
}

func registerTaskStatus(srv *mcp.Server, deps tools.Dependencies, mgr *JobManager) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "agy_task_status",
		Title:       "Check Antigravity Task Status",
		Description: "Check the status, recent progress, or final summary of a background Antigravity job. Uses long-polling (default 20s) to minimize polling turns.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "Check Antigravity Task Status",
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in taskStatusInput) (JobSnapshot, error) {
		jobID := strings.TrimSpace(in.JobID)
		if jobID == "" {
			return JobSnapshot{}, errors.New("job_id is required")
		}
		waitSec := in.WaitSec
		if waitSec == 0 {
			waitSec = 20
		}
		if waitSec < 0 {
			waitSec = 0
		}
		if waitSec > 45 {
			waitSec = 45
		}
		return mgr.Status(ctx, jobID, time.Duration(waitSec)*time.Second)
	})
}

type cancelTaskInput struct {
	JobID string `json:"job_id" jsonschema:"Job ID of the running Antigravity task to cancel"`
}

func registerCancelTask(srv *mcp.Server, deps tools.Dependencies, mgr *JobManager) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "agy_cancel_task",
		Title:       "Cancel Antigravity Task",
		Description: "Immediately cancel a running Antigravity job and terminate its subprocess.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Cancel Antigravity Task",
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(_ context.Context, in cancelTaskInput) (JobSnapshot, error) {
		jobID := strings.TrimSpace(in.JobID)
		if jobID == "" {
			return JobSnapshot{}, errors.New("job_id is required")
		}
		return mgr.Cancel(jobID)
	})
}

func checkAllowedWorkspace(target string, allowed []string) error {
	if len(allowed) == 0 {
		return nil
	}
	absTarget, err := filepath.Abs(filepath.Clean(target))
	if err != nil {
		return fmt.Errorf("invalid workspace %q: %w", target, err)
	}
	if runtime.GOOS == "windows" {
		absTarget = strings.ToLower(absTarget)
	}
	for _, root := range allowed {
		absRoot, err := filepath.Abs(filepath.Clean(root))
		if err != nil {
			continue
		}
		if runtime.GOOS == "windows" {
			absRoot = strings.ToLower(absRoot)
		}
		if absTarget == absRoot {
			return nil
		}
		sep := string(filepath.Separator)
		if !strings.HasSuffix(absRoot, sep) {
			absRoot += sep
		}
		if strings.HasPrefix(absTarget, absRoot) {
			return nil
		}
	}
	return fmt.Errorf("workspace %q is outside antigravity.allowed_workspaces", target)
}

func validateRequestedMCPs(requested, allowed []string) ([]string, error) {
	if len(requested) == 0 {
		return allowed, nil
	}
	if len(allowed) == 0 {
		return requested, nil
	}
	allowedSet := make(map[string]string, len(allowed))
	for _, m := range allowed {
		allowedSet[strings.ToLower(strings.TrimSpace(m))] = strings.TrimSpace(m)
	}
	out := make([]string, 0, len(requested))
	for _, req := range requested {
		key := strings.ToLower(strings.TrimSpace(req))
		if key == "" {
			continue
		}
		canon, ok := allowedSet[key]
		if !ok {
			return nil, fmt.Errorf("MCP server %q is not in antigravity.allowed_mcps", req)
		}
		out = append(out, canon)
	}
	return out, nil
}
