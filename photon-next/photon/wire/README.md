# photon/wire (`photon_wire`)

The client protocol ([docs/protocol-v2.md](../../docs/protocol-v2.md)): binary frames and JSON control
messages. Also CANP v3 (car batches) and H.264 video frame headers.

**May link:** `photon_base`.

**Must not:** I/O — no sockets, files, threads, or hardware. Encode/decode bytes and structs only.
