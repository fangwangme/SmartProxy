#!/bin/bash
# SmartProxy launcher shim.
#
# Resolves the project root from this script's location so it works from any
# working directory, then execs the Go binary. With no command it starts the
# detached service, as v3.3.8's launcher did.

set -euo pipefail

PROJECT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BINARY="$PROJECT_DIR/.local/bin/smartproxy"

if [ ! -x "$BINARY" ]; then
    echo "SmartProxy binary not found at $BINARY"
    echo "Build it with: make build"
    exit 1
fi

if [ "$#" -eq 0 ]; then
    set -- start
fi

export SMARTPROXY_ROOT="$PROJECT_DIR"
exec "$BINARY" "$@"
