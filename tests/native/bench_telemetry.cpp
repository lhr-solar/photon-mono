// Opt-in benchmarks of the production live telemetry path; see telemetry_bench.md.
#include "photon/protocol_v2.hpp"
#include "photon_ui/arena.hpp"
#include "photon_ui/live_v2.hpp"

#include <algorithm>
#include <array>
#include <charconv>
#include <chrono>
#include <cmath>
#include <cstddef>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <exception>
#include <memory>
#include <new>
#include <stdexcept>
#include <string_view>
#include <utility>
#include <vector>

#ifdef _WIN32
#include <malloc.h>
#endif

// These replacements affect this executable only. Count requested C++ allocation
// bytes, not live heap usage, allocator overhead, malloc calls, or process RSS.
namespace allocations {
thread_local bool enabled = false;
thread_local std::uint64_t calls = 0;
thread_local std::uint64_t bytes = 0;

void note(std::size_t size) noexcept {
    if (enabled) {
        ++calls;
        bytes += size;
    }
}

void* allocate(std::size_t size) {
    void* p = std::malloc(size == 0 ? 1 : size);
    if (p == nullptr) {
        throw std::bad_alloc();
    }
    note(size);
    return p;
}

void* allocateAligned(std::size_t size, std::size_t alignment) {
    void* p = nullptr;
#ifdef _WIN32
    p = _aligned_malloc(size == 0 ? 1 : size, alignment);
#else
    if (posix_memalign(&p, alignment, size == 0 ? 1 : size) != 0) {
        p = nullptr;
    }
#endif
    if (p == nullptr) {
        throw std::bad_alloc();
    }
    note(size);
    return p;
}

void freeAligned(void* p) noexcept {
#ifdef _WIN32
    _aligned_free(p);
#else
    std::free(p);
#endif
}
}  // namespace allocations

void* operator new(std::size_t size) {
    return allocations::allocate(size);
}
void* operator new[](std::size_t size) {
    return allocations::allocate(size);
}
void operator delete(void* p) noexcept {
    std::free(p);
}
void operator delete[](void* p) noexcept {
    std::free(p);
}
void operator delete(void* p, std::size_t) noexcept {
    std::free(p);
}
void operator delete[](void* p, std::size_t) noexcept {
    std::free(p);
}
void* operator new(std::size_t size, std::align_val_t alignment) {
    return allocations::allocateAligned(size, static_cast<std::size_t>(alignment));
}
void* operator new[](std::size_t size, std::align_val_t alignment) {
    return allocations::allocateAligned(size, static_cast<std::size_t>(alignment));
}
void operator delete(void* p, std::align_val_t) noexcept {
    allocations::freeAligned(p);
}
void operator delete[](void* p, std::align_val_t) noexcept {
    allocations::freeAligned(p);
}
void operator delete(void* p, std::size_t, std::align_val_t) noexcept {
    allocations::freeAligned(p);
}
void operator delete[](void* p, std::size_t, std::align_val_t) noexcept {
    allocations::freeAligned(p);
}

namespace {
namespace proto2 = photon::proto2;
using photon::ui::ClientArena;
using photon::ui::liveBlocks;
using photon::ui::TelemetryBlock;
using Clock = std::chrono::steady_clock;

constexpr std::int64_t kBaseNS = 1'800'000'000'000'000'000;
volatile double checksum = 0.0;

struct Workload {
    const char* name;
    std::uint32_t signals;
    std::uint32_t catalogSignals;
    std::uint32_t samplesPerSignal;
};

constexpr std::
    array
        kWorkloads =
            {
                Workload{"single", 1, 1, 1},     Workload{"dashboard", 16, 128, 8},
                Workload{"dense", 128, 128, 8},  Workload{"sparse", 8, 4096, 8},
                Workload{"burst", 16, 128, 256},  // 4096 records: the server's current message cap
};

enum class Stage { Decode, Group, Ingest, Pipeline };
constexpr std::array kStages = {Stage::Decode, Stage::Group, Stage::Ingest, Stage::Pipeline};

const char* stageName(Stage stage) {
    switch (stage) {
        case Stage::Decode:
            return "decode";
        case Stage::Group:
            return "group";
        case Stage::Ingest:
            return "ingest_warm";
        case Stage::Pipeline:
            return "pipeline_warm";
    }
    return "unknown";
}

void require(bool condition, const char* message) {
    if (!condition) {
        throw std::runtime_error(message);
    }
}

std::uint32_t signalIndex(const Workload& w, std::uint32_t signal) {
    return signal * (w.catalogSignals / w.signals);
}

double sampleValue(std::uint32_t signal, std::uint32_t sample, std::size_t batch) {
    return static_cast<double>(signal) + static_cast<double>(sample) * 0.125 +
           static_cast<double>(batch % 17) * 0.01;
}

struct Fixture {
    Workload workload;
    std::vector<proto2::LiveSamples> messages;
    std::vector<std::vector<std::uint8_t>> frames;
    std::vector<std::vector<TelemetryBlock>> blocks;

    Fixture(Workload w, std::size_t iterations) : workload(w) {
        messages.reserve(iterations);
        frames.reserve(iterations);
        blocks.reserve(iterations);
        for (std::size_t batch = 0; batch < iterations; ++batch) {
            proto2::LiveSamples message;
            message.baseNs = kBaseNS + static_cast<std::int64_t>(batch * w.samplesPerSignal) * 1'000'000;
            message.records.reserve(w.signals * w.samplesPerSignal);
            // Interleave signals, as frames containing multiple signals do.
            // Every sample of one signal has a distinct increasing timestamp.
            for (std::uint32_t sample = 0; sample < w.samplesPerSignal; ++sample) {
                for (std::uint32_t signal = 0; signal < w.signals; ++signal) {
                    message.records.push_back(
                        {sample * 1000, signalIndex(w, signal), sampleValue(signal, sample, batch)});
                }
            }
            frames.push_back(proto2::encodeLiveSamples(message));
            blocks.push_back(liveBlocks(message, w.catalogSignals));
            messages.push_back(std::move(message));
        }
    }
};

void checkBlocks(const Fixture& fixture, std::size_t batch, const std::vector<TelemetryBlock>& blocks) {
    const auto& w = fixture.workload;
    require(blocks.size() == w.signals, "grouping lost a signal");
    const double baseMs = static_cast<double>(fixture.messages[batch].baseNs) / 1e6;
    for (std::uint32_t signal = 0; signal < w.signals; ++signal) {
        const auto& block = blocks[signal];
        require(block.signalId == signalIndex(w, signal) + 1, "wrong destination signal");
        require(block.timestamps.size() == w.samplesPerSignal && block.values.size() == w.samplesPerSignal,
                "grouping lost a sample");
        for (std::uint32_t sample = 0; sample < w.samplesPerSignal; ++sample) {
            require(std::abs(block.timestamps[sample] - (baseMs + sample)) < 0.001, "wrong sample time");
            require(block.values[sample] == sampleValue(signal, sample, batch), "wrong sample value");
        }
    }
}

std::unique_ptr<ClientArena> warmArena(const Fixture& fixture) {
    auto arena = std::make_unique<ClientArena>();
    // Let the real ingest method create the signals and its tile seam entries.
    arena->ingestTelemetry(fixture.blocks.front());
    const double baseMs = static_cast<double>(kBaseNS) / 1e6;
    for (std::uint32_t signal = 0; signal < fixture.workload.signals; ++signal) {
        auto* ring = arena->ring(signalIndex(fixture.workload, signal) + 1);
        require(ring != nullptr && ring->cap > 0, "missing UI ring");
        ring->resetSeries();
        ring->t.reserve(ring->cap);
        ring->v.reserve(ring->cap);
        // Fill the actual production-sized ring outside measurement. Timed
        // ingestion must overwrite history, not benchmark vector growth or skips.
        for (std::size_t i = 0; i < ring->cap; ++i) {
            ring->push(baseMs - static_cast<double>(ring->cap - i), 0.0);
        }
    }
    return arena;
}

std::uint64_t checkArena(const Fixture& fixture, const ClientArena& arena) {
    const auto& w = fixture.workload;
    const auto batches = fixture.messages.size();
    const double lastMs = static_cast<double>(fixture.messages.back().baseNs) / 1e6 + w.samplesPerSignal - 1;
    std::uint64_t capacityBytes = 0;
    for (std::uint32_t signal = 0; signal < w.signals; ++signal) {
        const auto* ring = arena.ring(signalIndex(w, signal) + 1);
        require(ring != nullptr && ring->count == ring->cap, "history ring was not retained");
        require(ring->write == ring->cap + batches * w.samplesPerSignal, "ingestion skipped readings");
        require(std::abs(ring->lastTs() - lastMs) < 0.001, "ring did not advance");
        require(ring->latest == sampleValue(signal, w.samplesPerSignal - 1, batches - 1),
                "wrong latest value");
        // Check every newly retained reading, not just the last one. A fast
        // benchmark that skipped most input must fail its correctness check.
        const std::size_t retained = std::min(ring->cap, batches * w.samplesPerSignal);
        for (std::size_t i = 0; i < retained; ++i) {
            const std::size_t ordinal = batches * w.samplesPerSignal - retained + i;
            const auto slot = ring->index(ring->count - retained + i);
            const double expectedMs = static_cast<double>(kBaseNS) / 1e6 + static_cast<double>(ordinal);
            require(std::abs(ring->t[slot] - expectedMs) < 0.001, "history sample time differs");
            require(
                ring->v[slot] == sampleValue(signal, static_cast<std::uint32_t>(ordinal % w.samplesPerSignal),
                                             ordinal / w.samplesPerSignal),
                "history sample value differs");
        }
        capacityBytes += (ring->t.capacity() + ring->v.capacity()) * sizeof(double);
    }
    return capacityBytes;
}

struct Trial {
    double usPerBatch = 0.0;
    std::uint64_t calls = 0;
    std::uint64_t bytes = 0;
    std::uint64_t ringBytes = 0;
};

Trial runTrial(const Fixture& fixture, Stage stage, bool countAllocations) {
    auto arena = stage == Stage::Ingest || stage == Stage::Pipeline ? warmArena(fixture) : nullptr;
    allocations::calls = allocations::bytes = 0;
    allocations::enabled = countAllocations;
    double consumed = 0.0;
    const auto start = Clock::now();
    try {
        for (std::size_t i = 0; i < fixture.messages.size(); ++i) {
            switch (stage) {
                case Stage::Decode: {
                    const auto decoded = proto2::decodeLiveSamples(fixture.frames[i]);
                    require(decoded.has_value(), "decoder rejected fixture");
                    consumed += decoded->records.back().value;
                    break;
                }
                case Stage::Group: {
                    const auto blocks = liveBlocks(fixture.messages[i], fixture.workload.catalogSignals);
                    require(!blocks.empty(), "grouping returned no blocks");
                    consumed += blocks.back().values.back();
                    break;
                }
                case Stage::Ingest:
                    arena->ingestTelemetry(fixture.blocks[i]);
                    break;
                case Stage::Pipeline: {
                    const auto decoded = proto2::decodeLiveSamples(fixture.frames[i]);
                    require(decoded.has_value(), "decoder rejected fixture");
                    const auto blocks = liveBlocks(*decoded, fixture.workload.catalogSignals);
                    arena->ingestTelemetry(blocks);
                    break;
                }
            }
        }
    } catch (...) {
        allocations::enabled = false;
        throw;
    }
    const auto elapsed = Clock::now() - start;
    allocations::enabled = false;
    Trial result;
    result.usPerBatch = std::chrono::duration<double, std::micro>(elapsed).count() / fixture.messages.size();
    result.calls = allocations::calls;
    result.bytes = allocations::bytes;
    if (arena) {
        result.ringBytes = checkArena(fixture, *arena);
        consumed += arena->latest(signalIndex(fixture.workload, 0) + 1);
    }
    checksum = checksum + consumed;
    return result;
}

std::size_t positiveNumber(std::string_view text) {
    std::size_t value = 0;
    const auto parsed = std::from_chars(text.data(), text.data() + text.size(), value);
    require(parsed.ec == std::errc{} && parsed.ptr == text.data() + text.size() && value > 0,
            "expected a positive integer");
    return value;
}

int run(int argc, char** argv) {
    std::size_t iterations = 200;
    std::size_t repeats = 5;
    bool csv = false;
    bool verifyOnly = false;
    std::string_view selected;
    for (int i = 1; i < argc; ++i) {
        const std::string_view arg = argv[i];
        if (arg == "--csv") {
            csv = true;
        } else if (arg == "--verify-only") {
            verifyOnly = true;
        } else if (arg == "--help") {
            std::puts(
                "photon-telemetry-bench [--iterations N] [--repeats N] [--case NAME] [--csv] "
                "[--verify-only]");
            return 0;
        } else {
            require(i + 1 < argc, "option needs a value");
            const std::string_view value = argv[++i];
            if (arg == "--iterations")
                iterations = positiveNumber(value);
            else if (arg == "--repeats")
                repeats = positiveNumber(value);
            else if (arg == "--case")
                selected = value;
            else
                throw std::runtime_error("unknown argument");
        }
    }
    require(iterations <= 2000 && repeats <= 100, "limit iterations to 2000 and repeats to 100");
    if (verifyOnly) iterations = 3;
    if (!verifyOnly) {
        if (csv) {
            std::puts(
                "case,stage,signals,catalog_signals,samples_per_signal,records,iterations,repeats,median_us_"
                "per_batch,min_us_per_batch,max_us_per_batch,ns_per_sample,new_calls_per_batch,new_bytes_per_"
                "batch,ring_capacity_bytes");
        } else {
#ifdef NDEBUG
            std::puts(
                "Live telemetry benchmark (Release); setup/checks excluded; C++ new allocations counted "
                "separately.");
#else
            std::puts("WARNING: Debug build. Use Release for performance comparisons.");
#endif
            std::printf("%zu batches/trial, %zu timed trials; warm production-sized UI rings.\n", iterations,
                        repeats);
            std::printf("%-12s %-16s %8s %12s %12s %12s %14s\n", "case", "stage", "records", "us/batch",
                        "ns/sample", "new/batch", "new bytes/batch");
        }
    }
    std::size_t matched = 0;
    for (const auto& workload : kWorkloads) {
        if (!selected.empty() && selected != workload.name) continue;
        ++matched;
        const Fixture fixture(workload, iterations);
        for (const auto i : {std::size_t{0}, iterations - 1}) {
            const auto decoded = proto2::decodeLiveSamples(fixture.frames[i]);
            require(decoded.has_value(), "invalid encoded fixture");
            checkBlocks(fixture, i, liveBlocks(*decoded, workload.catalogSignals));
        }
        for (const auto stage : kStages) {
            const Trial counted = runTrial(fixture, stage, true);  // also warms code/data
            if (verifyOnly) continue;
            std::vector<double> timings;
            timings.reserve(repeats);
            for (std::size_t repeat = 0; repeat < repeats; ++repeat) {
                timings.push_back(runTrial(fixture, stage, false).usPerBatch);
            }
            std::sort(timings.begin(), timings.end());
            const double median = (timings[(repeats - 1) / 2] + timings[repeats / 2]) / 2;
            const auto records = workload.signals * workload.samplesPerSignal;
            const double nsPerSample = median * 1000.0 / records;
            const double calls = static_cast<double>(counted.calls) / iterations;
            const double bytes = static_cast<double>(counted.bytes) / iterations;
            if (csv) {
                std::printf("%s,%s,%u,%u,%u,%u,%zu,%zu,%.6f,%.6f,%.6f,%.6f,%.6f,%.6f,%llu\n", workload.name,
                            stageName(stage), workload.signals, workload.catalogSignals,
                            workload.samplesPerSignal, records, iterations, repeats, median, timings.front(),
                            timings.back(), nsPerSample, calls, bytes,
                            static_cast<unsigned long long>(counted.ringBytes));
            } else {
                std::printf("%-12s %-16s %8u %12.3f %12.2f %12.2f %14.2f\n", workload.name, stageName(stage),
                            records, median, nsPerSample, calls, bytes);
            }
        }
    }
    require(matched != 0, "unknown case (single, dashboard, dense, sparse, burst)");
    if (verifyOnly)
        std::puts("PASS: all selected telemetry benchmark fixtures retained the expected readings.");
    std::fprintf(stderr, "checksum=%.6f\n", static_cast<double>(checksum));
    return 0;
}
}  // namespace

int main(int argc, char** argv) {
    try {
        return run(argc, argv);
    } catch (const std::exception& error) {
        std::fprintf(stderr, "telemetry benchmark failed: %s\n", error.what());
        return 1;
    }
}
