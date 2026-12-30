---
title: How to Photon
---

# How to Photon

This guide covers how Photon works end to end and how to build, test, and run it locally. For day-to-day UI usage during a stint, see [Navigate](/), [Open the page](/open.html), and [Test day](/test-day.html). For production server operations on Oracle Cloud, see [Deploy & operations](/deploy-and-operations.html).

> **Verification note:** Commands and paths below marked **Verified** were checked against `photon-v2` (`eb9a7b1`). Items marked **Open / Unverified** need confirmation before relying on them in production.

## Architecture (Verified)

Photon has two main programs in this monorepo (`photon-mono`):

1. **`photon-server` (`photon-server/` — Go):** The ingest server and the only backend.
   - Accepts CANP v3 telemetry from the car over TCP `:6100` (`-ingress-port`) and H.264 RTP video over UDP/TCP `:6200` (RTCP `:6201`).
   - Persists raw CANP records into run folders under `<data-dir>/segments/<run-id>/` (`000001.seg`, compressed to `.segz` when `-archive` is on) and raw H.264 elementary streams under `<data-dir>/video/segments/`.
   - Decodes CAN frames using the DBC folder (`-dbc-dir`, default `dbc/highnoon2026`) and writes decoded rows to **InfluxDB 3** (`/api/v3/write_lp`) using per-message tables:
     - `frame_<message>` (raw decoded frames)
     - `rollup_1s_<message>` (1-second min/max/sum/count rollups)
     - `activity` (one row per run and active second, used for coverage)
     - `session` (run start/end/DBC SHA/rev metadata)
     - `signal_def` (DBC scaling metadata)
   - Serves the web UI bundle (`-web-dir`) and the client WebSocket (`/v2`) on `:6900` (`-client-port`), optional Cloudflare Access listener on `127.0.0.1:6901` (`-cf-port`), and the JSON observer on `:5400` (`-observer-port`).
2. **`photon-next` (`photon-next/` — C++20 / ImGui / SDL2 / Emscripten):** The client UI.
   - Builds as a native desktop app (`photon-ui`) and as a WASM web page (`photon.html` + `photon.js` + `photon.wasm` + `photon.data`).
   - Speaks protocol v2 over WebSocket `/v2` (protocol v1 was removed in `05c5c3a`).
3. **InfluxDB 3 (`127.0.0.1:8181`):** Stores decoded history for tile queries and CSV exports (`/export.csv`). Production runs **InfluxDB 3 Enterprise** (free At-Home license, supports compaction); local dev can use Enterprise or Core via `photon influx`.
4. **Optional MCP server (`origin/mcp-addition`, pending merge):** Read-only SQL MCP server (`photon-server/gamma/database_mcp.py`) designed to run in Docker on loopback `127.0.0.1:9100`, proxied behind `photon-server` on `/mcp` and OAuth callback paths (`tests/go/server/mcp_proxy_test.go` covers the Go proxy; focused Python tests in `photon-server/gamma/tests/test_database_mcp.py` are staged in `mcp-prep` and require `uv sync --frozen && uv run pytest` to run against FastMCP).

## Local Setup & Build (Verified)

Use `.\photon.cmd` on Windows or `./photon` on macOS/Linux from the repository root (requires Python 3.9+):

```bash
# Install toolchains (CMake, Ninja, clang, Go, and emsdk for --ui web)
photon setup station --ui both --build

# Or build individual bundles into out/dist/<bundle>
photon build server --config Release
photon build client --ui desktop --config Release
photon build client --ui web --config Release
photon build station --ui both --config Release
photon build tools --config Release
```

Direct CMake presets (from `photon-next/`):

```bash
# Native desktop UI + C++ test binaries (builds into out/build/desktop-release)
cmake --preset desktop-release
cmake --build --preset desktop-release
ctest --preset desktop-release --output-on-failure

# WebAssembly UI (activate existing emsdk first; builds into out/build/web-release)
cmake --preset web-release
cmake --build --preset web-release
```

> **Prerequisite note (Verified):** `scripts/photon/web.py` pins `EMSDK_VERSION = "6.0.13"`. If a machine has an older `emsdk` (e.g., `6.0.12`) and you do not want to download/upgrade, activate `emsdk_env` directly and run `cmake --preset web-release && cmake --build --preset web-release`.

## Running Tests (Verified)

Go tests live under `tests/go/` and are overlaid onto `photon-server/` packages by `tests/go/run.py`. **Bare `go test` inside `photon-server/` will not find them.**

```bash
# Go vet + server/dbc/observer/sshd/cmd tests
python tests/go/run.py vet ./...
python tests/go/run.py test -count=1 ./server ./dbc ./observer ./sshd ./cmd/...

# Note: on photon-v2 HEAD (eb9a7b1), `./dbc` (29 CAN/DBC tests) is omitted from
# `photon test go` and `.github/workflows/ci.yml`; adding it is staged in `mcp-prep`.

# Native C++ tests + WebCodecs video regression test
photon test native --config Release
node tests/web/test_video_webcodecs.cjs

# Script unit tests
python -m unittest discover -s tests/scripts -t tests/scripts -v

# End-to-end station tests (requires a freshly built station bundle in out/dist or PHOTON_DIST_DIR)
python -m unittest discover -s tests/e2e -t tests/e2e -v
```

- `tests/e2e/test_canp.py` compiles the Linux car-side C streamer and runs only on Linux (skipped on Windows).
- `photon-server/cache` is an unfinished package; its test failures are currently expected and non-blocking in CI.

## Running Locally (Verified)

```bash
# 1. Start local InfluxDB 3 (optional; pass -influx-url off to run without history)
photon influx

# 2. Start a local station (server + web UI on http://127.0.0.1:6900/photon.html)
photon station

# 3. Or connect the native desktop UI to a running server
photon client                    # connects to 127.0.0.1:6900
photon client <host>:6900        # connects to a remote server
```

`PHOTON_PASSWORD` defaults to `laptop` when launched through `photon`; running `photon-server` directly generates a random password if unset.

## DBC & CAN Notes

- **Verified:** Production currently decodes with `photon-server/dbc/highnoon2026` (`HighNoon.dbc`, 130 messages).
- **Verified:** Newer 2027 specs live under `photon-server/dbc/spec` and `photon-server/dbc/spec-cdr` (selected via `-dbc-dir` or `PHOTON_DBC_DIR`).
- **Locally prepared (`mcp-prep`, not yet deployed):** `photon-server` caches historical `(factor, offset)` from InfluxDB's `signal_def` table when viewing or exporting runs recorded under a different `dbc_sha` than the live catalog.

## API Keys for Scripts & Subscriptions (Locally Prepared in `mcp-prep` — Not Yet Deployed)

Once Priority 1 lands and is deployed, LHR members can create personal API keys (`photon_k_...`) for authenticating WebSocket `/v2` live data subscriptions without sharing `PHOTON_PASSWORD`:

```bash
# Behind Cloudflare Access (:6901), keys are automatically scoped to your verified LHR email.
# On LAN (:6900), authenticate with PHOTON_PASSWORD via Authorization: Bearer or X-Photon-Password.

# Create a key (plaintext key is returned ONCE; only SHA-256 hash is stored in <data-dir>/api_keys.json)
curl -X POST -H "Authorization: Bearer <token-or-cf-jwt>" \
  -H "Content-Type: application/json" \
  -d '{"label":"track-script"}' \
  http://127.0.0.1:6900/api/keys

# List keys (metadata only; never returns plaintext or hash)
curl -H "Authorization: Bearer <token-or-cf-jwt>" http://127.0.0.1:6900/api/keys

# Revoke a key (immediately blocks further /v2 connections)
curl -X DELETE -H "Authorization: Bearer <token-or-cf-jwt>" http://127.0.0.1:6900/api/keys/<key-id>
```

Connect to `/v2` using either `Authorization: Bearer photon_k_...` on the WebSocket upgrade request (works on both LAN and Cloudflare listeners) or by passing the key as `hello.token` (on LAN).
