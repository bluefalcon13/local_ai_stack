#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
IMAGE_NAME="local-ai-stack-arch-test:latest"

echo "🔨 Building Arch test image ($IMAGE_NAME)..."
docker build -f "$SCRIPT_DIR/Dockerfile.arch" -t "$IMAGE_NAME" "$SCRIPT_DIR"

echo "🐚 Launching disposable Arch container..."
echo "   - Repo is mounted read-only at /src and copied to /workdir/local_ai_stack"
echo "   - Test commands to run inside:"
echo "       cd /workdir/local_ai_stack"
echo "       cp .env.example .env"
echo "       ./setup_dev_stack.sh"
echo "       id ai-svc && ls -la /home/ai-svc/data ../orchestrator-sandbox"
echo ""

exec docker run -it --rm \
    --cap-add SYS_ADMIN \
    -v "$REPO_ROOT:/src:ro" \
    "$IMAGE_NAME" \
    bash -c '
        cp -a /src /workdir/local_ai_stack
        cd /workdir/local_ai_stack
        echo "Ready in $(pwd) as $(whoami). Type exit when done."
        exec bash
    '
