#!/usr/bin/env bash
# Lossless Block Memory (lbm) — macOS / Linux One-Click Installer
# Builds/installs `lbm` to ~/.local/bin/lbm, initializes Global Brain,
# and installs portable global hooks for Antigravity, Codex, Claude Code, and OpenCode.
set -euo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INSTALL_DIR="${HOME}/.local/bin"
TARGET_BIN="${INSTALL_DIR}/lbm"

mkdir -p "${INSTALL_DIR}"

echo "[1/4] Building lbm..."
(cd "${REPO_DIR}" && CGO_ENABLED=0 go build -ldflags="-s -w" -o "${TARGET_BIN}" ./cmd/lbm)
chmod +x "${TARGET_BIN}"

if [[ ":${PATH}:" != *":${INSTALL_DIR}:"* ]]; then
  export PATH="${INSTALL_DIR}:${PATH}"
  echo "[NOTE] Add this line to your ~/.zshrc or ~/.bashrc:"
  echo "  export PATH=\"\$HOME/.local/bin:\$PATH\""
fi

echo "[2/4] Installed lbm -> ${TARGET_BIN}"
echo "[3/4] Initializing Global Brain (~/.lbm/global)..."
"${TARGET_BIN}" init --global

if [[ "${1:-}" != "--skip-global-hooks" ]]; then
  echo "[4/4] Installing global hooks for Antigravity, Codex, Claude Code, OpenCode..."
  "${TARGET_BIN}" install-hooks all --global --lbm-bin "${TARGET_BIN}"
fi

echo "Done! Any git repo containing .lbm/ + portable hooks will now work automatically across agents."
