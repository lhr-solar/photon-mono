"""photon's help text, which photon help and a mistyped build both print."""

import os

DIST = os.path.join("out", "dist")
BUILD = os.path.join("out", "build")

USE = f"""Photon is two programs. Run the one you need, and name the use case.

  photon setup [server] [client] [station] [tools] [--ui desktop|web|both] [--pcan] [--build]
      Install what those pieces need to build on this machine.

  photon build [server] [client] [station] [tools] [--ui desktop|web|both] [--config Debug|Release]
      Build those pieces, then assemble one runnable bundle each under {DIST}:
        server   photon-server, photon-sshd (no desktop UI libraries)
        client   the UI --ui names (desktop when omitted)
        station  server and client with the web page photon-server serves
        tools    photon-export, photon-observer
      symbols holds the Windows .pdb files. Build trees are {os.path.join(BUILD, "<preset>")}.
      Plain photon build is server and the desktop client.

  photon test [go] [native] [e2e] [--config Debug|Release] [--strict]
      go       go vet and the photon-server package tests
      native   ctest in each native tree for --config, and the video decoder glue test
      e2e      tests/e2e against {DIST}: the CANP source into a server, the server's
               /v2 hello and the web page in a headless browser. --strict fails
               on a missing piece instead of skipping it.
      No words runs all three.

  photon clean [--deps]
      Remove out{os.sep} (build trees and bundles), and the old build{os.sep} and .artifacts* trees.
      --deps also removes {os.path.join("photon-next", ".external")} (fetched libraries, emsdk).
      data{os.sep} is never touched.

  photon server [ingest PORT]
      Ingest only, from {os.path.join(DIST, "server")}. The DAQ dials the CAN ingress on port 6100, or PORT.
      Clients connect to /v2 on port 6900.

  photon station [ingest PORT]
      Server and the web page on this machine, from {os.path.join(DIST, "station")}.
      The page is at http://127.0.0.1:6900/photon.html.

  photon client [HOST[:PORT]]
      The desktop UI from {os.path.join(DIST, "client")}, connected to a server's /v2 socket:
        (nothing)     this machine, 127.0.0.1:6900
        HOST[:PORT]   a server; the port defaults to 6900
      Video, history and live data all come over that one socket.

  photon influx [--auth] [--bind HOST:PORT]
      InfluxDB 3 Core for photon-server's frame rows: file storage in {os.path.join("<data>", "influxdb3")},
      WAL flushed every 250 ms (matching -influx-flush), on 127.0.0.1:8181, no auth unless --auth.
      Install it by hand: unpack the influxdb3-core zip from dl.influxdata.com into
      {os.path.join("%LOCALAPPDATA%", "influxdb3", "<version>")} (Windows), or put influxdb3 on PATH, or set PHOTON_INFLUXDB3.

Flags after that are passed through to photon-server or photon-ui (--password, -ingress, ...).
PHOTON_PASSWORD defaults to laptop. PHOTON_DATA_DIR defaults to <repo>/data.
--dry-run on any command prints what it would run instead of running it.
"""
