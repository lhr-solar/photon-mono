# Server live telemetry benchmarks

Run from the repository root with the overlay runner:

```powershell
python tests/go/run.py test -run '^TestLiveBenchmarkFixtures$' ./server
python tests/go/run.py test -run '^$' -bench '^BenchmarkLive' -benchmem -benchtime=500ms -count=5 -cpu=1 ./server
```

Bare `go test ./server` does not load tests stored under `tests/go`. Normal
`photon test go` includes the fixture correctness tests but does not run timing
benchmarks or enforce performance thresholds. No database, network service,
external recording, or GUI is required.

## Stages

| Benchmark | Measured operation |
| --- | --- |
| `LiveRingAppend` | CANP parsing, clock validation, ring writes, and notification; 1, 128, or 1300 frames into an already wrapped default-sized ring |
| `LiveRingRead` | Bounded ring scan and copies into a reused per-client frame buffer; dense, 1-in-64, and no-match subscriptions |
| `LiveDecode` | The real subscription decoder with a reused output slice; DBC lookup, extraction, and scaling |
| `LiveEncode` | Production LiveSamples message splitting and binary encoding |
| `LivePipeline` | CANP input to ring append/read, subscription decode, and encoded LiveSamples messages for one client |
| `LiveFanout` | Ring read, decode, and encode repeated for 1, 8, or 32 clients; per-client CPU/allocation scaling |

The fan-out benchmark runs deliveries serially to isolate that work. It does
not measure concurrent reader/writer lock contention or network throughput.
The pipeline excludes disk writes, InfluxDB, WebSocket framing/send queues,
flow control, adaptive thinning, and the UI. Those are separate stages and
should not be inferred from this benchmark's throughput.

## Workloads and correctness

The decode/encode/pipeline cases use deterministic synthetic DBCs, with eight
scaled byte-sized signals per CAN message. The subscription selects a subset
of messages/signals from the whole catalog, while input includes unsubscribed
traffic too.

| Case | Catalog signals | Subscribed signals | CAN frames per input | Selected samples per operation |
| --- | ---: | ---: | ---: | ---: |
| single | 8 | 1 | 1 | 1 |
| dashboard | 128 | 16 | 128 | 128 |
| dense | 128 | 128 | 128 | 1024 |
| sparse | 4096 | 8 | 4096 | 64 |
| burst | 128 | 16 | 4096 | 4096 |

These cover the same subscription/sample shapes as the native UI benchmark;
their timings are not direct equivalents, since the server starts with raw
CAN frames and the UI starts with decoded network messages.

`TestLiveBenchmarkFixtures` checks exact selected frames, advancing cursors,
sample identities/timestamps/scaled values, and the encoded message round trip
for two successive inputs. Expected values are derived independently from the
input bytes and the fixture's factor/offset. Each timing benchmark checks its
last output after the timed loop. Fewer samples must not appear as an apparent
performance improvement.

DBC generation/loading, fixture construction, buffer allocation, warmup, and
validation are outside `testing.B.Loop` timing. Reused frame/sample buffers are
preallocated; output encoding and ring notification allocations remain inside
the measurement. The ring append test uses the configured default live ring
size; pipeline/fan-out fixtures use smaller rings sized to retain their input.

## Reading and comparing results

One `op` is one workload batch, or one batch delivered to all clients in a
fan-out case. Standard Go output includes `ns/op`, `B/op`, and `allocs/op`.
Additional metrics report `frames/op`, `samples/op`, `ns/sample`, message
counts, and scan slots where applicable. Ring append also reports allocated
ring slot bytes separately from per-operation allocations.

Use the same Go version, machine, CPU setting, duration, workload, and repeat
count before and after a change. Keep the working-tree state with the result,
especially when measuring uncommitted code. Use repeated runs and compare the
distribution (for example with `benchstat` if installed); do not make absolute
wall-clock thresholds part of CI. Allocation counts are Go heap allocations,
not native C++ `new` counts or process RSS.

The repository also has `BenchmarkIngestBrainerd`, `BenchmarkIngestPath64KiB`,
DBC decoder/line-protocol benchmarks, and `BenchmarkTilePieces` for other parts
of the server. They can be selected with `-bench` using the same runner.

The [native UI benchmark](../../native/telemetry_bench.md) measures the receiving
side, including grouping and ingestion into UI history rings.
