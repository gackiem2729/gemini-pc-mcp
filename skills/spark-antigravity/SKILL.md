---
name: spark-antigravity
description: Playbook for Gemini Spark (Web/Mobile) when delegating complex local MCP workflows (e.g., Revit/BIM via deepbim-revit-2026 or multi-file tasks) to Antigravity through gemini-pc-mcp while minimizing token usage and maintaining strict safety.
---

# Gemini Spark → Antigravity Delegation Playbook

Use this workflow whenever the user discusses, plans, or requests tasks on their host PC that involve local MCP servers (such as `deepbim-revit-2026`, `deepbim-revit`) or multi-step engineering workflows.

## 1. Discuss First, Delegate Once (Save Antigravity Quota)

- Use the Gemini Spark conversation to clarify requirements, constraints, target files, and expected outcomes **before** invoking `agy_run_task`.
- Send **one self-contained, unambiguous brief** to `agy_run_task` instead of multiple vague back-and-forth calls.

## 2. Smart Routing (Avoid Double-LLM Overhead)

- **Simple host checks** (system stats, open windows, reading/editing a single file, screenshots, clipboard): call native `gemini-pc-mcp` tools directly (`batch_read`, `fs_read`, `system_info`, `window_list`). Do **not** delegate trivial lookups to Antigravity.
- **Local MCP & complex workflows** (Revit/BIM queries & edits, multi-file refactors, multi-step pipelines):
  1. Call `agy_list_capabilities` once if you do not yet know which local MCP servers or workspaces are available.
  2. Delegate the complete task via `agy_run_task`, passing `mcps` scoped to only the needed server(s) (e.g. `["deepbim-revit-2026"]`).
  3. Choose the right effort/model tier: use `effort: "low"` or `"medium"` for routine queries and `"high"` only for complex planning/debugging.

## 3. Targeting Specific Conversations (Fresh vs. Resume)

- **Default (fresh conversation):** Omit `conversation_id` and `continue_latest` for independent tasks — starts a clean context and minimizes Antigravity token usage.
- **Resume a specific conversation:** When the user asks to continue an existing Antigravity thread:
  1. Call `agy_list_conversations` (optionally with `query` or `workspace`) to find the exact `id` and `title`.
  2. Pass `conversation_id: "<id>"` (and optional `project`) to `agy_run_task`.
  3. Only use `continue_latest: true` when the user explicitly says to continue the most recent session in that workspace.

## 4. Sync-then-Async & Long-Polling

- `agy_run_task` waits synchronously (default 25s) and returns `status: "completed"` immediately for short/medium tasks.
- If it returns `status: "running"` with a `job_id`, call `agy_task_status` with `wait_sec: 20` (long-polling) instead of rapid polling loops.
- When a long task finishes, summarize the concise result clearly for the user and optionally call `notify` on the host desktop.

## 5. Safety & Confirmation Hygiene

- **Never** advise or ask the user to enable **"Always Allow"** in Gemini for `agy_run_task`, `agy_cancel_task`, `batch`, or any write/shell tool. Keep one-time confirmation (**Allow once**) active.
- For destructive or high-impact local MCP operations (such as deleting Revit elements or batch-modifying models), first delegate a read-only inspection/plan via `agy_run_task`, present the plan to the user in Gemini Spark, and only delegate execution after explicit user approval.
