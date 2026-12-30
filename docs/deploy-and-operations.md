---
title: Deploy & operations
---

# Telem-Leader Deploy, Operations & Access Handover

This runbook documents the production Photon deployment on Oracle Cloud (`photon-oci`), safe read-only health/DB checks, database reconciliation, deployment steps, and the non-secret access handover checklist.

> **Security rule:** Never store passwords, InfluxDB tokens, SSH private keys, OAuth client secrets, or Cloudflare tunnel credentials in this repository or in documentation.

---

## 1. Production Topology (Verified Read-Only on `photon-oci`)

- **Host:** Oracle Cloud A1 (Ashburn), reserved public IP `150.136.31.14` (hostname `photon-server`, SSH alias `photon-oci`, user `ubuntu`; replaced the retired `150.136.85.207` relay).
- **Car uplink target:** `photon-server/car/stream_can_gps_v3.c` (on `photon-v2`, pending merge to `main`) targets `150.136.31.14:6100`.
- **Service user & runtime config:** `photon:photon` (data dir `/var/lib/photon` is mode `0750`, owned by `photon:photon`). While `photon-server`'s CLI default `-influx-db` is `photon_dev`, production writes to database `"photon"` (via service environment) with `-influx-queries 12`, `-mem-limit 96MiB` (default), `-archive=true` (default), and `-archive-remote ""`.

### Filesystem Layout (Verified)

| Path | Purpose |
|---|---|
| `/opt/photon/bin/photon-server` | Running `photon-server` binary |
| `/opt/photon/bin/photon-server.import` | Separate binary used for offline backfill/recovery jobs |
| `/opt/photon/bin/enable-decode.py` | Helper run at startup to enable CAN decoding |
| `/opt/photon/dbc/highnoon2026/` | Active DBC catalog (`HighNoon.dbc`) |
| `/opt/photon/web/` | Static WASM web UI bundle served at `/` (`photon.html`, `.js`, `.wasm`, `.data`, `models/`) |
| `/var/lib/photon/segments/<run-id>/` | Raw CANP v3 segments (`.seg` active, `.segz` compressed sealed chunks, `manifest.json`) |
| `/var/lib/photon/video/segments/` | Raw H.264 video segments (`.h264` + `.idx`) |
| `/var/lib/photon-import/data/segments/` | Historical imported raw segments (`~1.3 GiB`) |
| `/opt/influxdb3/influxdb3` | InfluxDB 3 Enterprise binary (`3.12.3`) |
| `/var/lib/influxdb3/` | InfluxDB 3 Enterprise data & catalog (`photon-cluster`) |

### Systemd Services & Listening Ports (Verified)

| Service | State / Bind | Purpose |
|---|---|---|
| `photon-server.service` | TCP `:6100`, UDP+TCP `:6200`, UDP `:6201`, TCP `:5400`, TCP `:6900` (`:6901` Cloudflare Access listener is currently off) | Ingest, decode, live ring, tiles/export, web UI |
| `influxdb3.service` | TCP `127.0.0.1:8181` | InfluxDB 3 Enterprise (`photon` database) |
| `cloudflared.service` | Outbound tunnel | Public HTTPS ingress to Photon |

---

## 2. Read-Only Health & DB Inspection (Verified)

Run these commands over SSH (`ssh photon-oci`) without modifying services or printing secrets:

```bash
# Service status and host resources
uptime; df -h /; free -h
systemctl status photon-server.service influxdb3.service cloudflared.service --no-pager -n 15

# Recent photon-server logs (excluding auth/scanner noise)
journalctl -u photon-server -n 200 --no-pager | grep -i -e influx -e archive -e error -e drop -e fail -e decode

# InfluxDB health check (loopback)
curl -sS -m 5 http://127.0.0.1:8181/health

# Read-only session list & duplicate-ID check (loopback; works when loopback auth is off)
curl -sS -m 10 -H "Content-Type: application/json" \
  -d '{"db":"photon","q":"SELECT id, start, \"end\", rev FROM session ORDER BY start DESC","format":"jsonl"}' \
  http://127.0.0.1:8181/api/v3/query_sql

# Verify raw segment & .segz integrity across all runs (requires sudo for /var/lib/photon)
sudo -u photon /opt/photon/bin/photon-server verify -data-dir /var/lib/photon

# Verify raw segment persistence for a run (requires sudo for /var/lib/photon)
sudo ls -la /var/lib/photon/segments/
sudo cat /var/lib/photon/segments/<run-id>/manifest.json
```

---

## 3. DB Reconciliation & Backfill (Verified Workflow)

Raw CANP segments under `/var/lib/photon/segments/<run-id>/` are the source of truth; InfluxDB 3 can always be reconciled by replaying them.

```bash
# 1. List recorded sessions (read-only)
sudo -u photon /opt/photon/bin/photon-server backfill -data-dir /var/lib/photon -list

# 2. Dry-run decode & row count (writes nothing to InfluxDB)
sudo -u photon /opt/photon/bin/photon-server backfill \
  -data-dir /var/lib/photon \
  -dbc-dir /opt/photon/dbc/highnoon2026 \
  -session <run-id> -dry-run

# 3. Replay one session into InfluxDB (idempotent; raises session rev)
sudo -u photon /opt/photon/bin/photon-server backfill \
  -data-dir /var/lib/photon \
  -dbc-dir /opt/photon/dbc/highnoon2026 \
  -influx-url http://127.0.0.1:8181 -influx-db photon \
  -session <run-id>
```

- **Verified behavior:** `backfill` skips sessions written within `-skip-recent` (default `2m`) unless explicitly named with `-session`, uses blocking writers that retry temporary InfluxDB errors, and stamps a higher `rev` on the `session` row so clients invalidate stale cached tiles.
- **Note on current binaries & duplicate `session` rows:** On `photon-oci`, the running `/opt/photon/bin/photon-server` is built from `f39fbc6` (`vcs.modified=true`) and `/opt/photon/bin/photon-server.import` (used for the Dec 2 backfill) is built from `f5c45b0` (`vcs.modified=true`). Before the uncommitted `listRuns` deduplication fix in `photon-server/server/tiles.go` is merged and deployed, a backfill or resent frame that moves a run's `start` earlier can leave two `session` rows for the same `id` in `runs_list`. Deploy a clean build containing that fix before running backfills on runs whose earliest timestamp may shift.

---

## 4. Deploy Procedure (Target Workflow — Confirm Before First Use)

> **Assumption / To Confirm:** The exact deploy script/command previously used to copy binaries into `/opt/photon/` is not checked into this repo. Verify the steps below in a maintenance window when the car is not streaming.

1. **Pre-deploy checks (local / CI):**
   - Confirm `photon-v2` (and any intended PRs such as MCP) is cleanly merged to `main` and CI is green on Linux + Windows.
   - Build clean (no `vcs.modified=true`) Linux ARM64 `photon-server` (`GOOS=linux GOARCH=arm64 go build -o photon-server ./server`) and the `web-release` UI bundle (`photon.html`, `photon.js`, `photon.wasm`, `photon.data`, `models/`).
   - Verify no active car drive is streaming (`journalctl -u photon-server -n 20` and `ss -tnp | grep :6100`).
2. **Stage & back up on `photon-oci`:**
   - Upload new binary to `/opt/photon/bin/photon-server.new` and new web bundle to `/opt/photon/web.new`.
   - Keep `/opt/photon/bin/photon-server.prev` and `/opt/photon/web.prev` for one-step rollback.
   - If deploying updated DBCs, stage into a new folder or verify `HighNoon.dbc` diff first.
3. **Swap & restart:**
   - `sudo systemctl stop photon-server.service` (drains active buffers and seals the active `.seg` chunk cleanly).
   - Atomically move `photon-server.new` → `photon-server` and `web.new` → `web`.
   - `sudo systemctl start photon-server.service`.
4. **Post-deploy verification:**
   - Check `systemctl status photon-server.service`, startup logs (`Store initialized`, `Frames -> InfluxDB`, `CAN decoding ... messages`), web UI load, WebSocket `/v2` `hello_ack`, and `runs_list`.
5. **Rollback:**
   - Stop `photon-server.service`, swap `.prev` back into place, and start `photon-server.service`.

---

## 5. Non-Secret Access Handover Inventory

Track transfer of each item below out-of-band (never via git or chat logs):

| System / Asset | Non-Secret Prerequisite | Current Status / Open Question |
|---|---|---|
| **Oracle Cloud (OCI) console & tenancy** | OCI account/role with access to the Ashburn A1 instance (`150.136.31.14`), reserved IP, and security list / firewall rules (`:6100`, `:6200`, `:6201`, `:6900`, `:22`) | **Open:** Confirm which team accounts hold OCI admin/operator access and billing/free-tier ownership |
| **SSH access to `photon-oci`** | Per-person SSH public key added to `ubuntu@150.136.31.14` (`~/.ssh/authorized_keys`) and `sudo` policy confirmed | **Open:** Confirm new telem-leader key provisioning & removal of departing keys |
| **Cloudflare Tunnel & Access** | Cloudflare Access enabled on `127.0.0.1:6901` (`-cf-team` / `-cf-aud`) for verified LHR email identity on `/`, `/v2`, `/export.csv`, and `/api/keys`, with **Bypass** rules for `/mcp` + OAuth paths (`/.well-known/*`, `/authorize`, `/token`, `/register`, `/consent`, `/auth/callback`) and `/v2` (when API-key clients connect over public HTTPS) | **Agreed:** Confirm canonical public hostname (`PHOTON_MCP_BASE_URL`) and apply Cloudflare Access policies during deploy |
| **Car ingress auth (`:6100`)** | Shared `PHOTON_INGRESS_TOKEN` configured in `photon-server.service` and `stream_can_gps_v3.c` (plus optional `PHOTON_OUTBOX_PATH` disk outbox on the car computer) | **Ready in code (`mcp-prep`):** Backwards-compatible until `PHOTON_INGRESS_TOKEN` is set on both ends |
| **Photon client login password** | Out-of-band ownership of `PHOTON_PASSWORD` configured in `photon-server.service` environment (LAN fallback) | **Open:** Confirm where the team stores/rotates `PHOTON_PASSWORD` |
| **InfluxDB 3 Enterprise license & auth** | At-Home license email ownership (`PHOTON_INFLUX_LICENSE_EMAIL`); keep `--without-auth` on loopback `127.0.0.1:8181` (`database_mcp.py` allows empty `INFLUX_TOKEN` on loopback) | **Agreed:** Confirm license email owner |
| **Google Cloud OAuth & MCP (`systemd`)** | Google Auth Platform OAuth Web Client (`GOOGLE_CLIENT_ID` / secret) with redirect URI `https://photon.lhrsolar.org/auth/callback`, `photon-mcp.service` (`systemd`, no Docker) bound to `127.0.0.1:9100`, and explicit LHR-only allowlist (`PHOTON_MCP_ALLOWED` / `PHOTON_MCP_ALLOWED_FILE`, out of git, with temporary UT-only name fallback for missing/`@eid.utexas.edu` rows) | **Agreed:** Confirm GCP project owner and pin the remaining active 2027 roster emails (`19` missing, `8` `@eid.utexas.edu`) |
| **GitHub repository & CI** | Maintainer/write access on `lhr-solar/photon-mono`, branch protection on `main`, and GitHub Pages (`docs/`) deployment | **Open:** Confirm who has admin/merge rights for `main` |
| **Car / FPGA uplink** | Access to update `SERVER_IP`, `PHOTON_INGRESS_TOKEN`, and `PHOTON_OUTBOX_PATH` in `stream_can_gps_v3.c` on the car computer | **Open:** Confirm car-side SSH/deploy owner |
| **Off-box raw segment backup (`rclone`)** | Configure an `rclone` remote (e.g. S3/B2/Drive) and pass `-archive-remote <remote>:photon/segments` to `photon-server.service` | **Open (deferred):** Currently `-archive-remote ""` (local `.segz` compression only; no off-box copy) |
