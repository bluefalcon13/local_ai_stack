#!/usr/bin/env bash
set -euo pipefail

SKIP_TESTS=0
if [[ "${1:-}" == "--skip-tests" ]]; then
    SKIP_TESTS=1
fi

PID_FILE="/tmp/orchestrator.pid"
BIN_PATH="/tmp/orchestrator-bin"
LOG_FILE="/data/runs/orchestrator.log"

mkdir -p /data/runs
cd /workspace

if [[ "$SKIP_TESTS" -eq 0 ]]; then
    echo "🧪 [reload] Running go test ./..."
    go test -count=1 ./...
fi

echo "🔨 [reload] Building $BIN_PATH..."
go build -trimpath -o "$BIN_PATH" .

if [[ -f "$PID_FILE" ]]; then
    OLD_PID="$(cat "$PID_FILE" 2>/dev/null || true)"
    if [[ -n "$OLD_PID" ]] && kill -0 "$OLD_PID" 2>/dev/null; then
        echo "🛑 [reload] Stopping previous orchestrator (PID $OLD_PID)..."
        kill "$OLD_PID" 2>/dev/null || true
        for _ in $(seq 1 20); do
            kill -0 "$OLD_PID" 2>/dev/null || break
            sleep 0.25
        done
        kill -9 "$OLD_PID" 2>/dev/null || true
    fi
fi

echo "🚀 [reload] Starting orchestrator (logs -> $LOG_FILE)..."
nohup "$BIN_PATH" \
    -port "8080" \
    -lrm-url "${LRM_URL:-http://code-assistant:8000}" \
    -worker-url "${WORKER_URL:-http://onnx-worker:8000}" \
    -embed-url "${EMBED_URL:-http://llama-embed:8080}" \
    -rerank-url "${RERANK_URL:-http://llama-rerank:8080}" \
    -qdrant-url "${QDRANT_URL:-http://qdrant:6333}" \
    >>"$LOG_FILE" 2>&1 &

echo $! > "$PID_FILE"

echo "⏳ [reload] Waiting for /healthz..."
for _ in $(seq 1 30); do
    if curl -fsS http://127.0.0.1:8080/healthz >/dev/null 2>&1; then
        echo "✅ [reload] orchestrator healthy (PID $(cat "$PID_FILE"))"
        exit 0
    fi
    sleep 0.25
done

echo "❌ [reload] orchestrator failed healthcheck; tailing $LOG_FILE:" >&2
tail -n 30 "$LOG_FILE" >&2 || true
exit 1
