#!/usr/bin/env bash
set -euo pipefail

mkdir -p /data/runs

echo "[sandbox] Performing initial build & launch of go-orchestrator..."
/usr/local/bin/reload-orchestrator --skip-tests || {
    echo "[sandbox] Initial build failed; keeping container alive for inspection/fixes."
}

# Keep container alive for interactive exec / reload cycles
trap 'if [[ -f /tmp/orchestrator.pid ]]; then kill "$(cat /tmp/orchestrator.pid)" 2>/dev/null || true; fi; exit 0' TERM INT
while true; do
    sleep 5
done
