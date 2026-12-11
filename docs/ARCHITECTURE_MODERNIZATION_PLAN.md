# GoOrchestrator Architecture Modernization & Strix Halo Throughput Plan

## System Overview & Hardware Topology
- **Hardware:** AMD Ryzen AI Max+ 395 (Strix Halo, 128GB Unified LPDDR5X-8000, 256 GB/s bandwidth)
- **Tier 1 — LRM Hats (`:8000`, Radeon 8060S iGPU via vLLM):** Gemma 4 26B (`--max-num-seqs 4`)
- **Tier 2 — Leaf Worker (`:8001`, XDNA 2 NPU via ort-genai):** Qwen 2.5 7B (Serial batch = 1 queue)
- **Core Goal:** Replace brittle custom plumbing (hand-rolled MCP, custom HTTP LLM client wrappers, ad-hoc retry state machines) with Google ADK Go + the official MCP Go SDK, while preserving GoOrchestrator's core intellectual property (hierarchical Epic -> Story -> Task DAGs and Kahn's runtime DAG splicing).

---

## 1. Framework Migration: Google ADK Go + Official MCP Go SDK

### What to Replace (Eliminating Brittleness)
- **Hand-Rolled MCP Protocol -> Official `modelcontextprotocol/go-sdk` + ADK `MCPToolset`:**
  - Remove custom JSON-RPC framing and transport parsing.
  - Use ADK Go's `MCPToolset` to connect to external MCP servers (stdio or Streamable HTTP/SSE) with automatic schema translation, capability negotiation, and clean child-process lifecycle management.
  - Use `FilterToolset` per DAG task so each worker receives only the 3–5 MCP tools relevant to its task, avoiding context bloat on the NPU worker.
- **Custom Multi-Hat HTTP Client & Retry Loops -> ADK `LlmAgent` & `LoopAgent`:**
  - Model each of the 4 LRM hats (Conversational, Planner, Reviewer, Project Manager) as strongly-typed `LlmAgent` instances backed by the Gemma 4 26B OpenAI-compatible endpoint.
  - Replace manual `MaxRetries` state transitions with ADK `LoopAgent` (`Worker LlmAgent -> Reviewer LlmAgent` sharing `ToolContext.state` until `Approved = true` or max iterations reached).
- **Custom Clarification Pause/Resume -> ADK Human-in-the-Loop (HITL) Interrupts:**
  - Leverage ADK's native session interrupt/resume mechanisms alongside DAG branch blocking so paused tasks resume cleanly with preserved session state.
- **Future-Proof Federation (A2A):**
  - Exposing the orchestrator via ADK's Agent2Agent (A2A) protocol allows external IDEs or remote agents to delegate multi-step DAG plans over standardized JSON-RPC Agent Cards.

### What to Preserve (Core Orchestrator IP)
- Hierarchical Plan Schema (`Epics -> Stories -> Tasks`) and Kahn's Algorithm Cycle Detector & Topological Scheduler.
- **Runtime DAG Splicing (`ActionSplit`):** Maintain the live DAG tree inside ADK's shared session state so the Project Manager agent can dynamically decompose failing nodes into sub-tasks and re-wire join dependencies mid-execution.

---

## 2. Asymmetric Context Partitioning & Lane Concurrency
Because Strix Halo is memory-bandwidth-bound (256 GB/s) during token generation rather than VRAM-capacity-bound (128GB available), global 256k context windows cause severe $O(n^2)$ prefill stalls on the Radeon 8060S iGPU.

### A. vLLM Configuration for Gemma 4 26B (`:8000`)
Because vLLM uses PagedAttention, setting `--max-model-len 65536` only allocates KV blocks for each request's actual length. Pair this with chunked prefill and prefix caching:

```bash
vllm serve <gemma-4-26b-model> \
  --port 8000 \
  --max-model-len 65536 \
  --max-num-seqs 4 \
  --enable-chunked-prefill \
  --max-num-batched-tokens 2048 \
  --enable-prefix-caching
```

- **Why `--max-num-batched-tokens 2048` is critical:** If a 60k-token Conversational prompt arrives, vLLM slices its prefill into 2k-token chunks and interleaves decode steps for the other 3 active Reviewer/PM streams between chunks, preventing chat prompts from freezing DAG progress.
- **Why `--enable-prefix-caching` is critical:** All 4 LRM hats reuse static system prompts and JSON output schemas across every task transition, cutting Time-To-First-Token (TTFT) by 60–80%.

### B. Go-Side Per-Hat Token Budgets & Slot Semaphores
Enforce asymmetric token budgets and lane isolation in Go (`BeforeModelCallback` in ADK or middleware in `llm/`) so agentic hats never bloat past 16k–24k while the Conversational hat can utilize up to 64k:

| Tier / Role | Hardware Target | Max Input Context | Max Output Tokens | Concurrency Semaphore | Context Management Strategy |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **Conversational Hat** | iGPU (`:8000`, 26B) | 64k (65536) | 4096 | 1 slot (Dedicated Chat Lane) | Rolling summary of oldest turns at ~58k tokens + live compressed DAG status snapshot. |
| **Planner Hat** | iGPU (`:8000`, 26B) | 24k (24576) | 8192 | 1 slot (Shared Planning Lane) | Scoped to user directive, repo tree summary, and structured DAG JSON schema. |
| **Reviewer Hat** | iGPU (`:8000`, 26B) | 16k (16384) | 2048 | 2 slots (Parallel Review Lane) | Scoped strictly to single-task diff/output, acceptance criteria, and test results. |
| **Project Manager Hat** | iGPU (`:8000`, 26B) | 16k (16384) | 4096 | 1 slot (Escalation Lane) | Scoped to failed node spec, reviewer feedback, and immediate neighbor nodes. |
| **Leaf Worker** | NPU (`:8001`, Qwen 7B) | 8k (8192) | 2048 | Buffered Queue -> 1 NPU Slot | Scoped to atomic task spec, direct parent artifact summary, and 3–5 filtered MCP tools. |

---

## 3. End-to-End Batching & Escalation Flow
- **Parallel Fan-Out to NPU Queue:** Kahn's DAG scheduler dispatches all unblocked leaf tasks simultaneously into `onnx_goworker`'s buffered queue. The XDNA 2 NPU drains them serially (`batch = 1`) at peak speed (~45–70+ TPS) with zero compute contention against the iGPU.
- **Parallel Review on iGPU:** As leaf tasks complete every few seconds, up to 2–3 concurrent Reviewer Hat streams evaluate outputs in parallel on the Radeon 8060S (`--max-num-seqs 4`), keeping aggregate iGPU throughput around ~50–64 TPS across batched streams.
- **Automatic Overflow Escalation (`HTTP 413`):**
  - If a worker task exceeds the NPU's 8192-token ceiling, `onnx_goworker` immediately returns `HTTP 413`.
  - The orchestrator catches `413` and routes the task directly to the Project Manager Hat to execute `ActionSplit` (breaking the oversized task into smaller sub-tasks that fit inside 8k on the NPU).
- **Artifact Summarization Between DAG Nodes:**
  - Downstream DAG nodes never inherit raw multi-file logs from distant ancestors. Instead, completed tasks emit a compact structured summary + file paths into shared state, keeping every prompt well within its 8k (NPU) or 16k (iGPU) budget regardless of total project scale.

---

## 4. Phased Refactoring Roadmap
- **Phase 1 — Stabilize Dual-Tier Endpoints:** Update `onnx_goworker` (`:8001`) with `ort-genai` serial queuing + `HTTP 413` guardrails, and tune vLLM (`:8000`) flags (`--max-model-len 65536 --max-num-seqs 4 --enable-chunked-prefill --max-num-batched-tokens 2048 --enable-prefix-caching`).
- **Phase 2 — Swap Custom MCP for Official SDK:** Replace hand-rolled MCP code with `github.com/modelcontextprotocol/go-sdk` and ADK `MCPToolset` + `FilterToolset`.
- **Phase 3 — Adopt ADK Go Agents & Lane Middleware:** Wrap the 4 LRM hats and NPU worker as ADK `LlmAgent`s with `BeforeModelCallback` token/lane enforcement, keeping the Kahn DAG scheduler and `ActionSplit` graph mutator as the top-level workflow coordinator.
