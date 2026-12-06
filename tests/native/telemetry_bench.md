# Live telemetry benchmark

This opt-in executable measures the production C++ live telemetry decoder,
per-signal grouping, and `ClientArena::ingestTelemetry`. It does not open a
window, connect to a server, render plots, or change the production pipeline.

Build from the repository root, using an existing desktop Release tree:

```powershell
cmake --preset desktop-release -S photon-next
cmake --build out/build/desktop-release --target photon-telemetry-bench
./out/build/desktop-release/tests/photon-telemetry-bench.exe
```

On Linux/macOS omit `.exe`. If the build tree does not exist, first run the
normal setup/build (`photon build client --config Release`). The target is
excluded from the default build and is not registered as a timed CTest check.

```powershell
# Validate the benchmark fixtures without collecting timing results.
./out/build/desktop-release/tests/photon-telemetry-bench.exe --verify-only

# Repeatable CSV baseline, or focus on one workload.
./out/build/desktop-release/tests/photon-telemetry-bench.exe --iterations 200 --repeats 5 --csv
./out/build/desktop-release/tests/photon-telemetry-bench.exe --case dense --iterations 500 --repeats 7
```

## Workloads

| Case | Active signals | Catalog signals | Samples per signal per message |
| --- | ---: | ---: | ---: |
| single | 1 | 1 | 1 |
| dashboard | 16 | 128 | 8 |
| dense | 128 | 128 | 8 |
| sparse | 8 | 4096 | 8 |
| burst | 16 | 128 | 256 |

These are deterministic synthetic workloads, not measurements of a recorded
drive. Signals are interleaved in the input. Each signal's timestamps advance
within and between messages. The burst case has 4096 records, the server's
current message limit. The sparse case spreads eight active signals across a
4096-signal catalog, useful when comparing indexed and hash-based grouping.

## Measurements

- `decode`: encoded LiveSamples message to the production decoded vector.
- `group`: decoded vector to production per-signal telemetry blocks.
- `ingest_warm`: prepared blocks into the real UI rings.
- `pipeline_warm`: decode, group, and ingest together.

Inputs and expected blocks are prepared outside measurement. Before every
ingestion trial, real UI rings are filled to their production capacity with
older data, and all vector capacity is reserved. Thus ingestion measures the
steady overwrite path rather than first-time ring creation/growth. Startup
allocation cost is intentionally excluded. Dense-case ring storage is about
205 MB, so allow sufficient free memory when running this benchmark.

Every measured ingestion pass is checked afterward: write counts, latest
readings, and all newly retained timestamps/values must match the input.
This prevents a duplicate-timestamp skip from looking like a speed improvement.
Grouping outputs are checked before timing. Malformed inputs and timestamp
collision semantics remain correctness-test concerns, not timing workloads.

Timing uses `steady_clock`. `median_us_per_batch` is the median of the mean
time per message across repeated trials; min/max are the smallest/largest
trial means, not per-message latency percentiles. `ns_per_sample` divides that
median by records per message. Processing and temporary destruction are timed;
fixture preparation, ring warmup, and result validation are excluded. A consumed
checksum keeps outputs observable.

Allocation counts come from a separate pass, so counter updates are excluded
from timing. `new_calls_per_batch` and `new_bytes_per_batch` count successful
C++ `new`/`new[]` requests (including aligned allocations) on the calling thread
inside the measured stage. They do not measure C `malloc`, allocator overhead,
peak/live memory, GPU memory, or process RSS. The executable's allocation
replacement does not affect the UI or other test executables. CSV also reports
the active signals' allocated timestamp/value ring capacity separately.

## Comparing a change

Save a Release CSV before and after the change, with the same compiler, flags,
machine, workload, iterations, and repetitions. Close other heavy workloads.
Compare allocation counts first, then repeated timing results. Use min/max to
spot unstable runs; do not enforce absolute timing thresholds in CI.

The current fixture calls the production `liveBlocks` and ingestion API. If a
reusable batch builder replaces that API, construct it once outside each trial's
measurement and invoke it for every message. Keep the same input and output
checks. Do not substitute a simplified ring or recreate the reusable builder
on every message, as either would measure a different architecture.

For the server's ring, subscription decoder, encoding, and fan-out baseline,
see [the server benchmarks](../go/server/live_bench.md).
