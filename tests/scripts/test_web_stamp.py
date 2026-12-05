"""Cache-token stamping of photon.html (scripts/photon/web.py).

Run from the repository root: python -m unittest discover -s tests/scripts
"""

from __future__ import annotations

import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scripts"))

from photon import web  # noqa: E402

V = "20260905ab-0123456789"


class StampHtml(unittest.TestCase):
    def test_bare_script_tag(self):
        self.assertEqual(web.stamp_html("<script src=photon.js></script>", V),
                         f"<script src=photon.js?v={V}></script>")

    def test_quoted_script_tag(self):
        self.assertEqual(web.stamp_html('<script src="photon.js"></script>', V),
                         f'<script src="photon.js?v={V}"></script>')

    def test_restamping_replaces_the_old_token(self):
        page = "<script src=photon.js?v=20260905ab-d6f971401f></script>"
        self.assertEqual(web.stamp_html(page, V), f"<script src=photon.js?v={V}></script>")

    def test_a_page_stamped_twice_is_repaired(self):
        page = "<script src=photon.js?v=20260905ab-c60e3a88fe?v=20260905ab-c60e3a88fe></script>"
        self.assertEqual(web.stamp_html(page, V), f"<script src=photon.js?v={V}></script>")

    def test_stamping_is_idempotent(self):
        for page in ("<script src=photon.js></script>", "a __PHOTON_ASSET_V__ b photon.wasm?v=20260905z",
                     '<link href="x.css?v=20260904c">'):
            once = web.stamp_html(page, V)
            self.assertEqual(web.stamp_html(once, V), once)

    def test_placeholder_and_older_tokens(self):
        page = "a=__PHOTON_ASSET_V__ photon.wasm?v=20260905z photon.data?v=20260905ab-c60e3a88fe"
        self.assertEqual(web.stamp_html(page, V), f"a={V} photon.wasm?v={V} photon.data?v={V}")

    def test_stamp_cache_token_twice_keeps_one_token(self):
        with tempfile.TemporaryDirectory() as d:
            tree = Path(d)
            (tree / "photon.wasm").write_bytes(b"\0asm")
            (tree / "photon.html").write_bytes(b"<script src=photon.js></script>\r\n")
            first = web.stamp_cache_token(tree)
            web.stamp_cache_token(tree)
            html = (tree / "photon.html").read_bytes().decode()
            self.assertEqual(html, f"<script src=photon.js?v={first}></script>\r\n")


if __name__ == "__main__":
    unittest.main()
