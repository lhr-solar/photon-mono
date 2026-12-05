# photon-next

photon-next is the client: a Dear ImGui/ImPlot UI (WASM page or native `photon-ui`) that connects straight to the Go server's `/v2` WebSocket. The existing native client (`Photon`) is not modified. The Go ingest server (`photon-server`) is the only backend, and runs on the PC.

With `-web-dir`, photon-server serves the page itself (the station bundle does this), at `http://127.0.0.1:6900/photon.html` on the **PC**. On a **laptop**, `photon client <pc-ip>` runs the UI against the PC's `/v2` socket. Wire format is protocol v2: [docs/protocol-v2.md](docs/protocol-v2.md).

## Architecture

```
car, CANP over TCP :6100
                │
                ▼
     photon-server (the PC; the only backend)
       CANP ingress, video, observer, /v2
                │  WebSocket /v2, LAN :6900
                ▼
     ImGui UI  photon/ui
       WASM:   photon.html (web-release preset)
       native: photon-ui.exe (desktop-* presets)
```

`photon-server` is the ingest server on the PC. The Oracle relay box is gone. Laptop clients connect to its `/v2` socket on `:6900`.

## Layout

| Path | Role |
| --- | --- |
| `photon/base` | JSON, endian |
| `photon/wire` | protocol v1, control plane, CANP, video framing |
| `photon/decode` | DBC parse/decode, interp |
| `photon/store` | TSDB, VSD1, video index, log sessions |
| `photon/net` | sockets, WebSocket, client auth |
| `photon/hw` | PCAN (native only) |
| `photon/synth` | track-sim solver, analysis |
| `photon/ui` | ImGui client (`photon-ui` / `photon.html`) |
| `web/` | shell + Emscripten build/serve scripts |
| `tools/` | `photon-export`, QA, log analysis |
| `../tests/native/` | CTest (`photon-tests`, `photon-export-tests`); all the repo's tests are under `../tests/` |
| `assets/` | DBC, fonts, models, tracks |

## Build

In the monorepo, `photon build` at the repo root builds this and assembles the runnable bundles in `out\dist` (see the root README). Underneath it are the presets in `CMakePresets.json`, which also work on their own from this folder. Windows host with clang, Ninja, CMake 3.25+:

```powershell
cmake --preset desktop-debug
cmake --build --preset desktop-debug
```

| Preset | Builds | Tree |
| --- | --- | --- |
| `headless-debug`, `headless-release` | `photon-export`, tests; no SDL, ImGui, or WebView2 | `..\out\build\headless-<config>` |
| `desktop-debug`, `desktop-release` | all of that plus `photon-ui` | `..\out\build\desktop-<config>` |
| `web-release` | the WASM page | `..\out\build\web-release` |

The WASM page needs emsdk loaded first, so build it from the repo root with `photon build client --ui web` (`photon setup client --ui web` installs emsdk once).

In a tree, binaries are at `photon-ui.exe` and `photon.html`. Run from a tree, they read `assets\` from this checkout. Install components (`server`, `client`, `desktop`, `web`, `tools`, `symbols`) copy each program with the assets it reads, for running anywhere: `cmake --install ..\out\build\desktop-debug --component desktop --prefix <dir>`.

## Run

photon-server serves the page on the PC (`photon station`). On a laptop, `photon client <pc-ip>` from the repo root runs the client bundle. From a tree:

```powershell
..\out\build\desktop-debug\photon-ui.exe --ws ws://<pc-ip>:6900/v2 --password <password>
.\web\scripts\serve.ps1
```

Open **http://127.0.0.1:8080/photon.html**. Do not open `photon.html` as `file://`. The page connects to `ws://127.0.0.1:6900/v2` by default, so run `photon server` on this machine first.

`photon-ui --ws` takes the server's `/v2` URL (default `ws://127.0.0.1:6900/v2`) and `--password` its password.

## Tests

```powershell
ctest --preset desktop-debug
```

`photon test` at the repo root runs these, the Go server tests, and the end-to-end tests against the bundles.
