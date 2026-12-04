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

