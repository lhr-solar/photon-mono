# Photon Server

Photon Server is the ingest server and the only backend on the **PC**: CANP from the car, video, the observer, and the protocol v2 socket (`/v2`) that the UI and the page connect to. Laptops connect to it over the LAN. The Oracle relay box is gone; the car connects straight to this process.

Telemetry rides the lightweight CANP wire protocol over TCP. Incoming H.264 from the car/pit is accepted as RTP/UDP, stored as a **separate** compressed elementary stream (never re-encoded), and served via GOP pointers. See [docs/video-protocol.md](docs/video-protocol.md) for the wire format.

## Architecture

```
                            ┌───────────────┐
                            │ Ingress Source│ (FPGA / CANP source)
                            └───────┬───────┘
                                    │ TCP :6100 (CANP)
                                    ▼
                         ┌────────────────────┐
                         │   photon-server    │  the server (on the PC)
                         │                    │
                         └───┬───────────┬────┘
            WS /v2 :6900 (LAN) │           │ TCP :5400 (JSON)
           ┌───────────────────┼───────────────────┐
           ▼                   ▼                   ▼
  ┌──────────────────┐ ┌──────────────────┐ ┌─────────────────┐
  │ UI and page      │ │ photon-observer  │ │ laptop UI       │
  │ 127.0.0.1:6900   │ │ 127.0.0.1:5400   │ │ <pc-ip>:6900    │
  └──────────────────┘ └──────────────────┘ └─────────────────┘

  Car/pit camera ── UDP :6200 RTP/H.264 (RTCP :6201) ──► VideoStore (./data/video/)
  Remote browsers ── Cloudflare Access ──► WS /v2 on 127.0.0.1:6901
```

## Ports

| Port | Protocol | Bind | Purpose |
|------|----------|------|---------|
| `6100` | TCP | `0.0.0.0` | Ingress: CANP telemetry from the car (`-ingress-port`, `-ingress`) |
| `6200` | UDP+TCP | `0.0.0.0` | Video ingress: RTP/H.264; TCP is length-prefixed (`-video-ingress-port`, `-video-ingress`) |
| `6201` | UDP | `0.0.0.0` | RTCP sender reports for video clock alignment (RTP port plus one) |
| `5400` | TCP | `0.0.0.0` | Observer: JSON telemetry / TUI (`-observer-port`, `-observer`) |
| `6900` | TCP (HTTP, WebSocket) | `0.0.0.0` | Protocol v2 clients on the LAN at `/v2`; the page at `/` with `-web-dir` (`-client-port`, `PHOTON_CLIENT_PORT`; `-v2-port` / `PHOTON_V2_PORT` are deprecated aliases) |
| `6901` | TCP (WebSocket) | `127.0.0.1` | Protocol v2 `/v2` behind Cloudflare Access (`-cf-port`, `PHOTON_CF_PORT`; `-v2-cf-port` / `PHOTON_V2_CF_PORT` are deprecated aliases) |
| `2222` | TCP | `127.0.0.1` | photon-sshd admin shell / SFTP |

## Build

```bash
go build -o photon-server ./server
go build -o photon-observer ./observer
```

## Run

Production is the PC scheduled task: `scripts/install-autostart.ps1` registers a watchdog that keeps `photon-server` and `photon-sshd` running (`scripts/ensure-running.ps1`).

By hand:

```bash
./photon-server            # defaults are correct; set PHOTON_PASSWORD or one is generated
./photon-observer          # TUI against 127.0.0.1:5400
```

`photon-server -h` lists the remaining flags (ports, data dir, web dir). You should not need them; the defaults are the deployed topology. With `-web-dir <folder>` the server also serves that folder at `/`; the station bundle does this with its `ui` folder, so the page is at `http://127.0.0.1:6900/photon.html`.

The server forwards `/mcp` and its Google sign-in paths to the [Photon MCP](gamma/README.md) server, `database-mcp` on `127.0.0.1:9100` (`PHOTON_MCP_URL` to change it). The MCP server checks every request. The page's **Agent link** button copies the address for users' own agents.

## Storage

The TSDB writer (`photon-index`) is retired, so this section covers the video store only:

```
data/
└── video/
    ├── video.vpt             # live pointer table
    └── segments/             # compressed H.264 elementary stream (.h264 + .idx)
```

On startup the server recovers existing segments, rebuilds missing video indexes from the `.h264` streams, and resumes appending. `SIGINT`/`SIGTERM` drain and flush cleanly.

## Tests

```bash
python ../tests/go/run.py test -count=1 ./server ./observer ./sshd ./cmd/...
```

The test files live in `tests/go/` at the repository root, grouped by package. The runner uses a temporary Go overlay so tests retain access to package internals without changing the production source tree. From the repository root, `photon test go` runs vet and these tests. Bare `go test` does not load the relocated tests. To include the unfinished cache package, run `python ../tests/go/run.py test ./...` (its failures are currently expected).
