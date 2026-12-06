"""A whole station: photon-server from the station bundle, serving the web page and the /v2 socket.

The server is the only backend now: the page and the UI speak /v2 straight to it. This
checks the page is served, a /v2 hello is answered with hello_ack, a wrong token is
refused, and the observer reports the client listeners. Ports are picked fresh each run,
so this can sit beside a live station.
"""

from __future__ import annotations

import json
import shutil
import socket
import tempfile
import unittest
from pathlib import Path

from support import (
    STRICT,
    Proc,
    WebSocket,
    client_auth,
    exe,
    bundle,
    free_port,
    http_get,
    require,
    wait_until,
)

PASSWORD = "e2e-station"


class Station(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        require(exe("station", "photon-server"), bundle("station") / "ui" / "photon.html")
        cls.tmp = Path(tempfile.mkdtemp(prefix="photon-e2e-station-"))
        cls.client_port = free_port()
        cls.observer_port = free_port()
        args = [
            exe("station", "photon-server"),
            "-data-dir", cls.tmp / "data",
            "-password", PASSWORD,
            "-archive=false",
            "-web-dir", bundle("station") / "ui",
            "-client-port", cls.client_port,
            "-cf-port", free_port(),
            "-observer", cls.observer_port,
            "-ingress", free_port(),
            "-video-ingress", free_port(udp=True),
        ]
        cls.server = Proc("station-server", args, cwd=cls.tmp)
        cls.server.wait_for_output("Ready to process streams", 30)
        cls.base = f"http://127.0.0.1:{cls.client_port}"

    @classmethod
    def tearDownClass(cls):
        code = cls.server.stop()
        shutil.rmtree(cls.tmp, ignore_errors=True)
        if STRICT:
            assert code == 0, cls.server.tail()

    def hello(self, token: str):
        ws = WebSocket("127.0.0.1", self.client_port, "/v2")
        try:
            ws.send_text(json.dumps({"type": "hello", "protocol": 2, "client": "photon-e2e", "token": token}))
            return ws.recv(10.0)
        finally:
            ws.sock.close()

    def test_page_is_served(self):
        status, body = http_get(self.base + "/photon.html")
        self.assertEqual(status, 200)
        self.assertIn(b"photon", body.lower())

    def test_hello_gets_hello_ack(self):
        frame = self.hello(PASSWORD)
        self.assertIsNotNone(frame, "no reply to the hello within 10 s")
        _, payload = frame
        ack = json.loads(payload)
        self.assertEqual(ack["type"], "hello_ack")
        self.assertEqual(ack["protocol"], 2)

    def test_wrong_token_gets_no_hello_ack(self):
        try:
            frame = self.hello("not-the-password")
        except (ConnectionError, OSError):
            return  # the server closed the socket: refused
        self.assertTrue(frame is None or json.loads(frame[1]).get("type") != "hello_ack",
                        "a wrong token was answered with hello_ack")

    def test_observer_reports_the_client_listeners(self):
        with socket.create_connection(("127.0.0.1", self.observer_port), timeout=5) as sock:
            sock.sendall(client_auth(PASSWORD))
            line = sock.makefile("rb").readline()
        meta = json.loads(line)
        self.assertIn("clients", meta)
        self.assertTrue(meta["clients"]["lan_listening"], "the LAN /v2 listener is not up")
        self.assertNotIn("v2", meta, "the metadata still carries the old v2 key")

    def test_zz_interrupt_shuts_down_cleanly(self):
        self.assertEqual(self.server.stop(), 0, self.server.tail())


if __name__ == "__main__":
    unittest.main()
