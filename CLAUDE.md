# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

**Agent Runner** — a Go HTTP server that wraps coding-agent CLIs (opencode, Claude Code, Codex) for autonomous, iterative task execution against Git repositories. Supports planning/review sub-agents, a persistent file-based memory system with post-session curation, conversational interfaces (Telegram, Agent Stream, WeChat), scheduled tasks, and a REST API.

## Architecture

### Packages (internal/)

| Package | Responsibility |
|---------|---------------|
| `agent/` | Session types, state management, bounded dispatch queue + worker pool, thread-safe snapshots |
| `api/` | HTTP server, routing, handlers, runtime wiring |
| `botcommon/` | Shared bot engine (conversation flow) and helpers (formatting, confirmation parsing, poll-and-report) |
| `chatlog/` | Chat record: every thread's messages kept per chat/day under `CHATS_ROOT` (90 days), copied into a run's `_chats/` to look back on |
| `chatcmd/` | Chat command layer: /help, /set, /memory, /repo, ... dispatch and the message gateway |
| `clisetup/` | Agent-CLI lifecycle: install/version checks, credential warnings, default prompt files, auth flows |
| `config/` | Configuration loading from env files + environment (see Load priority below) |
| `conversation/` | Conversational state machine and intent analyzer (ask/plan/execute) |
| `curator/` | Post-session memory curation via a cheap LLM call (allowlisted writes only) |
| `evals/` | The eval set (`MEMORY_DIR/evals`, `/evals`) and `/proposal eval`: past tasks replayed in eval mode (sandboxed, keeps nothing) with the current and the proposed instructions, compared by their checks |
| `execution/` | Agent session engine: workspace prep, planner, iteration loop, reviewer, finalization |
| `executor/` | Agent CLI invocation (opencode/claude/codex), workspace management, validation |
| `git/` | Git operations (fetch, commit, push with retries) |
| `jobs/` | One-shot job state, project locking (shared between jobs and agents) |
| `llm/` | Minimal LLM client (anthropic/openai/deepseek + executor-CLI fallback) |
| `locks/` | Named advisory leases agent sessions take out on each other (`POST /lock`) |
| `logging/` | Markdown audit log writer |
| `metrics/` | Prometheus metrics |
| `proactive/` | Proactive checks (PROACTIVE_DESIGN.md): due `agenda.md` items and unwatched failures, triaged and posted as a note or a yes/no proposal in `AGENT_PROACTIVE_CHAT`; never runs work unasked. Also the weekly retrospective (`AGENT_RETROSPECTIVE`), action classes that may run unasked by trust level (under `AGENT_SANDBOX=strict`), and the `repo-ci`/`repo-commits` signal probes |
| `proposals/` | The agent's proposals to change agent.md, prompt.md, GOALS.md or its own skills (`_proposals/`, PROACTIVE_DESIGN.md §15.2): validated, posted for review, applied only on an admin's yes, undoable |
| `scheduler/` | DB-backed workflow scheduler (cron/delayed tasks via simple-workflow) |
| `sessionjournal/` | On-disk journal of active sessions powering restart recovery |
| `stream/` | Agent Stream bot (SSE client, file upload/download) |
| `subagent/` | Planner and reviewer sub-agents, per-iteration prompt builder |
| `task/` | Multi-turn task records, store, retention sweep, per-turn context block |
| `telegram/` | Telegram bot |
| `template/` | Memory system: prompt composition, retrieval, budget, daily logs, git sync |
| `trust/` | Live trust levels of proactive action classes (`STATE_ROOT/trust.json`): off → propose → notify → quiet; raised only by `/trust`, lowered automatically when a run goes wrong |
| `wechat/` | WeChat bot (iLink API) |
| `repos/` | Repo registry (`/repo`, `/repos`): bare fetch-only cache, checkouts, per-repo logins from an `/env secret` (REPOS_DESIGN.md) |
| `agentsecrets/` | The agent's environment (`/env`): plain settings (`DATA_DIR/env.json`) and secrets (`DATA_DIR/secrets.json`), apart from agent-runner's own (`/config`) |
| `gitsafe/` | Hardened git commands for host-side git in agent-writable repos; restoring a saved `.git/config` |
| `sandbox/` | Sandbox policy, runtime (agentbox: gVisor/Seatbelt), model proxy, egress gateway |

### State & Persistence

- **In-memory (lost on restart):** one-shot jobs.
- **Task records (`AGENT_TASKS_ENABLED`, on by default):** `STATE_ROOT/tasks` (internal/task), with each task's persistent workspace at `TMP_ROOT/task-*`; see TASKS_DESIGN.md.
- **Journaled (recovered on restart):** queued/running agent sessions — `STATE_ROOT/sessions` (internal/sessionjournal). On startup, interrupted sessions are failed with a targeted chat notice; never-started queued sessions are re-enqueued with their watcher re-attached; with `AGENT_EXECUTION_BACKEND=subprocess`, a session whose `run-session` process outlived the restart is re-attached and keeps running (internal/api/recovery.go, JOBS_DESIGN.md §10).
- **Chat record (`CHATS_ROOT`, DATA_DIR/chats):** every message a thread records, verbatim, one file per thread per day, kept `AGENT_CHAT_RETENTION` (90 days). A chat session's run gets its own chat's threads (an agent-stream channel, or the Telegram/WeChat chat) in `_chats/`; chat commands never reach a thread, so never the record.
- **Survives restart:** scheduled tasks (`SCHEDULER_DATABASE_URL` DB), conversations (`tmp/conversations`, executing state auto-reset on load), the memory dir (git-synced), `.env.local` (written by `/config set`), audit logs (`logs/`), outputs/uploads, bot event cursors (`tmp/`).
- All mutable state roots under `DATA_DIR`.

### Key Patterns
- Session concurrency is opt-in — `AGENT_MAX_CONCURRENT` (default 1) sets how many `agent.Manager.dispatchLoop` workers run; at 1, dispatch is serial as it always was. Shared state is guarded independently of that setting: a memory-dir lock in `internal/template` (a mutex plus an flock on `<MEMORY_DIR>.lock`, for runner processes), a per-repo lock around the fetch-only repo cache in `internal/repos`. Note the scheduler path (`internal/api/runner_bridge.go`) bypasses the queue entirely, so sessions could already overlap before the pool existed.
- Execution backends (JOBS_DESIGN.md): `AGENT_EXECUTION_BACKEND=local` (default) runs sessions in process; `subprocess` runs each as an `agent-runner run-session` child that talks to `/internal/sessions/*`, survives a server restart, and is supervised by heartbeat (`internal/execution/subprocess.go`, `supervise.go`).
- Deep copies (snapshots) returned from `Session.Snapshot()` for thread safety.
- Config load priority: OS env > `DATA_DIR/.env.local` > `.env.<instance>` > `.env`.
- Agent workspace uses `workspace/` subdirectory as the agent's CWD; every registered repo (`/repo`, `DATA_DIR/repos.json`, REPOS_DESIGN.md) is checked out there from a bare cache in `REPO_CACHE_ROOT` that only fetches.
- Memory & prompt composition: see DESIGN.md "Memory & Prompt Composition" — `agent.md` + `prompt.md` + well-known memory files + Recent Sessions digest, bounded by `AGENT_MEMORY_CHAR_CAP`.

### Agent Execution Flow
1. Pull memory git remote (optional), resolve prompt from the memory system
2. Prepare workspace (check out registered repos, skills)
3. **Planner** sub-agent (default on) — step-by-step plan
4. **Iteration loop** — run the agent CLI repeatedly with dynamic prompts
5. Collect output files from `_send/`; read `_schedule.json` for self-scheduled follow-ups
6. **Reviewer** sub-agent (optional) — structured completeness review, corrective iterations
7. Post-session: daily memory log → curation (opt-in) → memory git push → cleanup

### API Endpoints
- `POST /run` / `GET /job/{id}` — one-shot jobs
- `POST /agent` / `GET /agent/{id}` / `POST /agent/{id}/stop` — agent sessions
- `POST /bootstrap` — install CLI, seed default prompts, report readiness
- `POST /schedule` / `GET /schedules` / `DELETE /schedule/{id}` — scheduled tasks
- `GET /sessions`, `GET /projects`, `GET /status/{project}`
- `GET/POST /repos`, `DELETE /repos/{name}` — the repo registry (as `/repo` in chat)
- `/internal/sessions/{id}/spec|report|result|control` — runners on other execution backends (JOBS_DESIGN.md §7); session bearer token, not the API key

## Development

### Build and Run
```bash
go build -o agent-runner ./cmd/server
cp .env.example .env  # minimal: DEEPSEEK_API_KEY (opencode default) or AGENT_CLI=claude
./agent-runner
curl -X POST localhost:23400/bootstrap
```

### Testing
```bash
go test -race ./...
```
- E2E tests in `e2e/` use mock CLI bash scripts prepended to PATH; `AGENT_EXECUTION_BACKEND=subprocess go test ./e2e` runs them all with each session in a runner process (built by TestMain)
- Multi-turn tasks end to end against a real agent-stream server (both built and run as binaries, fake `claude` in `e2e/testdata/mock-claude-tasks.py`): `AGENT_STREAM_SRC=/abs/path/to/agent-stream/agent-stream go test ./e2e -run TasksOverAgentStream -v` (skipped when unset); add `AGENT_E2E_REAL_CLAUDE=1` and `-run TasksRealClaude -timeout 45m` for the same stack with the real claude CLI (billed, uses the local claude login)
- The proactive agent end to end on a sample task, on the same stack with the real claude CLI under `AGENT_SANDBOX=strict`. It checks a plan and a yes, a run nobody asked for, a demotion after a revert, and a proposal with its eval. It is billed and needs `CLAUDE_CODE_OAUTH_TOKEN`: `AGENT_E2E_REAL_CLAUDE=1 AGENT_STREAM_SRC=... CLAUDE_CODE_OAUTH_TOKEN=... go test ./e2e -count=1 -run ProactiveRealClaude -v -timeout 75m`
- Always run with `-race`; CI also gates on `gofmt -l` and `go vet`

### Configuration
All via environment variables — `.env.example` is the authoritative reference. Chat commands (`/config`, `/config set`, `/status`, `/bootstrap`) configure a running instance without SSH; `/env` is the agent's own environment. `/config set` accepts only names in `config.Settings` (kept in step with config.go and .env.example by a test).

See DESIGN.md for the full architecture document.
