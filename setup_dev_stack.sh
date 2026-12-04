#!/usr/bin/env bash
# ==============================================================================
# Local AI Stack v2 — Clean-Slate Host & Sandbox Bootstrap
# Safe, idempotent setup for CachyOS/Arch (Radeon 8060S + Ryzen AI XDNA 2 NPU)
# ==============================================================================
set -euo pipefail

PROJECT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ENV_FILE="$PROJECT_ROOT/.env"
FW_COMMENT="local-ai-sandbox-egress"

ACTION="setup"
for arg in "$@"; do
    case "$arg" in
        --firewall)        ACTION="firewall" ;;
        --remove-firewall) ACTION="remove-firewall" ;;
        --help|-h)
            cat <<EOF
Usage: $(basename "$0") [OPTION]

Options:
  (none)             Run full idempotent v2 host + sandbox bootstrap
  --firewall         Apply DOCKER-USER egress rules (block LAN + outbound SSH from containers)
  --remove-firewall  Remove DOCKER-USER egress rules tagged '$FW_COMMENT'
  -h, --help         Show this help
EOF
            exit 0
            ;;
        *)
            echo "❌ Unknown option: $arg" >&2
            exit 1
            ;;
    esac
done

# --- 1. Load & Validate Environment ---
if [[ ! -f "$ENV_FILE" ]]; then
    echo "❌ Error: .env not found at $ENV_FILE" >&2
    echo "   Copy .env.example to .env and fill in your values first." >&2
    exit 1
fi

set -a
# shellcheck disable=SC1090
source "$ENV_FILE"
set +a

SERVICE_USER="${SERVICE_USER:-ai-svc}"
SERVICE_UID="${SERVICE_UID:-1100}"
CONFIG_ROOT="${CONFIG_ROOT:-$PROJECT_ROOT/configs}"
DATA_ROOT="${DATA_ROOT:-$PROJECT_ROOT/data}"
SANDBOX_WORKTREE="${SANDBOX_WORKTREE:-$(realpath -m "$PROJECT_ROOT/../orchestrator-sandbox")}"
SANDBOX_SUBNET="${SANDBOX_SUBNET:-172.30.0.0/24}"

# --- Firewall Helpers (DOCKER-USER only: inbound SSH to host is untouched) ---
remove_firewall_rules() {
    if ! command -v iptables >/dev/null 2>&1; then
        echo "⚠️  iptables not found; skipping firewall cleanup."
        return 0
    fi
    echo "🧹 Removing existing '$FW_COMMENT' rules from DOCKER-USER..."
    while sudo iptables -S DOCKER-USER 2>/dev/null | grep -q "$FW_COMMENT"; do
        local rule
        rule=$(sudo iptables -S DOCKER-USER | grep "$FW_COMMENT" | head -n 1 | sed 's/^-A /-D /')
        # shellcheck disable=SC2086
        sudo iptables $rule
    done
    echo "✅ Firewall rules removed."
}

apply_firewall_rules() {
    if ! command -v iptables >/dev/null 2>&1; then
        echo "❌ Error: iptables is required for --firewall." >&2
        exit 1
    fi
    if ! sudo iptables -L DOCKER-USER -n >/dev/null 2>&1; then
        echo "❌ Error: DOCKER-USER chain not found. Ensure Docker daemon is running." >&2
        exit 1
    fi

    remove_firewall_rules

    echo "🛡️  Applying sandbox egress rules on $SANDBOX_SUBNET (blocking LAN + outbound SSH)..."
    # Inserted in reverse order at position 1 so top-to-bottom evaluation is:
    # 1. Allow return traffic (host -> container published ports)
    # 2. Allow intra-sandbox/compose subnet traffic
    # 3. Drop outbound SSH (port 22) everywhere
    # 4. Drop outbound RFC1918 + link-local (protects home LAN / smart devices)
    sudo iptables -I DOCKER-USER 1 -s "$SANDBOX_SUBNET" -d 169.254.0.0/16 -m comment --comment "$FW_COMMENT" -j DROP
    sudo iptables -I DOCKER-USER 1 -s "$SANDBOX_SUBNET" -d 192.168.0.0/16 -m comment --comment "$FW_COMMENT" -j DROP
    sudo iptables -I DOCKER-USER 1 -s "$SANDBOX_SUBNET" -d 172.16.0.0/12  -m comment --comment "$FW_COMMENT" -j DROP
    sudo iptables -I DOCKER-USER 1 -s "$SANDBOX_SUBNET" -d 10.0.0.0/8     -m comment --comment "$FW_COMMENT" -j DROP
    sudo iptables -I DOCKER-USER 1 -s "$SANDBOX_SUBNET" -p tcp --dport 22 -m comment --comment "$FW_COMMENT" -j DROP
    sudo iptables -I DOCKER-USER 1 -s "$SANDBOX_SUBNET" -d "$SANDBOX_SUBNET" -m comment --comment "$FW_COMMENT" -j ACCEPT
    sudo iptables -I DOCKER-USER 1 -d "$SANDBOX_SUBNET" -m conntrack --ctstate ESTABLISHED,RELATED -m comment --comment "$FW_COMMENT" -j ACCEPT

    echo "✅ Sandbox egress firewall active (inbound host SSH unaffected)."
}

if [[ "$ACTION" == "firewall" ]]; then
    apply_firewall_rules
    exit 0
elif [[ "$ACTION" == "remove-firewall" ]]; then
    remove_firewall_rules
    exit 0
fi

echo "🚀 Starting Local AI Stack v2 Dev/Host Bootstrap..."

# --- 2. Preflight Checks (Tools, Devices, GIDs) ---
for cmd in docker git; do
    if ! command -v "$cmd" >/dev/null 2>&1; then
        echo "❌ Error: '$cmd' is not installed." >&2
        exit 1
    fi
done

if ! docker compose version >/dev/null 2>&1; then
    echo "❌ Error: 'docker compose' plugin is required." >&2
    exit 1
fi

for dev in /dev/kfd /dev/dri /dev/accel/accel0; do
    if [[ -e "$dev" ]]; then
        echo "✅ Device present: $dev"
    else
        echo "⚠️  Device missing: $dev (GPU/NPU container passthrough may fail)"
    fi
done

ACTUAL_VIDEO_GID=$(getent group video | cut -d: -f3 || true)
ACTUAL_RENDER_GID=$(getent group render | cut -d: -f3 || true)
if [[ -n "$ACTUAL_VIDEO_GID" && "${HOST_VIDEO_GID:-}" != "$ACTUAL_VIDEO_GID" ]]; then
    echo "⚠️  .env HOST_VIDEO_GID (${HOST_VIDEO_GID:-unset}) != host video GID ($ACTUAL_VIDEO_GID)"
fi
if [[ -n "$ACTUAL_RENDER_GID" && "${HOST_RENDER_GID:-}" != "$ACTUAL_RENDER_GID" ]]; then
    echo "⚠️  .env HOST_RENDER_GID (${HOST_RENDER_GID:-unset}) != host render GID ($ACTUAL_RENDER_GID)"
fi

# --- 3. Service Identity Validation & Creation ---
CURRENT_NAME_FOR_UID=$(id -nu "$SERVICE_UID" 2>/dev/null || echo "")
CURRENT_UID_FOR_NAME=$(id -u "$SERVICE_USER" 2>/dev/null || echo "")

if [[ -n "$CURRENT_UID_FOR_NAME" && "$CURRENT_UID_FOR_NAME" != "$SERVICE_UID" ]]; then
    echo "❌ Identity Conflict: User '$SERVICE_USER' exists with UID $CURRENT_UID_FOR_NAME (expected $SERVICE_UID)" >&2
    exit 1
fi
if [[ -n "$CURRENT_NAME_FOR_UID" && "$CURRENT_NAME_FOR_UID" != "$SERVICE_USER" ]]; then
    echo "❌ Identity Conflict: UID $SERVICE_UID is already taken by '$CURRENT_NAME_FOR_UID'" >&2
    exit 1
fi

for grp in render video; do
    getent group "$grp" >/dev/null || sudo groupadd "$grp"
done

if [[ -z "$CURRENT_NAME_FOR_UID" && -z "$CURRENT_UID_FOR_NAME" ]]; then
    echo "👤 Creating service user '$SERVICE_USER' (UID $SERVICE_UID, nologin)..."
    sudo useradd -u "$SERVICE_UID" -m -s /usr/sbin/nologin -G render,video "$SERVICE_USER"
    echo "✅ Service user created."
else
    echo "✅ Service identity verified: $SERVICE_USER ($SERVICE_UID)"
    sudo usermod -aG render,video "$SERVICE_USER" 2>/dev/null || true
fi

# --- 4. Prepare v2 Data Directories ---
echo "📂 Preparing v2 data directories under: $DATA_ROOT"
DATA_SUBDIRS=(qdrant_storage qdrant_snapshots orchestrator_data sandbox_data sandbox_data/runs)
for sub in "${DATA_SUBDIRS[@]}"; do
    mkdir -p "$DATA_ROOT/$sub" 2>/dev/null || sudo mkdir -p "$DATA_ROOT/$sub"
done

if [[ "$DATA_ROOT" == "/home/$SERVICE_USER"* ]]; then
    sudo chown -R "$SERVICE_UID:$SERVICE_UID" "$DATA_ROOT"
    sudo chmod -R 750 "$DATA_ROOT"
fi

# --- 5. Config Directories & Bind Mount Portal ---
mkdir -p "$PROJECT_ROOT/configs"/{caddy/cloudflare_certs,cline,continue,searxng,vllm/vllm_tuning}

REAL_CONFIG_SRC=$(realpath -m "$PROJECT_ROOT/configs")
REAL_CONFIG_DST=$(realpath -m "$CONFIG_ROOT")

if [[ "$REAL_CONFIG_DST" != "$REAL_CONFIG_SRC" ]]; then
    sudo mkdir -p "$REAL_CONFIG_DST"
    if mountpoint -q "$REAL_CONFIG_DST"; then
        echo "✅ Config portal already mounted: $REAL_CONFIG_DST"
    else
        sudo mount --bind "$REAL_CONFIG_SRC" "$REAL_CONFIG_DST"
        echo "✅ Mounted config portal: $REAL_CONFIG_SRC -> $REAL_CONFIG_DST"
    fi
    sudo chown -R "$USER:$SERVICE_UID" "$REAL_CONFIG_SRC"
    sudo chmod -R 750 "$REAL_CONFIG_SRC"
else
    echo "✅ Using local configs directory: $REAL_CONFIG_SRC"
fi

CERT_PATH="$REAL_CONFIG_SRC/caddy/cloudflare_certs"
if [[ -d "$CERT_PATH" ]] && compgen -G "$CERT_PATH/*" >/dev/null; then
    sudo chmod 640 "$CERT_PATH"/* 2>/dev/null || true
fi

# --- 6. Isolated DAG Sandbox Git Worktree ---
if [[ -d "$PROJECT_ROOT/orchestrator/.git" || -f "$PROJECT_ROOT/orchestrator/.git" ]]; then
    if [[ -d "$SANDBOX_WORKTREE" ]]; then
        echo "✅ Sandbox worktree already exists: $SANDBOX_WORKTREE"
    else
        echo "🌿 Creating isolated orchestrator worktree at $SANDBOX_WORKTREE (branch: wip/dag-sandbox)..."
        git -C "$PROJECT_ROOT/orchestrator" worktree add "$SANDBOX_WORKTREE" -B wip/dag-sandbox
        echo "✅ Sandbox worktree ready."
    fi
else
    echo "⚠️  orchestrator submodule not initialized; skipping worktree creation."
fi

echo ""
echo "✨ v2 Host Bootstrap complete."
echo "   - Start main stack:        docker compose up -d"
echo "   - Enable LAN/SSH egress block (optional): ./$(basename "$0") --firewall"
