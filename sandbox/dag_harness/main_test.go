package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRunToolLoop_EndToEnd_AndMaterializedGoPass(t *testing.T) {
	var mu sync.Mutex
	var sseCh chan string
	turnCount := 0

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/api/v1/workers", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"gpu-local"}]`))
	})
	mux.HandleFunc("/mcp/sse", func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		ch := make(chan string, 16)
		mu.Lock()
		sseCh = ch
		mu.Unlock()

		_, _ = fmt.Fprintf(w, "event: endpoint\ndata: /mcp/messages?sessionId=test\n\n")
		flusher.Flush()

		for {
			select {
			case <-r.Context().Done():
				return
			case msg := <-ch:
				_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", msg)
				flusher.Flush()
			}
		}
	})
	mux.HandleFunc("/mcp/messages", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		method, _ := req["method"].(string)
		if method == "notifications/initialized" {
			return
		}
		var result any
		switch method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05"}
		case "tools/list":
			result = map[string]any{"tools": []any{
				map[string]any{"name": "strix_orchestrator_draft_plan", "description": "draft", "inputSchema": map[string]any{"type": "object"}},
			}}
		case "tools/call":
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": `{"plan_id":"plan-1","status":"Draft"}`}}}
		}
		respBytes, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req["id"], "result": result})
		mu.Lock()
		ch := sseCh
		mu.Unlock()
		ch <- string(respBytes)
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		turnCount++
		turn := turnCount
		mu.Unlock()

		var msg map[string]any
		if turn == 1 {
			msg = map[string]any{
				"role": "assistant",
				"tool_calls": []any{
					map[string]any{
						"id":   "tc1",
						"type": "function",
						"function": map[string]any{
							"name":      "strix_orchestrator_draft_plan",
							"arguments": `{"title":"demo"}`,
						},
					},
				},
			}
		} else {
			msg = map[string]any{"role": "assistant", "content": "All done!"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg}}})
	})
	mux.HandleFunc("/api/v1/plans/latest", func(w http.ResponseWriter, r *http.Request) {
		plan := map[string]any{
			"id":               "plan-1",
			"status":           "Completed",
			"project_contract": map[string]any{"module_path": "clampdemo"},
			"epics": []any{
				map[string]any{
					"id": "EPIC_1",
					"stories": []any{
						map[string]any{
							"id": "STORY_1",
							"tasks": []any{
								map[string]any{
									"id": "TASK_1",
									"artifacts": map[string]any{
										"clamp.go":      "package clampdemo\n\nfunc Clamp(v, lo, hi int) int {\n\tif v < lo {\n\t\treturn lo\n\t}\n\tif v > hi {\n\t\treturn hi\n\t}\n\treturn v\n}\n",
										"clamp_test.go": "package clampdemo\n\nimport \"testing\"\n\nfunc TestClamp(t *testing.T) {\n\tif Clamp(5, 0, 10) != 5 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n",
									},
								},
							},
						},
					},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(plan)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	outDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	rc := runToolLoop(ctx, srv.URL, "test prompt", outDir, 5, false)
	if rc != 0 {
		t.Fatalf("expected rc=0, got %d", rc)
	}
	for _, f := range []string{"transcript.json", "plan_latest.json", "eval_go_vet.log", "eval_go_test.log"} {
		if _, err := os.Stat(filepath.Join(outDir, f)); err != nil {
			t.Fatalf("expected %s to exist: %v", f, err)
		}
	}
	vetOut, _ := os.ReadFile(filepath.Join(outDir, "eval_go_vet.log"))
	if !strings.Contains(string(vetOut), "exit=0") {
		t.Fatalf("expected go vet exit=0, got:\n%s", string(vetOut))
	}
}
