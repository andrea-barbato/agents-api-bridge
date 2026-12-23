#!/usr/bin/env bash
# Build agents-api-bridge and copy it to ~/.local/bin (or $PREFIX/bin). Needs Go 1.26+.
# Then: agents-api-bridge setup --cwd AGENT_FOLDER [--model haiku] [--listen 127.0.0.1:8790]
set -euo pipefail
cd "$(dirname "$0")"
VERSION="$(tr -d ' \n' < VERSION)"
BIN="${PREFIX:-$HOME/.local}/bin"
mkdir -p "$BIN" dist
CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$VERSION" -o dist/agents-api-bridge .
for name in agents-api-bridge claude-app-bridge; do
  if [ -d "$BIN/$name" ]; then
    echo "cannot replace directory $BIN/$name" >&2
    exit 1
  fi
done
install -m 755 dist/agents-api-bridge "$BIN/agents-api-bridge"
# Keep existing hooks, services and scripts working across upgrades.
ln -sfn agents-api-bridge "$BIN/claude-app-bridge"
echo "installed $BIN/agents-api-bridge $VERSION (alias: claude-app-bridge)"
case ":$PATH:" in *":$BIN:"*) ;; *) echo "note: $BIN is not in PATH" ;; esac
if [ -f "${XDG_STATE_HOME:-$HOME/.local/state}/claude-app-bridge/config.json" ]; then
  echo "already configured: run agents-api-bridge setup again to point the hooks and the service at this build"
fi
