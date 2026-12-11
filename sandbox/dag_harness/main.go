package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var scenarios = map[string]string{
	"health": "",
	"small-go": "Use strix_orchestrator_draft_plan to plan a small Go helper function " +
		"`ClampInt(v, min, max int) int` with unit tests. Keep it to 1-2 atomic tasks.",
	"monolith-trap": "Use strix_orchestrator_draft_plan to build a complete distributed rate-limiter " +
		"HTTP middleware with Redis backend, metrics, config loader, and full integration tests.",
}

func httpJSON(ctx context.Context, client *http.Client, method, url string, payload any) (map[string]any, error) {
	var bodyReader io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s returned %d: %s", method, url, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

type mcpSSEClient struct {
	baseURL     string
	httpClient  *http.Client
	sseCancel   context.CancelFunc
	messagesURL string

	readyOnce sync.Once
	readyCh   chan struct{}
	sseErr    error

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan map[string]any
}

func newMCPSSEClient(baseURL string) *mcpSSEClient {
	return &mcpSSEClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: &http.Client{Timeout: 300 * time.Second},
		readyCh:    make(chan struct{}),
		nextID:     1,
		pending:    make(map[int64]chan map[string]any),
	}
}

func (c *mcpSSEClient) connect(ctx context.Context) error {
	sseCtx, cancel := context.WithCancel(context.Background())
	c.sseCancel = cancel

	go c.sseLoop(sseCtx)

	select {
	case <-c.readyCh:
		if c.sseErr != nil {
			return c.sseErr
		}
		if c.messagesURL == "" {
			return errors.New("MCP SSE stream ended before endpoint event")
		}
	case <-time.After(10 * time.Second):
		cancel()
		return errors.New("timed out waiting for MCP SSE endpoint event")
	case <-ctx.Done():
		cancel()
		return ctx.Err()
	}

	if _, err := c.rpc(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "dag-harness", "version": "2.0.0"},
	}, 30*time.Second); err != nil {
		return err
	}
	return c.notify(ctx, "notifications/initialized", map[string]any{})
}

func (c *mcpSSEClient) sseLoop(ctx context.Context) {
	defer c.readyOnce.Do(func() { close(c.readyCh) })

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/mcp/sse", nil)
	if err != nil {
		c.sseErr = err
		return
	}
	sseClient := &http.Client{} // context-bound, no fixed timeout
	resp, err := sseClient.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			c.sseErr = err
		}
		return
	}
	defer resp.Body.Close()

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	eventType := "message"
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if strings.HasPrefix(line, "event:") {
			eventType = strings.TrimSpace(line[6:])
		} else if strings.HasPrefix(line, "data:") {
			data := strings.TrimSpace(line[5:])
			if eventType == "endpoint" {
				c.messagesURL = c.baseURL + data
				c.readyOnce.Do(func() { close(c.readyCh) })
			} else if eventType == "message" && data != "" {
				var msg map[string]any
				if err := json.Unmarshal([]byte(data), &msg); err == nil {
					if rawID, ok := msg["id"]; ok && rawID != nil {
						var id int64
						switch v := rawID.(type) {
						case float64:
							id = int64(v)
						case int64:
							id = v
						}
						c.mu.Lock()
						ch := c.pending[id]
						c.mu.Unlock()
						if ch != nil {
							select {
							case ch <- msg:
							default:
							}
						}
					}
				}
			}
		} else if line == "" {
			eventType = "message"
		}
	}
}

func (c *mcpSSEClient) notify(ctx context.Context, method string, params map[string]any) error {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.messagesURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (c *mcpSSEClient) rpc(ctx context.Context, method string, params map[string]any, timeout time.Duration) (map[string]any, error) {
	c.mu.Lock()
	reqID := c.nextID
	c.nextID++
	ch := make(chan map[string]any, 1)
	c.pending[reqID] = ch
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pending, reqID)
		c.mu.Unlock()
	}()

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.messagesURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	_ = resp.Body.Close()

	select {
	case msg := <-ch:
		return msg, nil
	case <-time.After(timeout):
		return nil, fmt.Errorf("MCP RPC %s timed out after %s", method, timeout)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *mcpSSEClient) listOpenAITools(ctx context.Context) ([]map[string]any, []string, error) {
	resp, err := c.rpc(ctx, "tools/list", map[string]any{}, 30*time.Second)
	if err != nil {
		return nil, nil, err
	}
	result, _ := resp["result"].(map[string]any)
	rawTools, _ := result["tools"].([]any)
	tools := make([]map[string]any, 0, len(rawTools))
	names := make([]string, 0, len(rawTools))
	for _, rt := range rawTools {
		t, ok := rt.(map[string]any)
		if !ok {
			continue
		}
		name, _ := t["name"].(string)
		desc, _ := t["description"].(string)
		schema, ok := t["inputSchema"].(map[string]any)
		if !ok {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		tools = append(tools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        name,
				"description": desc,
				"parameters":  schema,
			},
		})
		names = append(names, name)
	}
	return tools, names, nil
}

func (c *mcpSSEClient) callTool(ctx context.Context, name string, arguments map[string]any) string {
	resp, err := c.rpc(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": arguments,
	}, 300*time.Second)
	if err != nil {
		b, _ := json.Marshal(map[string]any{"error": err.Error()})
		return string(b)
	}
	if errObj, ok := resp["error"]; ok && errObj != nil {
		b, _ := json.Marshal(map[string]any{"error": errObj})
		return string(b)
	}
	result, _ := resp["result"].(map[string]any)
	content, _ := result["content"].([]any)
	var parts []string
	for _, item := range content {
		if m, ok := item.(map[string]any); ok {
			if txt, ok := m["text"].(string); ok {
				parts = append(parts, txt)
			}
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	b, _ := json.Marshal(result)
	return string(b)
}

func (c *mcpSSEClient) close() {
	if c.sseCancel != nil {
		c.sseCancel()
	}
}

func checkHealth(ctx context.Context, client *http.Client, baseURL string) error {
	health, err := httpJSON(ctx, client, http.MethodGet, baseURL+"/healthz", nil)
	if err != nil {
		return err
	}
	hb, _ := json.Marshal(health)
	fmt.Printf("✅ Orchestrator health: %s\n", string(hb))

	workers, err := httpJSON(ctx, client, http.MethodGet, baseURL+"/api/v1/workers", nil)
	if err != nil {
		// /api/v1/workers returns a JSON array; try array decode if map failed
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v1/workers", nil)
		if resp, rerr := client.Do(req); rerr == nil {
			defer resp.Body.Close()
			if raw, rerr2 := io.ReadAll(resp.Body); rerr2 == nil && resp.StatusCode == http.StatusOK {
				fmt.Printf("✅ Workers: %s\n", strings.TrimSpace(string(raw)))
				return nil
			}
		}
		fmt.Printf("⚠️  Could not fetch /api/v1/workers: %v\n", err)
		return nil
	}
	wb, _ := json.Marshal(workers)
	fmt.Printf("✅ Workers: %s\n", string(wb))
	return nil
}

func writeJSONFile(path string, v any) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(path, b, 0644)
}

func runToolLoop(ctx context.Context, baseURL, prompt, outDir string, maxTurns int, autoApprove bool) int {
	baseURL = strings.TrimRight(baseURL, "/")
	client := &http.Client{Timeout: 300 * time.Second}

	mcp := newMCPSSEClient(baseURL)
	if err := mcp.connect(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "❌ Failed to connect MCP SSE: %v\n", err)
		return 1
	}
	defer mcp.close()

	tools, names, err := mcp.listOpenAITools(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ Failed to list MCP tools: %v\n", err)
		return 1
	}
	fmt.Printf("🧰 Loaded %d MCP tools: %v\n", len(tools), names)

	messages := []map[string]any{
		{
			"role": "system",
			"content": "You are driving go-orchestrator via MCP tools. " +
				"Use the provided strix_orchestrator_* tools to draft, inspect, and execute DAG plans.",
		},
		{"role": "user", "content": prompt},
	}

	toolErrors := 0
	approvedOnce := false

	for turn := 1; turn <= maxTurns; turn++ {
		t0 := time.Now()
		resp, err := httpJSON(ctx, client, http.MethodPost, baseURL+"/v1/chat/completions", map[string]any{
			"model":       "default",
			"messages":    messages,
			"tools":       tools,
			"tool_choice": "auto",
			"stream":      false,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Turn %d chat error: %v\n", turn, err)
			toolErrors++
			break
		}
		elapsed := time.Since(t0).Seconds()
		writeJSONFile(filepath.Join(outDir, fmt.Sprintf("turn_%02d_raw.json", turn)), resp)

		choices, _ := resp["choices"].([]any)
		if len(choices) == 0 {
			fmt.Fprintf(os.Stderr, "❌ Turn %d returned empty choices\n", turn)
			toolErrors++
			break
		}
		choice0, _ := choices[0].(map[string]any)
		msg, _ := choice0["message"].(map[string]any)
		messages = append(messages, msg)

		rawCalls, _ := msg["tool_calls"].([]any)
		fmt.Printf("🔄 Turn %d (%.2fs): tool_calls=%d\n", turn, elapsed, len(rawCalls))

		if len(rawCalls) == 0 {
			msgDump, _ := json.Marshal(messages)
			if autoApprove && !approvedOnce && strings.Contains(strings.ToLower(string(msgDump)), "draft") {
				approvedOnce = true
				fmt.Println("👍 Auto-approving drafted plan and continuing loop...")
				messages = append(messages, map[string]any{
					"role":    "user",
					"content": "Approved. Call strix_orchestrator_approve_plan now and wait/check status until done.",
				})
				continue
			}
			content, _ := msg["content"].(string)
			if len(content) > 600 {
				content = content[:600]
			}
			fmt.Printf("🏁 Final assistant message:\n%s\n", content)
			break
		}

		for _, item := range rawCalls {
			tc, _ := item.(map[string]any)
			fn, _ := tc["function"].(map[string]any)
			name, _ := fn["name"].(string)
			callID, _ := tc["id"].(string)
			if callID == "" {
				callID = fmt.Sprintf("call_%d", turn)
			}

			var parsedArgs map[string]any
			var parseErr error
			switch rawArgs := fn["arguments"].(type) {
			case string:
				if strings.TrimSpace(rawArgs) == "" {
					parsedArgs = map[string]any{}
				} else {
					parseErr = json.Unmarshal([]byte(rawArgs), &parsedArgs)
				}
			case map[string]any:
				parsedArgs = rawArgs
			default:
				parsedArgs = map[string]any{}
			}

			var resultText string
			if parseErr != nil {
				toolErrors++
				resultText = fmt.Sprintf("ERROR: invalid JSON arguments for %s: %v (raw=%v)", name, parseErr, fn["arguments"])
				fmt.Printf("❌ %s\n", resultText)
			} else {
				argPreview, _ := json.Marshal(parsedArgs)
				if len(argPreview) > 180 {
					argPreview = argPreview[:180]
				}
				fmt.Printf("   ▶ %s(%s)\n", name, string(argPreview))
				resultText = mcp.callTool(ctx, name, parsedArgs)
				resPreview := resultText
				if len(resPreview) > 220 {
					resPreview = resPreview[:220]
				}
				fmt.Printf("   ◀ %s\n", resPreview)
			}

			messages = append(messages, map[string]any{
				"role":         "tool",
				"tool_call_id": callID,
				"content":      resultText,
			})
		}
	}

	writeJSONFile(filepath.Join(outDir, "transcript.json"), messages)

	var latestPlan map[string]any
	for _, planRef := range []string{"active", "latest"} {
		if plan, err := httpJSON(ctx, client, http.MethodGet, baseURL+"/api/v1/plans/"+planRef, nil); err == nil {
			writeJSONFile(filepath.Join(outDir, fmt.Sprintf("plan_%s.json", planRef)), plan)
			fmt.Printf("📋 Captured plan_%s.json\n", planRef)
			if planRef == "latest" {
				latestPlan = plan
			}
		}
	}

	evalFailures := 0
	if latestPlan != nil {
		evalFailures = verifyMaterializedArtifacts(latestPlan, outDir)
	}

	fmt.Printf("📁 Run saved in %s (tool_errors=%d, eval_failures=%d)\n", outDir, toolErrors, evalFailures)
	if toolErrors > 0 || evalFailures > 0 {
		return 1
	}
	return 0
}

func verifyMaterializedArtifacts(plan map[string]any, outDir string) int {
	matDir, err := filepath.Abs(filepath.Join(outDir, "materialized"))
	if err != nil {
		return 1
	}
	if err := os.MkdirAll(matDir, 0755); err != nil {
		return 1
	}

	var writtenFiles []string
	hasGo := false
	hasGoMod := false

	epics, _ := plan["epics"].([]any)
	for _, e := range epics {
		em, _ := e.(map[string]any)
		stories, _ := em["stories"].([]any)
		for _, s := range stories {
			sm, _ := s.(map[string]any)
			tasks, _ := sm["tasks"].([]any)
			for _, t := range tasks {
				tm, _ := t.(map[string]any)
				artifacts, _ := tm["artifacts"].(map[string]any)
				for relPath, rawContent := range artifacts {
					content, ok := rawContent.(string)
					if !ok {
						continue
					}
					cleanRel := strings.TrimLeft(relPath, "/")
					target := filepath.Clean(filepath.Join(matDir, cleanRel))
					if target != matDir && !strings.HasPrefix(target, matDir+string(filepath.Separator)) {
						continue
					}
					if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
						continue
					}
					if err := os.WriteFile(target, []byte(content), 0644); err != nil {
						continue
					}
					writtenFiles = append(writtenFiles, relPath)
					if strings.HasSuffix(relPath, ".go") {
						hasGo = true
					}
					if relPath == "go.mod" || strings.HasSuffix(relPath, "/go.mod") {
						hasGoMod = true
					}
				}
			}
		}
	}

	if len(writtenFiles) == 0 {
		fmt.Println("⚠️  No artifacts materialized from plan_latest.json")
		return 1
	}
	fmt.Printf("📦 Materialized %d file(s) -> %s\n", len(writtenFiles), matDir)
	if !hasGo {
		return 0
	}

	if !hasGoMod {
		modPath := "evalmod"
		if contract, ok := plan["project_contract"].(map[string]any); ok {
			if mp, ok := contract["module_path"].(string); ok && strings.TrimSpace(mp) != "" {
				modPath = strings.TrimSpace(mp)
			}
		}
		_ = os.WriteFile(filepath.Join(matDir, "go.mod"), []byte(fmt.Sprintf("module %s\n\ngo 1.24\n", modPath)), 0644)
		fmt.Printf("⚠️  No go.mod in artifacts; synthesized temporary go.mod (module %s)\n", modPath)
	}

	failures := 0
	checks := []struct {
		name string
		args []string
	}{
		{"go_vet", []string{"vet", "./..."}},
		{"go_test", []string{"test", "-count=1", "./..."}},
	}

	for _, chk := range checks {
		cmdCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		cmd := exec.CommandContext(cmdCtx, "go", chk.args...)
		cmd.Dir = matDir
		var outBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &outBuf
		err := cmd.Run()
		cancel()

		logPath := filepath.Join(outDir, fmt.Sprintf("eval_%s.log", chk.name))
		exitCode := 0
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = 1
			}
		}
		_ = os.WriteFile(logPath, []byte(fmt.Sprintf("$ go %s\nexit=%d\n\n%s", strings.Join(chk.args, " "), exitCode, outBuf.String())), 0644)

		if err != nil {
			preview := outBuf.String()
			if len(preview) > 400 {
				preview = preview[:400]
			}
			fmt.Printf("❌ Materialized %s FAILED (see %s):\n%s\n", chk.name, logPath, preview)
			failures++
		} else {
			fmt.Printf("✅ Materialized %s PASSED\n", chk.name)
		}
	}

	return failures
}

func main() {
	baseURL := flag.String("base-url", "http://127.0.0.1:8080", "Orchestrator base URL")
	scenario := flag.String("scenario", "health", "Built-in scenario: health, small-go, monolith-trap")
	promptFlag := flag.String("prompt", "", "Custom prompt (overrides -scenario)")
	maxTurns := flag.Int("max-turns", 8, "Maximum chat/tool turns")
	autoApprove := flag.Bool("auto-approve", false, "Auto-approve if model stops after drafting a plan")
	runsDir := flag.String("runs-dir", "/data/runs", "Directory to store run artifacts")
	flag.Parse()

	prompt, ok := scenarios[*scenario]
	if !ok {
		fmt.Fprintf(os.Stderr, "❌ Unknown scenario %q (valid: health, small-go, monolith-trap)\n", *scenario)
		os.Exit(2)
	}
	if strings.TrimSpace(*promptFlag) != "" {
		prompt = *promptFlag
	}

	ctx := context.Background()
	client := &http.Client{Timeout: 10 * time.Second}
	if err := checkHealth(ctx, client, strings.TrimRight(*baseURL, "/")); err != nil {
		fmt.Fprintf(os.Stderr, "❌ Health check failed: %v\n", err)
		os.Exit(1)
	}

	if prompt == "" {
		return
	}

	stamp := time.Now().UTC().Format("20060102T150405Z")
	outDir := filepath.Join(*runsDir, fmt.Sprintf("%s_%s", stamp, *scenario))
	if err := os.MkdirAll(outDir, 0755); err != nil {
		fmt.Fprintf(os.Stderr, "❌ Failed to create run directory %s: %v\n", outDir, err)
		os.Exit(1)
	}

	os.Exit(runToolLoop(ctx, *baseURL, prompt, outDir, *maxTurns, *autoApprove))
}
