#!/usr/bin/env bash
# Compatibility launcher for the Linux station.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)

usage() {
    cat <<'EOF'
  scripts/photon.sh build
      Build the release station bundle with photon-server and the web UI into out/dist/station.

  scripts/photon.sh station [flags]
      Serve the page at http://127.0.0.1:6900/photon.html by default.
      /mcp and Google sign-in go to database-mcp (photon-server/gamma) on :9100.
      Flags are passed to photon-server (-host 127.0.0.1 keeps it on loopback).

PHOTON_PASSWORD defaults to laptop. PHOTON_DATA_DIR defaults to <repo>/data.
EOF
}

case "${1:-}" in
    build)
        shift
        exec "$ROOT/photon" build station --config Release "$@"
        ;;
    station)
        shift
        exec "$ROOT/photon" station "$@"
        ;;
    *) usage ;;
esac
