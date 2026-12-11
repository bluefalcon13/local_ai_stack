# GoOrchestrator Sandbox Autonomous Loop (`agy`)

You are running inside `go-orchestrator-sandbox`, an isolated container on the `local_ai_stack` Compose network.

## Environment & Boundaries
- **Codebase (`/workspace`):** Isolated `git worktree` of `orchestrator` (`wip/dag-sandbox`). Edit freely; never worry about breaking the user's `main` branch or host OS.
- **Live Stack Endpoints:**
  - Orchestrator (local in this container): `http://127.0.0.1:8080`
  - vLLM / Gemma 4 26B (`code-assistant`): `http://code-assistant:8000`
  - Qdrant: `http://qdrant:6333`
  - Embeddings / Reranker: `http://llama-embed:8080`, `http://llama-rerank:8080`
- **Docs & Architectural Targets:**
  - `/opt/sandbox/docs/TODO_ARCHITECTURAL_NOTES.md`
  - `/opt/sandbox/docs/ARCHITECTURE_MODERNIZATION_PLAN.md`
- **Logs & Artifacts:** `/data/runs/orchestrator.log` and `/data/runs/<timestamp>_<scenario>/`

## Tools Available in Container
1. `reload-orchestrator` — Runs `go test -count=1 ./...`, rebuilds `/tmp/orchestrator-bin`, gracefully restarts `orchestrator`, and verifies `GET /healthz`.
2. `dag-harness --scenario <health|small-go|monolith-trap>` (or `--prompt "..."`) — Fires a reproducible request at `http://127.0.0.1:8080/v1/chat/completions` with MCP tool schemas and captures `turn_XX_raw.json`, `transcript.json`, and `plan_*.json` under `/data/runs/`.
3. `gopls` (including `gopls mcp`) & `rg` — Pre-installed in `/usr/local/bin` and `PATH` for fast symbol/diagnostic lookups and for wiring `gopls mcp` into `orchestrator`'s `MCPToolset`.

## Iteration Loop
Repeat until the target scenario passes cleanly:
1. **Baseline / Reproduce:** Run `dag-harness --scenario <target>` (or custom prompt).
2. **Diagnose:** Inspect `/data/runs/orchestrator.log` and the captured `plan_*.json` + `response.json`. Identify the exact breakdown:
   - Planner emitting monolithic tasks (>2 files or >150 lines; violates the **5-Minute MR Rule**).
   - Missing recursive sub-decomposition gate in Go before worker dispatch.
   - Tool-call argument / JSON schema failures or offloaded-blob vs workspace-file confusion in `gateway/proxy.go`.
   - Infinite tactical retry loops or premature chat completion before plan termination.
3. **Patch:** Implement a focused fix + unit test in `/workspace`.
4. **Verify:** Run `reload-orchestrator`. Fix any test/build failures before continuing.
5. **Re-test:** Re-run `dag-harness` on the failing scenario and confirm the breakdown is resolved **and materialized `go vet` / `go test` passes** (never trust `score=1` alone without checking `out_dir/materialized`!).
6. **Record:** Append a brief entry to `/data/runs/PROGRESS.md` (`Run # | Failure Mode | Fix | Result`) so the user can review progress at a glance.

## Smart Wait-Cycle Cadence (Minimal Downtime & Token Burn)
When monitoring background `dag-harness` runs, adapt timer intervals dynamically rather than fixed polling:
- **Start at `30s`** for the first check (catches fast dual-GPU / `desktop-9070xt` completions like 14s–30s runs promptly).
- **Speed up (`15s–20s`)** when tasks are finishing rapidly or only the final summary / Reviewer pass remains.
- **Back off (`60s -> 90s -> 120s`)** if `code-assistant:8000` is still mid-prefill/planning or running solo without `desktop-9070xt`, to avoid burning repeated wakeup tokens.
- **Prefer task-completion wakeups:** Let `dag-harness` completion notify you automatically whenever possible rather than polling unnecessarily.

## Known Pain Points to Hunt & Verify
Check `/data/runs/orchestrator.log` and `plan_*.json` specifically for these recurring failure modes:
1. **Monolithic DAG Nodes:** Planner emits oversized tasks (>2 files or >150 lines of logic, e.g. "implement an entire 400-line file"), causing Worker truncation, placeholder panics, and Reviewer retry loops. Enforce the **5-Minute MR Rule** and a deterministic **Recursive Sub-Decomposition Gate** in Go before worker dispatch.
2. **Premature Turn Completion:** MCP/gateway returns control to the client while background DAG tasks are still executing, instead of blocking/streaming until a terminal state (`completed`, `failed`, `awaiting_review`).
3. **Offloaded Blob vs. Workspace File Confusion (`gateway/proxy.go`):** Gemma 4 passes proxy-offloaded blob handles into workspace file tools (or vice versa). Ensure distinct handle names (`workspace_file` vs `offloaded_blob_id`), exact MCP parameter names, and scheme normalization.
4. **Tool-Call Schema & JSON Fragility:** Gemma 4 depends on exact schema parameter names and explicit descriptions; watch for malformed JSON arguments, missing required fields, or parameter collisions across tools.
5. **Context & Thought-Token Bloat:** Verify `proxy.go` strips historical reasoning/thought tokens, compacts safely around tool-call boundaries, and offloads large logs cleanly without breaking follow-up RAG/slice queries.
