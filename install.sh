#!/usr/bin/env bash
# Build claude-app-bridge and copy it to ~/.local/bin (or $PREFIX/bin). Needs Go 1.26+.
# Then: claude-app-bridge setup --cwd AGENT_FOLDER [--model haiku] [--listen 127.0.0.1:8790]
set -euo pipefail
cd "$(dirname "$0")"
VERSION="$(tr -d ' \n' < VERSION)"
BIN="${PREFIX:-$HOME/.local}/bin"
mkdir -p "$BIN" dist
CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$VERSION" -o dist/claude-app-bridge .
install -m 755 dist/claude-app-bridge "$BIN/claude-app-bridge"
echo "installed $BIN/claude-app-bridge $VERSION"
case ":$PATH:" in *":$BIN:"*) ;; *) echo "note: $BIN is not in PATH" ;; esac
if [ -f "${XDG_STATE_HOME:-$HOME/.local/state}/claude-app-bridge/config.json" ]; then
  echo "already configured: run claude-app-bridge setup again to point the hooks and the service at this build"
fi
