# web/

Emscripten shell and host scripts for the WASM UI. `shell.html` is the `--shell-file` for `photon-frontend`.
`scripts/serve.ps1`, `serve_nocache.py`. emsdk and the page build are in the repo's `photon` command (`scripts/photon/web.py`).

**Owns:** HTML shell, emsdk/build/serve glue.

**Must not:** C++ sources, server logic, or Python QA/data science (those live in `photon/ui`, `tools/qa`, `tools/data`).
