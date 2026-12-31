package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

type mockRunner struct {
	available bool
	detail    string
	listFn    func(ctx context.Context, opts ListConversationsOptions) ([]ConversationInfo, string, error)
	runFn     func(ctx context.Context, req RunRequest, onProgress func(string)) (RunResult, error)
}

func (m *mockRunner) Available(_ context.Context) (bool, string) {
	return m.available, m.detail
}

func (m *mockRunner) ListConversations(ctx context.Context, opts ListConversationsOptions) ([]ConversationInfo, string, error) {
	if m.listFn != nil {
		return m.listFn(ctx, opts)
	}
	return nil, "", nil
}

func (m *mockRunner) Run(ctx context.Context, req RunRequest, onProgress func(string)) (RunResult, error) {
	if m.runFn != nil {
		return m.runFn(ctx, req, onProgress)
	}
	return RunResult{Summary: "done"}, nil
}

func setupTestBridge(t *testing.T, agyCfg config.AntigravityConfig, polMutate func(*config.PolicyConfig), runner Runner) (*mcp.ClientSession, *policy.Engine, *JobManager) {
	t.Helper()
	return setupTestBridgeDirs(t, agyCfg, polMutate, runner, t.TempDir(), t.TempDir())
}

func setupTestBridgeDirs(t *testing.T, agyCfg config.AntigravityConfig, polMutate func(*config.PolicyConfig), runner Runner, cliDir, appDir string) (*mcp.ClientSession, *policy.Engine, *JobManager) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Policy.AuditLogPath = ""
	if polMutate != nil {
		polMutate(&cfg.Policy)
	}
	pol, err := policy.New(cfg.Policy)
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}
	t.Cleanup(func() { _ = pol.Close() })

	srv := mcp.NewServer(&mcp.Implementation{Name: "test-agy", Version: "0.1.0"}, nil)
	deps := tools.Dependencies{
		Policy:    pol,
		Transport: "http",
		Registry:  tools.NewRegistry(),
	}
	mgr := registerWithDirs(srv, deps, agyCfg, runner, cliDir, appDir)
	t.Cleanup(func() {
		if mgr != nil {
			mgr.CancelAll()
		}
	})

	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, pol, mgr
}

func decodeResult[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatalf("empty tool result: %+v", res)
	}
	if res.IsError {
		t.Fatalf("unexpected tool error: %+v", res.Content)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected TextContent, got %T", res.Content[0])
	}
	var out T
	if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
		t.Fatalf("unmarshal result %q: %v", tc.Text, err)
	}
	return out
}

func TestSyncCompletionInSingleTurn(t *testing.T) {
	tmp := t.TempDir()
	agyCfg := config.DefaultConfig().Antigravity
	agyCfg.DefaultWorkspace = tmp
	agyCfg.DefaultSyncWaitSec = 2

	runner := &mockRunner{
		available: true,
		detail:    "mock agy ready",
		runFn: func(_ context.Context, req RunRequest, onProgress func(string)) (RunResult, error) {
			onProgress("inspecting Revit model")
			return RunResult{Summary: "Found 42 structural columns"}, nil
		},
	}

	session, _, _ := setupTestBridge(t, agyCfg, nil, runner)
	ctx := context.Background()

	capRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "agy_list_capabilities"})
	if err != nil {
		t.Fatalf("agy_list_capabilities: %v", err)
	}
	caps := decodeResult[capabilitiesOutput](t, capRes)
	if !caps.Available || len(caps.AllowedMCPs) == 0 {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}

	runRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "agy_run_task",
		Arguments: map[string]any{
			"prompt": "Count structural columns",
			"mcps":   []string{"deepbim-revit-2026"},
		},
	})
	if err != nil {
		t.Fatalf("agy_run_task: %v", err)
	}
	snap := decodeResult[JobSnapshot](t, runRes)
	if snap.Status != JobStatusCompleted {
		t.Fatalf("expected completed, got %+v", snap)
	}
	if snap.Summary != "Found 42 structural columns" {
		t.Fatalf("unexpected summary: %q", snap.Summary)
	}
}

func TestAsyncTransitionLongPollingAndCancel(t *testing.T) {
	tmp := t.TempDir()
	agyCfg := config.DefaultConfig().Antigravity
	agyCfg.DefaultWorkspace = tmp
	agyCfg.MaxConcurrentJobs = 1

	release := make(chan struct{})
	runner := &mockRunner{
		available: true,
		runFn: func(ctx context.Context, _ RunRequest, onProgress func(string)) (RunResult, error) {
			onProgress("working...")
			select {
			case <-release:
				return RunResult{Summary: "export finished"}, nil
			case <-ctx.Done():
				return RunResult{}, ctx.Err()
			}
		},
	}

	session, _, _ := setupTestBridge(t, agyCfg, nil, runner)
	ctx := context.Background()

	// Start with wait_sec=1 -> transitions to async running.
	runRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "agy_run_task",
		Arguments: map[string]any{
			"prompt":   "Long export",
			"wait_sec": 1,
		},
	})
	if err != nil {
		t.Fatalf("agy_run_task: %v", err)
	}
	snap := decodeResult[JobSnapshot](t, runRes)
	if snap.Status != JobStatusRunning || snap.JobID == "" {
		t.Fatalf("expected running job with id, got %+v", snap)
	}

	// Second concurrent job must be rejected (max_concurrent_jobs=1).
	secondRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "agy_run_task",
		Arguments: map[string]any{
			"prompt":   "Second job",
			"wait_sec": 1,
		},
	})
	if err == nil && (secondRes == nil || !secondRes.IsError) {
		t.Fatalf("expected concurrency limit error, got res=%+v", secondRes)
	}

	// Release job shortly after starting long-poll status check.
	go func() {
		time.Sleep(150 * time.Millisecond)
		close(release)
	}()

	statusRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "agy_task_status",
		Arguments: map[string]any{
			"job_id":   snap.JobID,
			"wait_sec": 5,
		},
	})
	if err != nil {
		t.Fatalf("agy_task_status: %v", err)
	}
	doneSnap := decodeResult[JobSnapshot](t, statusRes)
	if doneSnap.Status != JobStatusCompleted || doneSnap.Summary != "export finished" {
		t.Fatalf("expected completed via long-poll, got %+v", doneSnap)
	}
}

func TestCancelAndKillSwitch(t *testing.T) {
	tmp := t.TempDir()
	agyCfg := config.DefaultConfig().Antigravity
	agyCfg.DefaultWorkspace = tmp

	runner := &mockRunner{
		available: true,
		runFn: func(ctx context.Context, _ RunRequest, _ func(string)) (RunResult, error) {
			<-ctx.Done()
			return RunResult{}, ctx.Err()
		},
	}

	session, pol, _ := setupTestBridge(t, agyCfg, nil, runner)
	ctx := context.Background()

	runRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "agy_run_task",
		Arguments: map[string]any{
			"prompt":   "Hang until cancelled",
			"wait_sec": 1,
		},
	})
	if err != nil {
		t.Fatalf("agy_run_task: %v", err)
	}
	snap := decodeResult[JobSnapshot](t, runRes)

	// Engage global kill-switch -> must cancel running job automatically.
	pol.SetPaused(true)
	time.Sleep(150 * time.Millisecond)
	pol.SetPaused(false)

	stRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "agy_task_status",
		Arguments: map[string]any{
			"job_id":   snap.JobID,
			"wait_sec": 1,
		},
	})
	if err != nil {
		t.Fatalf("agy_task_status: %v", err)
	}
	after := decodeResult[JobSnapshot](t, stRes)
	if after.Status != JobStatusCancelled {
		t.Fatalf("expected cancelled after kill-switch, got %+v", after)
	}
}

func TestPolicyGuardsWorkspaceAndMCPs(t *testing.T) {
	tmp := t.TempDir()
	denied := filepath.Join(tmp, "secret")
	allowed := filepath.Join(tmp, "allowed")

	agyCfg := config.DefaultConfig().Antigravity
	agyCfg.AllowedWorkspaces = []string{allowed}
	agyCfg.AllowedMCPs = []string{"deepbim-revit-2026"}

	session, _, _ := setupTestBridge(t, agyCfg, func(p *config.PolicyConfig) {
		p.DeniedPaths = []string{denied}
	}, &mockRunner{available: true})
	ctx := context.Background()

	// 1. Denied workspace must fail.
	res1, err1 := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "agy_run_task",
		Arguments: map[string]any{
			"prompt":    "Read secrets",
			"workspace": denied,
		},
	})
	if err1 == nil && (res1 == nil || !res1.IsError) {
		t.Fatalf("expected denied workspace error, got %+v", res1)
	}

	// 2. Unauthorized MCP must fail.
	res2, err2 := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "agy_run_task",
		Arguments: map[string]any{
			"prompt":    "Call unauthorized MCP",
			"workspace": allowed,
			"mcps":      []string{"unauthorized-mcp"},
		},
	})
	if err2 == nil && (res2 == nil || !res2.IsError) {
		t.Fatalf("expected unauthorized MCP error, got %+v", res2)
	}
	if res2 != nil && len(res2.Content) > 0 {
		if tc, ok := res2.Content[0].(*mcp.TextContent); ok && !strings.Contains(tc.Text, "allowed_mcps") {
			t.Fatalf("unexpected error text: %q", tc.Text)
		}
	}
	_ = errors.New
}

func TestListConversationsAndTargeting(t *testing.T) {
	sample := `Saved conversations: 3 (total 117.1 MB)

ID                                    SIZE     MODIFIED          STATUS  TITLE
3c587aa5-f234-4b1e-9d04-3a1f8c2b9e41  81.3 MB  2026-11-20 14:30  idle    (untitled)
0f6f107f-c720-4c9a-8e12-7d4b1f9a2c08  21.6 MB  2026-11-20 14:32  idle    Revit structural model
9b2a4c11-e081-4f3d-a516-2e8c4b7d1a93  14.2 MB  2026-11-27 09:15  active  Fix cache miss`

	all := parseConversationsOutput(sample, "")
	if len(all) != 3 {
		t.Fatalf("expected 3 parsed conversations, got %d: %+v", len(all), all)
	}
	if all[1].ID != "0f6f107f-c720-4c9a-8e12-7d4b1f9a2c08" || all[1].Title != "Revit structural model" || all[1].Status != "idle" {
		t.Fatalf("unexpected parsed row: %+v", all[1])
	}
	filtered := parseConversationsOutput(sample, "revit")
	if len(filtered) != 1 || filtered[0].ID != "0f6f107f-c720-4c9a-8e12-7d4b1f9a2c08" {
		t.Fatalf("unexpected filtered result: %+v", filtered)
	}

	tmp := t.TempDir()
	agyCfg := config.DefaultConfig().Antigravity
	agyCfg.DefaultWorkspace = tmp

	var captured RunRequest
	runner := &mockRunner{
		available: true,
		listFn: func(_ context.Context, opts ListConversationsOptions) ([]ConversationInfo, string, error) {
			return parseConversationsOutput(sample, opts.Query), sample, nil
		},
		runFn: func(_ context.Context, req RunRequest, _ func(string)) (RunResult, error) {
			captured = req
			return RunResult{Summary: "resumed ok"}, nil
		},
	}

	session, _, _ := setupTestBridge(t, agyCfg, nil, runner)
	ctx := context.Background()

	listRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "agy_list_conversations",
		Arguments: map[string]any{
			"query": "revit",
		},
	})
	if err != nil {
		t.Fatalf("agy_list_conversations: %v", err)
	}
	listed := decodeResult[listConversationsOutput](t, listRes)
	if listed.Count != 1 || listed.Conversations[0].ID != "0f6f107f-c720-4c9a-8e12-7d4b1f9a2c08" {
		t.Fatalf("unexpected list result: %+v", listed)
	}

	// Target exact conversation_id + project.
	runRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "agy_run_task",
		Arguments: map[string]any{
			"prompt":          "Continue checking columns",
			"conversation_id": "0f6f107f-c720-4c9a-8e12-7d4b1f9a2c08",
			"project":         "revit-tower",
		},
	})
	if err != nil {
		t.Fatalf("agy_run_task with conversation_id: %v", err)
	}
	snap := decodeResult[JobSnapshot](t, runRes)
	if snap.ConversationID != "0f6f107f-c720-4c9a-8e12-7d4b1f9a2c08" || snap.Project != "revit-tower" {
		t.Fatalf("unexpected snapshot metadata: %+v", snap)
	}
	if captured.ConversationID != "0f6f107f-c720-4c9a-8e12-7d4b1f9a2c08" || captured.Project != "revit-tower" {
		t.Fatalf("runner did not receive conversation_id/project: %+v", captured)
	}

	// Mutual exclusion: conversation_id + continue_latest must fail.
	badRes, badErr := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "agy_run_task",
		Arguments: map[string]any{
			"prompt":          "Invalid combo",
			"conversation_id": "0f6f107f-c720-4c9a-8e12-7d4b1f9a2c08",
			"continue_latest": true,
		},
	})
	if badErr == nil && (badRes == nil || !badRes.IsError) {
		t.Fatalf("expected mutual exclusion error, got res=%+v", badRes)
	}
}

func TestBuildScopedSettingsFile(t *testing.T) {
	path, cleanup, err := buildScopedSettingsFile([]string{"deepbim-revit", "bad/*/name", "deepbim-revit-2026"})
	if err != nil {
		t.Fatalf("buildScopedSettingsFile: %v", err)
	}
	if path == "" {
		t.Fatal("expected non-empty temp settings path")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		cleanup()
		t.Fatalf("read settings file: %v", err)
	}
	var parsed struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		cleanup()
		t.Fatalf("unmarshal settings: %v", err)
	}
	if len(parsed.Permissions.Allow) != 2 ||
		parsed.Permissions.Allow[0] != "mcp(deepbim-revit/*)" ||
		parsed.Permissions.Allow[1] != "mcp(deepbim-revit-2026/*)" {
		cleanup()
		t.Fatalf("unexpected allow rules: %+v", parsed.Permissions.Allow)
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected temp settings file to be removed, stat err=%v", err)
	}
}

func TestUnifiedAppAndCLIListingAndContextExtraction(t *testing.T) {
	cliDir := t.TempDir()
	appDir := t.TempDir()

	// Seed a Desktop App conversation with UTF-8 title, transcript, and artifact.
	appID := "2f24e2fc-74e2-48e2-8bb2-4cc5db0c567f"
	appLogDir := filepath.Join(appDir, "brain", appID, ".system_generated", "logs")
	if err := os.MkdirAll(appLogDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(appDir, "annotations"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(appDir, "annotations", appID+".pbtxt"),
		[]byte(`title:"Kết Nối MCP Revit Addin ver 2026" last_user_view_time:{seconds:1797488688}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(appDir, "brain", appID, "plan.md"),
		[]byte("# Revit Plan\nStep 1: Connect plugin.\nStep 2: Export BoQ."),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	transcript := strings.Join([]string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-20T01:00:00Z","content":"<USER_REQUEST>\nConnect Revit 2026 MCP\n</USER_REQUEST>\n<ADDITIONAL_METADATA>noise</ADDITIONAL_METADATA>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-20T01:00:05Z","thinking":"secret internal thoughts","tool_calls":[{"name":"run_command"}]}`,
		`{"step_index":2,"source":"MODEL","type":"GENERIC","created_at":"2026-12-20T01:00:06Z","content":"huge raw stdout noise 123456"}`,
		`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-20T01:00:10Z","content":"Connected to Revit 2026 successfully."}`,
		`{"step_index":4,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-20T01:05:00Z","content":"<USER_REQUEST>\nCheck active view\n</USER_REQUEST>"}`,
		`{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-20T01:05:08Z","content":"Active view is Level 1 Floor Plan."}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(appLogDir, "transcript.jsonl"), []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed one CLI conversation returned by mock runner.
	cliID := "027074b5-5537-422b-8690-257c8dc69f40"
	sampleCLI := "ID                                    SIZE      MODIFIED          STATUS  TITLE\n" +
		cliID + "  544.0 KB  2026-12-30 13:55  idle    CLI Revit check"

	agyCfg := config.DefaultConfig().Antigravity
	agyCfg.DefaultWorkspace = t.TempDir()
	runner := &mockRunner{
		available: true,
		listFn: func(_ context.Context, _ ListConversationsOptions) ([]ConversationInfo, string, error) {
			return parseConversationsOutput(sampleCLI, ""), sampleCLI, nil
		},
	}

	session, _, _ := setupTestBridgeDirs(t, agyCfg, nil, runner, cliDir, appDir)
	ctx := context.Background()

	// 1. Unified listing returns both cli and app.
	listRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "agy_list_conversations",
		Arguments: map[string]any{"source": "all"},
	})
	if err != nil {
		t.Fatalf("agy_list_conversations: %v", err)
	}
	listed := decodeResult[listConversationsOutput](t, listRes)
	if listed.Count != 2 {
		t.Fatalf("expected 2 merged conversations, got %+v", listed)
	}

	// 2. Source=app returns only Desktop App conversation with UTF-8 title and artifact.
	appRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "agy_list_conversations",
		Arguments: map[string]any{"source": "app"},
	})
	if err != nil {
		t.Fatalf("agy_list_conversations source=app: %v", err)
	}
	appListed := decodeResult[listConversationsOutput](t, appRes)
	if appListed.Count != 1 || appListed.Conversations[0].Title != "Kết Nối MCP Revit Addin ver 2026" {
		t.Fatalf("unexpected app listing: %+v", appListed)
	}
	if len(appListed.Conversations[0].Artifacts) != 1 || appListed.Conversations[0].Artifacts[0] != "plan.md" {
		t.Fatalf("expected artifact plan.md, got %+v", appListed.Conversations[0].Artifacts)
	}

	// 3. Context extraction keeps first request + last 2 turns, strips noise, includes artifact.
	ctxRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "agy_get_conversation_context",
		Arguments: map[string]any{
			"conversation_id":   appID,
			"max_turns":         2,
			"include_artifacts": true,
		},
	})
	if err != nil {
		t.Fatalf("agy_get_conversation_context: %v", err)
	}
	pack := decodeResult[ConversationContext](t, ctxRes)
	if pack.Source != ConversationSourceApp || pack.TotalTurns != 4 || pack.ReturnedTurns != 2 {
		t.Fatalf("unexpected context metadata: %+v", pack)
	}
	if pack.FirstRequest != "Connect Revit 2026 MCP" {
		t.Fatalf("unexpected first_request: %q", pack.FirstRequest)
	}
	if len(pack.RecentTurns) != 2 || pack.RecentTurns[0].Text != "Check active view" || pack.RecentTurns[1].Text != "Active view is Level 1 Floor Plan." {
		t.Fatalf("unexpected recent_turns: %+v", pack.RecentTurns)
	}
	if !strings.Contains(pack.ArtifactContent["plan.md"], "Export BoQ") {
		t.Fatalf("expected plan.md excerpt, got %+v", pack.ArtifactContent)
	}
	// Ensure raw tool output / thinking / wrapper tags were stripped.
	encoded, _ := json.Marshal(pack)
	for _, forbidden := range []string{"huge raw stdout noise", "secret internal thoughts", "ADDITIONAL_METADATA"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("context pack leaked %q: %s", forbidden, string(encoded))
		}
	}

	// 4. Specific artifact read works.
	artRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "agy_get_conversation_context",
		Arguments: map[string]any{
			"conversation_id": appID,
			"artifact_name":   "plan.md",
		},
	})
	if err != nil {
		t.Fatalf("agy_get_conversation_context artifact: %v", err)
	}
	artPack := decodeResult[ConversationContext](t, artRes)
	if !strings.Contains(artPack.ArtifactContent["plan.md"], "Step 1: Connect plugin.") {
		t.Fatalf("unexpected artifact content: %+v", artPack.ArtifactContent)
	}

	// 5. Path traversal rejected for both conversation_id and artifact_name.
	badIDRes, badIDErr := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "agy_get_conversation_context",
		Arguments: map[string]any{"conversation_id": "../secret"},
	})
	if badIDErr == nil && (badIDRes == nil || !badIDRes.IsError) {
		t.Fatalf("expected traversal conversation_id rejection, got %+v", badIDRes)
	}
	badArtRes, badArtErr := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "agy_get_conversation_context",
		Arguments: map[string]any{"conversation_id": appID, "artifact_name": "../secret.md"},
	})
	if badArtErr == nil && (badArtRes == nil || !badArtRes.IsError) {
		t.Fatalf("expected traversal artifact_name rejection, got %+v", badArtRes)
	}
}
