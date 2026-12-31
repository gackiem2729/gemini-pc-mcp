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

// Register adds the Antigravity bridge tool pack (agy_list_capabilities,
// agy_list_conversations, agy_get_conversation_context, agy_run_task,
// agy_task_status, agy_cancel_task) and connects it to the policy kill-switch.
// If runner is nil, a default CLIRunner is constructed from cfg.
func Register(srv *mcp.Server, deps tools.Dependencies, cfg config.AntigravityConfig, runner Runner) *JobManager {
	cliDir, appDir := defaultAntigravityDirs()
	return registerWithDirs(srv, deps, cfg, runner, cliDir, appDir)
}

func registerWithDirs(srv *mcp.Server, deps tools.Dependencies, cfg config.AntigravityConfig, runner Runner, cliDir, appDir string) *JobManager {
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
	registerListConversations(srv, deps, cfg, runner, cliDir, appDir)
	registerGetConversationContext(srv, deps, cliDir, appDir)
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
	Workspace string `json:"workspace,omitempty" jsonschema:"Optional workspace directory to scope CLI conversation listing"`
	Source    string `json:"source,omitempty" jsonschema:"Store to list: 'all' (default, CLI + Desktop App), 'cli', or 'app'"`
	Sort      string `json:"sort,omitempty" jsonschema:"Sort order: 'recent' (default, newest first), 'size', or 'age'"`
	Limit     *int   `json:"limit,omitempty" jsonschema:"Maximum number of conversations to return (default 20; 0 = all)"`
	Query     string `json:"query,omitempty" jsonschema:"Optional case-insensitive substring filter on conversation ID, title, status, source, or artifact name"`
}

type listConversationsOutput struct {
	Count         int                `json:"count"`
	Conversations []ConversationInfo `json:"conversations"`
	Note          string             `json:"note,omitempty"`
}

func registerListConversations(srv *mcp.Server, deps tools.Dependencies, cfg config.AntigravityConfig, runner Runner, cliDir, appDir string) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "agy_list_conversations",
		Title:       "List Antigravity Conversations",
		Description: "List saved Antigravity conversations across both Antigravity CLI (source='cli') and Antigravity Desktop App (source='app'), including ID, title, modified time, size, and markdown artifacts. Use agy_get_conversation_context to load a compact summary of any conversation into Gemini Spark. Strictly read-only.",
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

		src := strings.ToLower(strings.TrimSpace(in.Source))
		if src == "" {
			src = "all"
		}
		if src != "all" && src != ConversationSourceCLI && src != ConversationSourceApp {
			return listConversationsOutput{}, fmt.Errorf("invalid source %q: must be 'all', 'cli', or 'app'", in.Source)
		}

		sortBy := strings.ToLower(strings.TrimSpace(in.Sort))
		if sortBy != "" && sortBy != "recent" && sortBy != "size" && sortBy != "age" {
			return listConversationsOutput{}, fmt.Errorf("invalid sort %q: must be 'recent', 'size', or 'age'", in.Sort)
		}

		limit := 20
		if in.Limit != nil {
			if *in.Limit < 0 {
				return listConversationsOutput{}, errors.New("limit must be >= 0")
			}
			limit = *in.Limit
		}

		var cliList, appList []ConversationInfo
		var cliErr error
		if src == "all" || src == ConversationSourceCLI {
			cliSort := sortBy
			if cliSort == "recent" {
				cliSort = ""
			}
			// Pull all CLI rows before merging/filtering so limit applies to the unified result.
			convs, _, err := runner.ListConversations(ctx, ListConversationsOptions{
				Workspace: workspace,
				Sort:      cliSort,
				Limit:     0,
			})
			if err != nil {
				cliErr = err
			} else {
				cliList = convs
			}
			// Enrich CLI list with local brain artifacts if present (or fallback if CLI call failed).
			localCLI := listLocalConversations(ConversationSourceCLI, cliDir)
			if len(cliList) == 0 && len(localCLI) > 0 {
				cliList = localCLI
			} else if len(localCLI) > 0 {
				artMap := make(map[string][]string, len(localCLI))
				for _, lc := range localCLI {
					artMap[lc.ID] = lc.Artifacts
				}
				for i := range cliList {
					if len(cliList[i].Artifacts) == 0 {
						cliList[i].Artifacts = artMap[cliList[i].ID]
					}
				}
			}
		}
		if src == "all" || src == ConversationSourceApp {
			appList = listLocalConversations(ConversationSourceApp, appDir)
		}

		if src == ConversationSourceCLI && cliErr != nil && len(cliList) == 0 {
			return listConversationsOutput{}, cliErr
		}

		merged := mergeConversations(cliList, appList, src, in.Query, sortBy, limit)
		out := listConversationsOutput{
			Count:         len(merged),
			Conversations: merged,
		}
		if cliErr != nil && src == "all" {
			out.Note = fmt.Sprintf("CLI listing unavailable (%v); showing local Desktop App conversations.", cliErr)
		}
		return out, nil
	})
}

type getConversationContextInput struct {
	ConversationID   string `json:"conversation_id" jsonschema:"Exact Antigravity conversation ID (from agy_list_conversations)"`
	Source           string `json:"source,omitempty" jsonschema:"Optional store hint: 'all' (default), 'cli', or 'app'"`
	MaxTurns         int    `json:"max_turns,omitempty" jsonschema:"Maximum recent user/assistant messages to include (default 12, max 40)"`
	MaxChars         int    `json:"max_chars,omitempty" jsonschema:"Total character budget to protect token usage (default 12000, max 32000)"`
	IncludeArtifacts *bool  `json:"include_artifacts,omitempty" jsonschema:"Include compact excerpts of markdown artifacts in the conversation (default true)"`
	ArtifactName     string `json:"artifact_name,omitempty" jsonschema:"Optional single .md artifact filename (from agy_list_conversations) to read in full within max_chars"`
}

func registerGetConversationContext(srv *mcp.Server, deps tools.Dependencies, cliDir, appDir string) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "agy_get_conversation_context",
		Title:       "Read Compact Antigravity Conversation Context",
		Description: "Load a token-efficient context pack from a saved Antigravity CLI or Desktop App conversation: original first request, last N user/assistant messages (strips thinking, tool calls, and raw tool outputs), plus markdown artifact list/excerpts. Use this instead of reading raw transcript.jsonl files. Strictly read-only.",
		Annotations: &mcp.ToolAnnotations{
			Title:         "Read Compact Antigravity Conversation Context",
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(_ context.Context, in getConversationContextInput) (ConversationContext, error) {
		includeArts := true
		if in.IncludeArtifacts != nil {
			includeArts = *in.IncludeArtifacts
		}
		return readConversationContext(ContextOptions{
			ConversationID:   in.ConversationID,
			Source:           in.Source,
			MaxTurns:         in.MaxTurns,
			MaxChars:         in.MaxChars,
			IncludeArtifacts: includeArts,
			ArtifactName:     in.ArtifactName,
		}, cliDir, appDir)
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
