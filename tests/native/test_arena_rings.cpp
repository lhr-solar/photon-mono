// The UI's live rings: capacity changes keep the newest samples in order, and the
// rings share one sample budget (photon_ui/catalog.hpp). Its own executable: the
// arena pulls in ImGui, which photon-tests does not link.
#include "photon_ui/arena.hpp"
#include "photon_ui/catalog.hpp"
#include "photon_ui/telemetry.hpp"
#include "test_harness.hpp"

#include <cstddef>
#include <cstdint>
#include <cstdio>
#include <vector>

using photon::ui::ClientArena;
using photon::ui::SignalRing;
using photon::ui::TelemetryBlock;

namespace {

SignalRing ringOf(std::size_t cap, int samples) {
    SignalRing r;
    r.cap = cap;
    for (int i = 0; i < samples; ++i) {
        r.push(static_cast<double>(i), static_cast<double>(i) * 10.0);
    }
    return r;
}

// The ring's samples, oldest first.
std::vector<double> times(const SignalRing& r) {
    std::vector<double> out;
    for (std::size_t i = 0; i < r.count; ++i) {
        out.push_back(r.t[r.index(i)]);
    }
    return out;
}

bool timesRun(const SignalRing& r, double first, std::size_t n) {
    const auto ts = times(r);
    if (ts.size() != n) {
        return false;
    }
    for (std::size_t i = 0; i < n; ++i) {
        if (ts[i] != first + static_cast<double>(i)) {
            return false;
        }
    }
    return true;
}

// Shrinking a wrapped ring keeps its newest samples in order, and pushing goes on
// overwriting the oldest.
void testShrinkWrappedRing() {
    SignalRing r = ringOf(8, 13);  // holds 5..12, wrapped
    r.setCap(4);
    CHECK(r.cap == 4 && r.count == 4);
    CHECK(timesRun(r, 9, 4));
    CHECK(r.firstTs() == 9.0 && r.lastTs() == 12.0);
    r.push(13, 130);
    CHECK(timesRun(r, 10, 4));
    double v = 0.0;
    CHECK(r.interpolate(12.5, v) && near(v, 125.0));
}

// Growing a wrapped ring keeps every sample, and new ones are added, not overwritten.
void testGrowWrappedRing() {
    SignalRing r = ringOf(4, 6);  // holds 2..5, wrapped
    r.setCap(8);
    CHECK(r.cap == 8 && timesRun(r, 2, 4));
    for (int i = 6; i < 10; ++i) {
        r.push(i, i * 10.0);
    }
    CHECK(timesRun(r, 2, 8));
    r.push(10, 100);  // full again: the oldest goes
    CHECK(timesRun(r, 3, 8));
}

// A ring that has not wrapped changes capacity in place when its samples fit.
void testResizeUnwrappedRing() {
    SignalRing r = ringOf(8, 3);
    r.setCap(3);  // exactly full
    CHECK(r.cap == 3 && timesRun(r, 0, 3));
    r.push(3, 30);
    CHECK(timesRun(r, 1, 3));
}

// Push never reserves past the cap.
void testGrowthStopsAtCap() {
    SignalRing r = ringOf(1500, 1500);
    CHECK(r.t.capacity() <= 1500 && r.v.capacity() <= 1500);
}

TelemetryBlock blockOf(std::uint32_t id, double t0, int n) {
    TelemetryBlock b;
    b.signalId = id;
    for (int i = 0; i < n; ++i) {
        b.timestamps.push_back(t0 + i);
        b.values.push_back(static_cast<double>(i));
    }
    return b;
}

// Rings that hold data share the budget; a full ring is cut to its share, keeping
// its newest samples; empty rings keep the full cap until they get data.
void testRingsShareTheBudget() {
    ClientArena arena;
    const std::uint32_t first = 1000;
    std::vector<TelemetryBlock> blocks{blockOf(first, 1.0e12, 50000)};
    arena.ingestTelemetry(blocks);
    CHECK(arena.ring(first) != nullptr && arena.ring(first)->count == 50000);

    // Enough other signals that the share falls below 50000.
    const std::size_t active = photon::ui::kRingBudgetSamples / 30000 + 1;
    blocks.clear();
    for (std::uint32_t i = 1; i < active; ++i) {
        blocks.push_back(blockOf(first + i, 1.0e12, 1));
    }
    arena.ingestTelemetry(blocks);
    const std::size_t share = photon::ui::kRingBudgetSamples / active;
    const SignalRing* big = arena.ring(first);
    CHECK(big != nullptr && big->cap == share && big->count == share);
    CHECK(big != nullptr && big->lastTs() == 1.0e12 + 49999);
    CHECK(arena.ring(first + 1) != nullptr && arena.ring(first + 1)->cap == share);
}

// However many rings hold data, none drops below kRingMinCap.
void testShareHasAFloor() {
    ClientArena arena;
    std::vector<TelemetryBlock> blocks;
    const std::size_t many = photon::ui::kRingBudgetSamples / photon::ui::kRingMinCap * 2;
    for (std::uint32_t i = 0; i < many; ++i) {
        blocks.push_back(blockOf(5000 + i, 1.0e12, 1));
    }
    arena.ingestTelemetry(blocks);
    CHECK(arena.ring(5000) != nullptr && arena.ring(5000)->cap == photon::ui::kRingMinCap);
}

}  // namespace

int main() {
    testShrinkWrappedRing();
    testGrowWrappedRing();
    testResizeUnwrappedRing();
    testGrowthStopsAtCap();
    testRingsShareTheBudget();
    testShareHasAFloor();
    std::printf("arena rings: %d passed, %d failed\n", gPassed, gFailed);
    return gFailed == 0 ? 0 : 1;
}
