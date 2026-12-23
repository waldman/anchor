#!/usr/bin/env bash
# install.sh — Anchor installer
#
# Also installs what Anchor needs when missing: Ansible and boto3 (apt or dnf),
# and the waldman.anchor collection. See specs/11_install.md.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/waldman/anchor/master/install.sh | bash -s -- [OPTIONS]
#   ./install.sh [OPTIONS]
#   ./install.sh --upgrade [--version <ver>] [--install-dir <dir>] [--setup-systemd]
#
# Options:
#   --bucket            S3 bucket (required)
#   --node              Node path, e.g. home/production/web_server (required)
#   --region            AWS region (required)
#   --dynamodb-table    DynamoDB table name (default: fleet-state)
#   --poll-interval     Poll interval (default: 5m)
#   --access-key-id     AWS access key ID
#   --secret-access-key AWS secret access key
#   --aws-profile       AWS credentials profile
#   --secret-prefix     Secrets Manager prefix, written to [secrets].prefix
#   --version           Anchor version to install (default: latest)
#   --install-dir       Binary install directory (default: /usr/local/bin)
#   --setup-systemd     Install and enable systemd service
#   --upgrade           Upgrade an installed host and keep its config; restarts
#                       the anchor service if it is running

set -euo pipefail

# ── Variables ────────────────────────────────────────────────────────────────

BUCKET=""
NODE=""
REGION=""
DYNAMODB_TABLE="fleet-state"
POLL_INTERVAL="5m"
ACCESS_KEY_ID=""
SECRET_ACCESS_KEY=""
AWS_PROFILE=""
SECRET_PREFIX=""
VERSION=""
INSTALL_DIR="/usr/local/bin"
SETUP_SYSTEMD=false
UPGRADE=false
CONFIG_FLAGS=()

CONFIG_DIR="/etc/anchor"
CONFIG_FILE="$CONFIG_DIR/anchor.toml"
STATE_DIR="/var/lib/anchor"
SERVICE_FILE="/etc/systemd/system/anchor.service"
REPO="waldman/anchor"

COLLECTION_REPO="waldman/ansible-collection-anchor"
COLLECTION_VERSION="0.2.0"
COLLECTION_DIR="/usr/share/ansible/collections"
MIN_ANSIBLE="2.14"

TMP=""
trap '[[ -n "$TMP" ]] && rm -rf "$TMP"' EXIT

RED=$(tput setaf 1 2>/dev/null || true)
GRN=$(tput setaf 2 2>/dev/null || true)
YLW=$(tput setaf 3 2>/dev/null || true)
RST=$(tput sgr0 2>/dev/null || true)

info()  { echo "${GRN}==>${RST} $*"; }
warn()  { echo "${YLW}WARN:${RST} $*" >&2; }
error() { echo "${RED}ERROR:${RST} $*" >&2; exit 1; }

usage() {
  grep '^#' "$0" | sed 's/^# \?//'
  exit 0
}

# ── Argument parsing ──────────────────────────────────────────────────────────

[[ $# -eq 0 ]] && usage

while [[ $# -gt 0 ]]; do
  case "$1" in
    --bucket)            BUCKET="$2";            CONFIG_FLAGS+=(--bucket); shift 2 ;;
    --node)              NODE="$2";              CONFIG_FLAGS+=(--node); shift 2 ;;
    --region)            REGION="$2";            CONFIG_FLAGS+=(--region); shift 2 ;;
    --dynamodb-table)    DYNAMODB_TABLE="$2";    CONFIG_FLAGS+=(--dynamodb-table); shift 2 ;;
    --poll-interval)     POLL_INTERVAL="$2";     CONFIG_FLAGS+=(--poll-interval); shift 2 ;;
    --access-key-id)     ACCESS_KEY_ID="$2";     CONFIG_FLAGS+=(--access-key-id); shift 2 ;;
    --secret-access-key) SECRET_ACCESS_KEY="$2"; CONFIG_FLAGS+=(--secret-access-key); shift 2 ;;
    --aws-profile)       AWS_PROFILE="$2";       CONFIG_FLAGS+=(--aws-profile); shift 2 ;;
    --secret-prefix)     SECRET_PREFIX="$2";     CONFIG_FLAGS+=(--secret-prefix); shift 2 ;;
    --version)           VERSION="$2";           shift 2 ;;
    --install-dir)       INSTALL_DIR="$2";       shift 2 ;;
    --setup-systemd)     SETUP_SYSTEMD=true;     shift ;;
    --upgrade)           UPGRADE=true;           shift ;;
    --help|-h)           usage ;;
    *) error "Unknown option: $1" ;;
  esac
done

# ── Validation ────────────────────────────────────────────────────────────────

if [[ "$UPGRADE" == true ]]; then
  if [[ ${#CONFIG_FLAGS[@]} -gt 0 ]]; then
    error "${CONFIG_FLAGS[0]} cannot be used with --upgrade, which keeps the config"
  fi
  [[ -f "$CONFIG_FILE" ]] || error "nothing to upgrade: $CONFIG_FILE is missing; install first"
else
  [[ -z "$BUCKET" ]]  && error "--bucket is required"
  [[ -z "$NODE" ]]    && error "--node is required"
  [[ -z "$REGION" ]]  && error "--region is required"
fi

# ── Platform detection ────────────────────────────────────────────────────────

detect_platform() {
  local os arch
  os=$(uname -s | tr '[:upper:]' '[:lower:]')
  arch=$(uname -m)

  case "$arch" in
    x86_64)  arch="amd64" ;;
    aarch64|arm64) arch="arm64" ;;
    *) error "Unsupported architecture: $arch" ;;
  esac

  case "$os" in
    linux|darwin) ;;
    *) error "Unsupported OS: $os" ;;
  esac

  echo "${os}_${arch}"
}

# ── Ansible ───────────────────────────────────────────────────────────────────

# Package managers read /dev/null: with "curl | bash", stdin is this script.
install_ansible() {
  local missing=()
  command -v ansible-playbook >/dev/null || missing+=(ansible-core)
  python3 -c 'import boto3' 2>/dev/null || missing+=(python3-boto3)

  if [[ ${#missing[@]} -gt 0 ]]; then
    if command -v apt-get >/dev/null; then
      info "Installing ${missing[*]}..."
      apt-get update -qq </dev/null
      DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "${missing[@]}" </dev/null
    elif command -v dnf >/dev/null; then
      if [[ "${missing[*]}" == *python3-boto3* ]] && ! dnf list -q python3-boto3 </dev/null &>/dev/null; then
        info "Enabling EPEL, which provides python3-boto3..."
        dnf install -y -q epel-release </dev/null
      fi
      info "Installing ${missing[*]}..."
      dnf install -y -q "${missing[@]}" </dev/null
    else
      warn "No apt or dnf here. Install these yourself: ${missing[*]}"
    fi
  fi

  command -v ansible-playbook >/dev/null || return 0
  local version
  version=$(ansible-playbook --version </dev/null | sed -n '1s/.*core \([0-9.]*\).*/\1/p')
  if [[ "$(printf '%s\n' "$MIN_ANSIBLE" "$version" | sort -V | head -n 1)" != "$MIN_ANSIBLE" ]]; then
    warn "Ansible ${version:-(unknown version)} is too old for the waldman.anchor collection, which needs $MIN_ANSIBLE or newer"
  fi
}

install_collection() {
  if ! command -v ansible-galaxy >/dev/null; then
    warn "Ansible is missing, so the waldman.anchor collection was not installed. Install Ansible and run this again"
    return 0
  fi

  mkdir "$TMP/collection"
  curl -fsSL "https://github.com/${COLLECTION_REPO}/archive/refs/tags/v${COLLECTION_VERSION}.tar.gz" \
    | tar -xz -C "$TMP/collection" --strip-components=1
  ansible-galaxy collection install "$TMP/collection" --force -p "$COLLECTION_DIR" </dev/null >/dev/null
  info "Installed the waldman.anchor collection v${COLLECTION_VERSION} to $COLLECTION_DIR"
}

# ── Binary installation ───────────────────────────────────────────────────────

install_binary() {
  local platform="$1"
  TMP=$(mktemp -d)

  if [[ -z "$VERSION" ]]; then
    info "Fetching latest release..."
    VERSION=$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" \
      | grep '"tag_name"' | sed 's/.*"tag_name": *"v\([^"]*\)".*/\1/')
    [[ -z "$VERSION" ]] && error "Could not determine latest version"
  fi

  local url="https://github.com/${REPO}/releases/download/v${VERSION}/anchor_${VERSION}_${platform}.tar.gz"
  info "Downloading anchor v${VERSION} for ${platform}..."
  curl -fsSL "$url" -o "$TMP/anchor.tar.gz"

  tar -xzf "$TMP/anchor.tar.gz" -C "$TMP"
  install -m 0755 "$TMP/anchor" "$INSTALL_DIR/anchor"
  info "Installed anchor to $INSTALL_DIR/anchor"
}

# ── Config file ───────────────────────────────────────────────────────────────

write_config() {
  mkdir -p "$CONFIG_DIR" "$STATE_DIR"
  chmod 750 "$CONFIG_DIR"
  chmod 755 "$STATE_DIR"

  cat > "$CONFIG_FILE" <<EOF
[daemon]
node          = "${NODE}"
poll_interval = "${POLL_INTERVAL}"

[s3]
bucket = "${BUCKET}"

[aws]
region = "${REGION}"
EOF

  if [[ -n "$ACCESS_KEY_ID" && -n "$SECRET_ACCESS_KEY" ]]; then
    cat >> "$CONFIG_FILE" <<EOF
access_key_id     = "${ACCESS_KEY_ID}"
secret_access_key = "${SECRET_ACCESS_KEY}"
EOF
  elif [[ -n "$AWS_PROFILE" ]]; then
    cat >> "$CONFIG_FILE" <<EOF
profile = "${AWS_PROFILE}"
EOF
  fi

  cat >> "$CONFIG_FILE" <<EOF

[state]
dynamodb_table = "${DYNAMODB_TABLE}"
EOF

  if [[ -n "$SECRET_PREFIX" ]]; then
    cat >> "$CONFIG_FILE" <<EOF

[secrets]
prefix = "${SECRET_PREFIX}"
EOF
  fi

  cat >> "$CONFIG_FILE" <<EOF

[log]
level  = "info"
format = "json"
EOF

  chmod 600 "$CONFIG_FILE"
  info "Config written to $CONFIG_FILE"
}

# ── Systemd ───────────────────────────────────────────────────────────────────

setup_systemd() {
  cat > "$SERVICE_FILE" <<EOF
[Unit]
Description=Anchor configuration management daemon
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=${INSTALL_DIR}/anchor -config ${CONFIG_FILE} --daemon
Restart=on-failure
RestartSec=30s
StandardOutput=journal
StandardError=journal
# Stop signals the daemon only; it lets an in-flight ansible-playbook finish.
KillMode=mixed
TimeoutStopSec=30min

[Install]
WantedBy=multi-user.target
EOF

  systemctl daemon-reload
  systemctl enable --now anchor
  info "systemd service installed and started"
}

# Restart last, so the daemon starts on the new binary and collection at once.
# The stop lets a run in flight finish (KillMode=mixed), so this may wait.
restart_service() {
  if [[ "$SETUP_SYSTEMD" == true ]] || systemctl is-active --quiet anchor 2>/dev/null; then
    info "Restarting anchor (waits for a run in flight)..."
    systemctl restart anchor
    info "anchor restarted on v${VERSION}"
  else
    warn "anchor is not running as a service; restart it yourself to use v${VERSION}"
  fi
}

# ── Main ──────────────────────────────────────────────────────────────────────

PLATFORM=$(detect_platform)

install_ansible
install_binary "$PLATFORM"
[[ "$UPGRADE" == false ]] && write_config
install_collection

if [[ "$SETUP_SYSTEMD" == true ]]; then
  [[ $EUID -ne 0 ]] && error "--setup-systemd requires root"
  setup_systemd
fi

if [[ "$UPGRADE" == true ]]; then
  restart_service
elif [[ "$SETUP_SYSTEMD" == false ]]; then
  warn "--setup-systemd not set — run manually or add to systemd yourself"
  echo
  echo "  To run once:   anchor -config $CONFIG_FILE"
  echo "  To run daemon: anchor -config $CONFIG_FILE --daemon"
fi
