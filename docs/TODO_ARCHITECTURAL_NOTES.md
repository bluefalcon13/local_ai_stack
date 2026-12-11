# GoOrchestrator & Agent Evolution TODOs

*Captured: 2026-11-25 01:43 MST (Pre-Snowboard Season Planning)*

---

### 1. The Multi-LoRA Savants Architecture (vLLM on AMD Strix Halo)
- **Concept:** Rather than loading separate models or burning VRAM on multi-tenancy, use a single base model (`gemma-4-26B-A4B-it-qat-w4a16-ct`) and leverage vLLM's `--enable-lora` with dynamic adapter routing.
- **Role Adapters:**
  - `planner`: QLoRA trained purely on task decomposition, DAG dependencies, and hardware constraints.
  - `worker-go`: A mute coding savant. No conversational fluff or politeness; strictly receives context and emits idiomatic, syntactically clean Go ASTs/diffs.
  - `reviewer`: Pedantic compiler/linter mindset that checks coverage and rejects monoliths.
- **vLLM Command Blueprint:**
  ```bash
  vllm serve google/gemma-4-26B-A4B-it-qat-w4a16-ct \
    --enable-lora \
    --lora-modules \
      planner=/models/loras/gemma4-planner \
      worker-go=/models/loras/gemma4-savant-go \
      reviewer=/models/loras/gemma4-pedantic-reviewer
  ```

---

### 2. The 5-Minute MR Rule for DAG Nodes
- **The Heuristic:** Never tell the LLM abstract instructions like "make tasks atomic". Ground it in the **5-Minute MR Rule**:
  - Every DAG node must produce a change small and self-contained enough that a single reviewer can read, trace, and verify the entire diff in **under 5 minutes**.
  - **Metrics:**
    - Max 1–2 files affected.
    - ~50–150 lines of real logic.
    - Exactly 1 clear behavioral change.
    - Exactly 1 deterministic test/verification command.
  - If a task would force a reviewer to skim or track state across multiple domains, it must be split along interface/dependency seams *before* worker execution.

---

### 3. Recursive Sub-Decomposition Circuit Breaker (Go Engine)
- **Deterministic Gate in Go:** Inspect the Planner's emitted DAG *before* dispatching any worker.
- If any node violates atomicity (touches >2 files, diff estimate >150 lines, or missing verification command):
  - GoOrchestrator automatically bounces that specific node back to the Planner:
    > *"Task 3 ('Implement database engine') violates atomicity: max 1-2 files and <150 lines. Decompose Task 3 into 3-5 atomic sub-nodes."*
- **Benefit:** Zero wasted Worker tokens, no hallucinated 400-line Go files, zero truncation mid-file.

---

### 4. Cline Execution Blocking & Completion Sync
- **Issue:** Cline currently thinks the prompt/turn is complete while background or long-running orchestrator tasks are still compiling/executing, prematurely returning to "waiting for chat" instead of blocking on completion.
- **Fix / Requirements:**
  - In `cline_mcp_settings.json` / Orchestrator API integration, ensure the tool call or execution command blocks synchronously until the task run reaches a terminal state (`completed`, `failed`, or `awaiting_review`).
  - Alternatively, implement a polling/stream-event loop in the tool wrapper or MCP bridge so Cline remains in the `executing_tool` state and does not hand control back to the chat prompt until artifacts are synced.

---

### 5. Smart Proxy Stubbing & Context Offloading Affordances (`proxy.go`)
- **Core Problem:** Gemma 4 confuses proxy-offloaded artifacts/blobs with real workspace files, passing offloaded handles into Cline's `read_files` or vice versa.
- **Rules & Heuristics:**
  1. **Name the Handle by Scope, Not Generic "File":**
     - Drop the generic word `"file"` from the stub key when it is a proxy-offloaded blob or an MCP-only artifact:
       - *Workspace file:* `workspace_file: "pkg/parser/gse.go" (14,200 lines - truncated by proxy; inspect via Cline's read_files with line ranges)`
       - *Offloaded blob (e.g. 1.5M line game.log or huge tool output):* `offloaded_blob_id: "blob_9f82a" (1,512,040 lines, 184 MB - NOT in VS Code workspace. Query ONLY via mcp_log_search / mcp_read_slice using blob_id="blob_9f82a". Do NOT pass to read_files.)`
  2. **Match the Stub's Field Name to the Exact Target Tool Parameter:**
     - Gemma 4 maps schema parameter names directly from context keys.
     - If the MCP tool expects `{"blob_id": "..."}` or `{"doc_id": "..."}`, name the stub key `blob_id` or `rag_source_id` to eliminate 90% of cross-tool collisions with `read_files(path)`.
     - *Third-party tool fallback:* If an MCP server insists on `file_path`, have `proxy.go` dynamically rewrite/shim the tool's description on the fly during `/v1/chat/completions` (e.g., `"Accepts ONLY offloaded_blob_id handles from proxy stubs, never workspace paths."`).
  3. **URI Schemes vs Plain ID Handles (Prefer Plain IDs, Scheme-agnostic):**
     - Custom URI schemes (`local:///`, `virtual:///`, `rag:///`) look clean to humans, but LLMs often get confused about whether tools accept URIs or bare filesystem paths, accidentally feeding `local:///src/main.go` into native tools.
     - **Recommendation:** Prefer plain, unambiguous ID tokens (e.g. `blob_9f82a` vs `rel/path/to/file.go`).
     - **If URI schemes are retained for prompt visualization:**
       - Pair them with explicit affordance hints: `rag:///game-log-9f82a -> query with mcp_rag_query(source="rag:///game-log-9f82a")`.
       - `proxy.go` must transparently normalize/strip schemes on incoming tool calls (e.g. stripping `local:///` to bare paths for `read_files`, or stripping `virtual:///` to bare `blob_id`).

---

### 6. Staggered Hierarchical Planning & 2-Stage Worker Readiness Contract
- **Why:** Asking a 26B model to emit the entire `Epics -> Stories -> Tasks -> AcceptanceCriteria` tree in one giant JSON payload causes nested-schema hallucinations (e.g. `{"epics":[{"epics":...}]}`), and missing preconditions (`go.mod` module path, parent interfaces) cause Workers to burn 3× code-gen + Reviewer retries guessing.
- **Staggered Planning Pipeline (2 LLM Hops per Active Epic — Granular Scope, Zero Ping-Pong):**
  1. **Planner (`1 call`):** Defines `ProjectContract` (typed struct on `PlanNode`: `go.mod` module path, package layout, standards) + **Vertical-Slice Epics** (each Epic delivers a runnable, testable increment—never horizontal layers).
  2. **Tech Lead (`1 call per active Epic`) + Deterministic Go Gates:** Tech Lead emits Stories + atomic 5-Minute MR Tasks for the active Epic only; Go's deterministic gates (`ValidatePlanSpec`, atomicity check, contract check) validate it immediately instead of another 26B approval hop.
- **Single-Pass "Emit-or-Reject" Worker Contract + 0ms Syntax Gate:**
  1. **0ms Go Pre-Flight:** Deterministically verify `ProjectContract.ModulePath`, upstream artifacts, `TargetFiles`, and `AcceptanceCriteria` are populated before dispatching.
  2. **Single-Pass Emit-or-Reject:** Worker returns either `{"status": "ok", "files": [...]}` or a fast ~30-token `{"status": "blocked", "missing_preconditions": [...]}` (bounces straight to Tech Lead/PM without touching the 26B Reviewer or doubling happy-path round-trips).
  3. **0ms `go/parser.ParseFile` + Placeholder-Import Gate:** Run `go/parser.ParseFile` and check for placeholder imports (`your_project`, `your-module`, corrupted tokens) in Go *before* invoking the 26B Reviewer—retrying syntax/truncation defects directly on the fast Worker (`desktop-9070xt`) with zero iGPU Reviewer latency.

---

### 7. Smart Surge-Worker Routing & 1-Epic Lookahead Pipelining
- **Escalation-Aware + Weighted Worker Routing (`engine/worker_router.go`):**
  - **Attempts 1–2:** Prefer `"remote"` surge workers (or sort by explicit `Weight` float, e.g. `gpu-local: 1.0`, `9070xt: 2.0+`, defaulting to `1.0` so older clients stay compatible) rather than alphabetical ID tie-breaking; spill over to `gpu-local` (26B) if remote slots are saturated or offline.
  - **Attempt 3+:** Automatically pin to `gpu-local` (26B) so the larger reasoning model rescues tasks that tripped twice on the smaller surge worker.
- **1-Epic Lookahead Pipelining (Speculative Draft + Fast Delta Reconcile):**
  - While `desktop-9070xt` executes Epic $N$'s tasks, `gpu-local`'s planning lane speculatively pre-decomposes Epic $N+1$ in parallel.
  - **Guardrail 1 — 0ms `go/ast` Export-Diff Skip:** Extract Epic $N$'s exported Go symbols/files via `go/ast` (<1ms). If Epic $N$ matches `ProjectContract` with zero drift, skip the LLM delta pass completely (0 tokens, 0s); only run LLM delta reconcile when actual symbols/files diverged.
  - **Guardrail 2 — Reviewer Priority:** Gate speculative Lookahead behind a low-priority lane (or idle Reviewer queue) so Epic $N+1$ prefill never slows down Epic $N$'s active reviews.

---

### 8. Post-Eval Hardening (Materialized Build/Test Validity & Plan Completeness)
*(Captured from `/tmp/eval_monolith` & `/tmp/eval_small` materialized artifact evaluation)*
1. **Reject Truncated / Malformed Plan JSON Instead of Silently Slicing (`llm/schema.go` `ParsePlanSpec`):**
   - After `ExtractJSON`, inspect any trailing non-whitespace remainder; if it contains JSON structure/plan keys (`"epics"`, `"stories"`, `"tasks"`, `"id"`), return a parse error so the Planner fixes the JSON instead of executing a truncated 25%-scope plan.
2. **Cumulative Package-Level `go vet` / `go test` Gate (`tasks/go_syntax_gate.go` + `engine/orchestrator.go`):**
   - Single-file `go/parser.ParseFile` misses cross-file redeclarations and signature mismatches (e.g., `Limiter redeclared` across `interface.go` and `memory.go`).
   - Materialize completed artifacts + current task artifacts into a scratch temp dir (with `go.mod`) and run `go vet ./...` before Reviewer (and `go test ./...` at plan completion). *(Note: guard external third-party imports / `GOPROXY` so scratch checks don't stall on uncached network downloads.)*
3. **Auto-Seed `go.mod` for Go Plans (`engine/orchestrator.go` / `agent/tools.go`):**
   - If a plan produces `.go` artifacts and no task emitted `go.mod`, deterministically synthesize `go.mod` from `ProjectContract.ModulePath` so materialized output is immediately runnable.
4. **Same-Package Symbol Sharing & "No Redeclaration" Worker Rule (`engine/orchestrator.go` + `tasks/codegen.go`):**
   - Automatically pass existing same-package artifacts (and their 0ms `ExtractGoExports` symbol list) to any `code_gen` task targeting the same directory, with an explicit rule: *"Do NOT redeclare already-defined package symbols; match their exact signatures."*
5. **Nudge `draft_plan` MCP Schema to Actually Use Staggered Epic Stubs (`agent/mcp.go`):**
   - Update `strix_orchestrator_draft_plan`'s MCP description to instruct the Planner to populate tasks *only* for Epic 1 and emit Epics $2..N$ as lightweight `{"id", "title", "description"}` stubs so the engine pipelines them via 1-Epic Lookahead instead of risking bracket drift on a giant Turn-1 JSON call.

---

### 9. NPU Front-Desk Intake + Background Engine Split (FLM / XDNA 2)
- **Goal:** Offload interactive user chat completely off the 8060S iGPU (`code-assistant:8000`) so Gemma 4 26B acts purely as the DAG/Planner/Reviewer/Escalation engine behind the curtain.
- **Role Split:**
  - **XDNA 2 NPU (FastFlowLM / FLM running 7B–8B dense or `Qwen3-30B-A3B` MoE):** Serves as the **Front-Desk Intake / Conversational PM** (~45–70 tok/s, zero iGPU contention). Interviews the user to lock down **Task / Condition / Standards** + `ProjectContract` (using read-only `rag_search` / repo context so paths are grounded), then submits the clean structured objective to `go-orchestrator`.
  - **Secondary NPU Roles:** Narrow fixed-shape workloads (rolling `gateway/proxy.go` compaction, always-on `Game.log` anomaly triage before escalating to `go-orchestrator`).
  - **8060S iGPU (`:8000`) + Desktop 9070 XT (`:8010`):** 100% dedicated to Planning, Tech Lead decomposition, Workers, Reviewing, and Attempt-3 escalations.
- **Implementation Path:** `orchestrator/main.go` already separates interactive `lrmModel` (`rootAgent`) from `engine`/`WorkerRouter`, allowing a clean endpoint split when upgrading the NPU container from ONNX 1.5B autocomplete to FLM.

