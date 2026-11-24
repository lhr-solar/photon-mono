"""photon server, photon station, and photon client: run a built bundle from out/dist."""

from __future__ import annotations

import os
import re
import subprocess
import sys
from pathlib import Path

from photon.common import DIST, ROOT, exe, fail, rel, show_command, state

CLIENT_PORT = 6900


def password() -> str:
    secret = os.environ.get("PHOTON_PASSWORD", "").strip()
    return secret or "laptop"


def data_dir() -> Path:
    folder = os.environ.get("PHOTON_DATA_DIR", "").strip()
    return Path(folder) if folder else ROOT / "data"


def in_bundle(bundle: str, *parts: str):
    path = DIST.joinpath(bundle, *parts)
    return path.resolve() if path.exists() else None


def split_host_port(spec: str, default_port: int):
    match = re.match(r"^(?P<host>.+):(?P<port>\d+)$", spec)
    if match:
        return match.group("host"), int(match.group("port"))
    return spec, default_port


def run_logged(program: Path, cwd, args) -> None:
    """Run a bundle's program in the foreground; its exit code is photon's."""
    cmd = [str(program)] + [str(a) for a in args]
    if state.dry_run:
        show_command("run", cmd, cwd)
        return
    proc = subprocess.Popen(cmd, cwd=cwd)
    try:
        code = proc.wait()
    except KeyboardInterrupt:
        # Ctrl+C reached the program too; let it shut down on its own.
        code = proc.wait()
    if code != 0:
        sys.exit(code)


def server(words, with_ui: bool) -> None:
    pw = password()
    data = data_dir()
    # A station is the server with the web page beside it; it has its own bundle.
    bundle = "station" if with_ui else "server"
    folder = DIST / bundle
    program = in_bundle(bundle, exe("photon-server"))
    ingress = None
    if words and words[0].lower() == "ingest":
        if len(words) < 2 or not words[1].isdigit():
            fail("photon server ingest needs a port", 2)
        ingress = words[1]
        words = words[2:]
    args = ["-data-dir", data, "-password", pw]
    if ingress:
        args += ["-ingress", ingress]
    if with_ui:
        args += ["-web-dir", folder / "ui"]
    args += words
    if not state.dry_run:
        data.mkdir(parents=True, exist_ok=True)
    print("ingest " + (ingress or "6100") + "  clients " + str(CLIENT_PORT) + "  password " + pw + "  data " + str(data))
    if with_ui:
        print("page http://127.0.0.1:%d/photon.html" % CLIENT_PORT)
    if program is None:
        if state.dry_run:
            show_command("run", [folder / exe("photon-server")] + args, folder)
            return
        fail(rel(folder) + " is not built. Run: photon build " + bundle)
    run_logged(program, folder, args)


def client(words) -> None:
    """photon client [FROM] [--ui desktop] [ui flags]. FROM is a photon-server: nothing for this
    machine, or HOST[:PORT] (the port defaults to 6900). The UI connects to its /v2 socket."""
    rest = list(words)
    if any(w.lower() in ("--ui", "-ui") for w in rest):
        i = next(i for i, w in enumerate(rest) if w.lower() in ("--ui", "-ui"))
        if i + 1 >= len(rest) or rest[i + 1].lower() != "desktop":
            fail("photon client runs the desktop UI; the web page is served by the server (photon station)", 2)
        del rest[i:i + 2]
    source = rest.pop(0) if rest and not rest[0].startswith("-") else None
    key = (source or "").lower()
    if key == "":
        host, port = "127.0.0.1", CLIENT_PORT
        print("from this machine")
    elif key == "oracle":
        fail("photon client oracle is retired: the Oracle relay box is gone; the car connects to photon-server", 2)
    elif key == "pcan" or Path(source).exists() or re.search(r"[\\/]", source) or re.search(r"\.(log|zip)$", key):
        fail("photon client " + source + " is retired with photon-backend; use a server (photon client HOST)", 2)
    else:
        host, port = split_host_port(source, CLIENT_PORT)
        print("from %s:%d" % (host, port))
    start_ui("ws://%s:%d/v2" % (host, port), rest)


def start_ui(ws_url: str, words) -> None:
    folder = DIST / "client"
    native = in_bundle("client", exe("photon-ui"))
    pw = password()
    if native is None:
        if not state.dry_run:
            fail(rel(folder) + " has no " + exe("photon-ui") + ". Run: photon build client")
        native = folder / exe("photon-ui")
    args = ["--ws", ws_url, "--password", pw] + list(words)
    print("password " + pw)
    print("ui " + str(native) + " -> " + ws_url)
    run_logged(native, native.parent, args)
