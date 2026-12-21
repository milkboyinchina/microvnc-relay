#!/usr/bin/env bash
# install-systemd.sh — Installs microvnc-relay as a systemd service on Debian/Ubuntu/Raspberry Pi OS
#
# Stage 2 (DEC9): by default this script migrates the service to a dedicated
# `uvnc` system user (Stage 2 hardening: User/Group + CAP_NET_BIND_SERVICE via
# a systemd drop-in). To keep the service running as root (Stage 1 only,
# backward compatible), pass --keep-root or set MICROVNC_KEEP_ROOT=1.
#
# Rollback from Stage 2 back to root:
#   sudo rm /etc/systemd/system/microvnc-relay.service.d/10-uvnc-stage2.conf
#   sudo systemctl daemon-reload && sudo systemctl restart microvnc-relay
set -euo pipefail

KEEP_ROOT="${MICROVNC_KEEP_ROOT:-0}"

# Strip a leading/embedded --keep-root flag so positional args stay
# $1=binary $2=config $3=targets. Safe expansion for empty arrays (bash >= 4.4).
ARGS=()
for arg in "$@"; do
    if [[ "$arg" == "--keep-root" ]]; then
        KEEP_ROOT=1
    else
        ARGS+=("$arg")
    fi
done
if [[ ${#ARGS[@]} -gt 0 ]]; then
    set -- "${ARGS[@]}"
else
    set --
fi

ARCH="$(uname -m)"
DEFAULT_BIN="./microvnc-relay-linux-armv7"
if [[ "$ARCH" == "armv6l" ]]; then
    DEFAULT_BIN="./microvnc-relay-linux-armhf"
elif [[ "$ARCH" == "aarch64" ]]; then
    DEFAULT_BIN="./microvnc-relay-linux-arm64"
elif [[ "$ARCH" == "x86_64" ]]; then
    DEFAULT_BIN="./microvnc-relay-linux-amd64"
fi

BIN_SRC="${1:-$DEFAULT_BIN}"
CONFIG_SRC="${2:-./config.example.yaml}"
TARGETS_SRC="${3:-./targets.example.yaml}"

SERVICE_USER="uvnc"
SERVICE_GROUP="uvnc"
CONFIG_DIR="/etc/microvnc-relay"
RUN_DIR="/run/microvnc-relay"
DROPIN_DIR="/etc/systemd/system/microvnc-relay.service.d"
DROPIN_FILE="$DROPIN_DIR/10-uvnc-stage2.conf"

echo "==> Installing μVNC Relay systemd service (detected arch: $ARCH)..."

if [[ $EUID -ne 0 ]]; then
   echo "Error: This script must be run as root (e.g. sudo bash scripts/install-systemd.sh)" >&2
   exit 1
fi

if [[ ! -f "$BIN_SRC" ]]; then
    # Try local native build if binary not passed
    if [[ -f "./microvnc-relay" ]]; then
        BIN_SRC="./microvnc-relay"
    else
        echo "Error: Binary not found at $BIN_SRC" >&2
        exit 1
    fi
fi

# 1. Install binary
echo "==> Copying binary ($BIN_SRC) to /usr/local/bin/microvnc-relay..."
install -m 0755 "$BIN_SRC" /usr/local/bin/microvnc-relay

# 2. Setup configuration directory and initial config + targets
mkdir -p "$CONFIG_DIR"
# RuntimeDirectory is recreated by systemd on every boot; create it now for
# manual runs and for the PID file immediately after installation.
install -d -m 0750 "$RUN_DIR"
if [[ ! -f "$CONFIG_DIR/config.yaml" ]]; then
    echo "==> Creating default $CONFIG_DIR/config.yaml from $CONFIG_SRC..."
    cp "$CONFIG_SRC" "$CONFIG_DIR/config.yaml"
    chmod 0600 "$CONFIG_DIR/config.yaml"
else
    echo "==> Preserving existing $CONFIG_DIR/config.yaml"
fi

if [[ ! -f "$CONFIG_DIR/targets.yaml" && -f "$TARGETS_SRC" ]]; then
    echo "==> Creating default $CONFIG_DIR/targets.yaml from $TARGETS_SRC..."
    cp "$TARGETS_SRC" "$CONFIG_DIR/targets.yaml"
    # B12b: targets.yaml lists internal VNC hosts/ports; keep it owner-only
    # (0600) so the daemon's permissive-mode check stays silent.
    chmod 0600 "$CONFIG_DIR/targets.yaml"
elif [[ -f "$CONFIG_DIR/targets.yaml" ]]; then
    echo "==> Preserving existing $CONFIG_DIR/targets.yaml"
    # Tighten a pre-existing loose file to match the B12b expectation.
    chmod 0600 "$CONFIG_DIR/targets.yaml"
fi

# 3. Install MTU-probing sysctl. Keep existing unrelated settings intact.
SYSCTL_FILE="/etc/sysctl.d/99-microvnc-relay.conf"
if ! grep -qs '^net.ipv4.tcp_mtu_probing[[:space:]]*=' "$SYSCTL_FILE" 2>/dev/null; then
    echo "==> Enabling net.ipv4.tcp_mtu_probing=1..."
    {
        [[ -f "$SYSCTL_FILE" ]] && cat "$SYSCTL_FILE"
        echo "net.ipv4.tcp_mtu_probing = 1"
    } > "${SYSCTL_FILE}.tmp"
    chmod 0644 "${SYSCTL_FILE}.tmp"
    mv "${SYSCTL_FILE}.tmp" "$SYSCTL_FILE"
    sysctl --system >/dev/null 2>&1 || sysctl -p "$SYSCTL_FILE" >/dev/null 2>&1 || true
fi

# 4. Check that the memory cgroup is available; otherwise MemoryHigh/MemoryMax
# in the unit are inert.
if ! grep -qw memory /proc/cgroups 2>/dev/null; then
    echo "WARN: memory cgroup is not enabled; systemd MemoryHigh/MemoryMax will not enforce a ceiling." >&2
elif [[ ! -f /sys/fs/cgroup/memory.max && ! -f /sys/fs/cgroup/memory/memory.limit_in_bytes ]]; then
    echo "WARN: memory controller files not found; check cgroup v1/v2 configuration." >&2
fi

# 5. Stage 2 migration (DEC9): dedicated uvnc user + drop-in. Skipped with
# --keep-root / MICROVNC_KEEP_ROOT=1, which leaves the service running as root
# (Stage 1 hardening only) for backward compatibility.
if [[ "$KEEP_ROOT" == "1" ]]; then
    echo "==> --keep-root set: staying with the root service unit (Stage 1 hardening only)."
    if [[ -f "$DROPIN_FILE" ]]; then
        echo "==> Removing existing Stage 2 drop-in $DROPIN_FILE so the service runs as root again..."
        rm -f "$DROPIN_FILE"
        rmdir "$DROPIN_DIR" 2>/dev/null || true
    fi
    echo "==> To migrate to the dedicated uvnc user later, re-run without --keep-root."
else
    echo "==> Stage 2 migration: creating dedicated $SERVICE_USER system user..."
    if ! getent group "$SERVICE_GROUP" >/dev/null 2>&1; then
        groupadd --system "$SERVICE_GROUP"
        echo "    created group $SERVICE_GROUP"
    fi
    if ! id -u "$SERVICE_USER" >/dev/null 2>&1; then
        useradd --system --gid "$SERVICE_GROUP" --no-create-home \
            --shell /usr/sbin/nologin --comment "μVNC Relay service" "$SERVICE_USER"
        echo "    created user $SERVICE_USER"
    else
        echo "    user $SERVICE_USER already exists"
    fi

    # Hand ownership of the config dir + PID dir to the service user so it can
    # write auth.json / targets.yaml / its PID file. Existing file contents are
    # preserved (this is a chown, not a rewrite).
    echo "==> Chowning $CONFIG_DIR and $RUN_DIR to $SERVICE_USER:$SERVICE_GROUP..."
    chown -R "$SERVICE_USER:$SERVICE_GROUP" "$CONFIG_DIR"
    chmod 0750 "$CONFIG_DIR"
    [[ -f "$CONFIG_DIR/config.yaml" ]]  && chmod 0600 "$CONFIG_DIR/config.yaml"
    [[ -f "$CONFIG_DIR/targets.yaml" ]] && chmod 0600 "$CONFIG_DIR/targets.yaml"
    # auth.json holds the bcrypt hash; owner-only.
    if [[ -f "$CONFIG_DIR/auth.json" ]]; then
        chown "$SERVICE_USER:$SERVICE_GROUP" "$CONFIG_DIR/auth.json"
        chmod 0600 "$CONFIG_DIR/auth.json"
    fi
    [[ -d "$RUN_DIR" ]] && chown "$SERVICE_USER:$SERVICE_GROUP" "$RUN_DIR"

    echo "==> Writing Stage 2 drop-in $DROPIN_FILE..."
    install -d -m 0755 "$DROPIN_DIR"
    cat > "$DROPIN_FILE" <<EOF
# Stage 2 (DEC9): run μVNC Relay as the dedicated $SERVICE_USER user with only
# CAP_NET_BIND_SERVICE (virtual_port may be < 1024). Generated by
# scripts/install-systemd.sh. Rollback: delete this file, then
#   systemctl daemon-reload && systemctl restart microvnc-relay
[Service]
User=$SERVICE_USER
Group=$SERVICE_GROUP
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
AmbientCapabilities=CAP_NET_BIND_SERVICE
EOF
    chmod 0644 "$DROPIN_FILE"
fi

# 6. Install systemd service unit
echo "==> Installing systemd unit file..."
install -m 0644 packaging/systemd/microvnc-relay.service /etc/systemd/system/microvnc-relay.service

# 7. Reload and enable
systemctl daemon-reload
systemctl enable microvnc-relay.service

# Apply the new unit/drop-in to an already-running service. try-restart is a
# no-op when the unit is not running, so a fresh install is unaffected.
echo "==> Restarting the service if it is running (try-restart) to apply the new unit/drop-in..."
systemctl try-restart microvnc-relay.service || echo "WARN: could not restart microvnc-relay; restart it manually." >&2

echo "==> Installation complete! To start μVNC Relay now (if it is not running), run:"
echo "    sudo systemctl start microvnc-relay"
echo "==> First-run setup token:"
echo "    sudo journalctl -u microvnc-relay -n 50 | grep -i 'setup token'"
echo "==> To inspect live logs:"
echo "    journalctl -u microvnc-relay -f"
if [[ "$KEEP_ROOT" != "1" ]]; then
    echo "==> Service runs as $SERVICE_USER (Stage 2). Rollback to root:"
    echo "    sudo rm $DROPIN_FILE && sudo systemctl daemon-reload && sudo systemctl restart microvnc-relay"
fi
