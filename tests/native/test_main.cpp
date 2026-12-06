#include "photon/canp.hpp"
#include "photon/ws_handshake.hpp"
#include "test_harness.hpp"

#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <span>
#include <string>
#include <vector>

void runTrackSimTests();
void runInterpTests();
void runMuxTests();
void runDbcTests();
void runLogSessionsTests();
void runPcanTests();
void runVsd1Tests();
void runVideoTests();
void runVideoIndexTests();
void runTsdbTests();
void runTsdbLiveTests();
void runTileCacheTests();
void runAnalysisRuntimeTests();
void runTilePersistTests();
void runAnalysisWorkbookTests();
void runAnalysisOverlayTests();
void runPlotAxisTests();
void runChartGridTests();
void runProtocolV2Tests();
void runControlV2Tests();
void runLiveV2Tests();
void runVideoV2Tests();

namespace {

void testCanpRoundTrip() {
    photon::canp::Batch batch{};
    batch.seq = 7;
    batch.timestamp = 0x0102030405060708ull;
    batch.count = 2;
    batch.packets[0].canId = 0x7FF;
    batch.packets[0].dlc = 8;
    for (int i = 0; i < 8; ++i) {
        batch.packets[0].data[i] = static_cast<std::uint8_t>(0x10 + i);
        batch.packets[0].dt[i] = static_cast<std::uint16_t>(100 + i);
    }
    batch.packets[1].canId = 0x7FE;
    batch.packets[1].dlc = 3;
    batch.packets[1].data[0] = 0xAA;
    batch.packets[1].data[1] = 0xBB;
    batch.packets[1].data[2] = 0xCC;

    const auto wire = photon::canp::encodeBatch(batch);
    CHECK(wire.size() == 20 + 2 * 29);
    CHECK(wire[0] == 'C');
    CHECK(wire[1] == 'A');
    CHECK(wire[2] == 'N');
    CHECK(wire[3] == '1');
    CHECK(wire[4] == 0);
    CHECK(wire[5] == 3);

    photon::canp::Batch decoded{};
    std::size_t consumed = 0;
    CHECK(photon::canp::parseBatch(wire, decoded, consumed) == photon::canp::ParseStatus::Ok);
    CHECK(consumed == wire.size());
    CHECK(decoded.seq == 7);
    CHECK(decoded.timestamp == 0x0102030405060708ull);
    CHECK(decoded.count == 2);
    CHECK(decoded.packets[0].canId == 0x7FF);
    CHECK(decoded.packets[0].dt[7] == 107);
    CHECK(decoded.packets[1].canId == 0x7FE);
    CHECK(decoded.packets[1].dlc == 3);
    CHECK(decoded.packets[1].data[2] == 0xCC);

    auto incomplete = photon::canp::parseBatch(std::span<const std::uint8_t>(wire.data(), 10), decoded, consumed);
    CHECK(incomplete == photon::canp::ParseStatus::Incomplete);

    std::vector<std::uint8_t> bad = wire;
    bad[0] = 'X';
    CHECK(photon::canp::parseBatch(bad, decoded, consumed) == photon::canp::ParseStatus::BadMagic);

    photon::canp::StreamParser parser;
    parser.feed(std::span<const std::uint8_t>(wire.data(), 15));
    CHECK(!parser.take().has_value());
    parser.feed(std::span<const std::uint8_t>(wire.data() + 15, wire.size() - 15));
    auto streamed = parser.take();
    CHECK(streamed.has_value());
    CHECK(streamed->seq == 7);
}

void testWsAcceptKey() {
    // RFC 6455 example key / accept pair.
    const std::string accept = photon::ws::acceptKey("dGhlIHNhbXBsZSBub25jZQ==");
    CHECK(accept == "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=");
}

}  // namespace

int main() {
    testCanpRoundTrip();
    testWsAcceptKey();
    runTrackSimTests();
    runInterpTests();
    runMuxTests();
    runDbcTests();
    runLogSessionsTests();
    runPcanTests();
    runVsd1Tests();
    runVideoTests();
    runVideoIndexTests();
    runTsdbTests();
    runTsdbLiveTests();
    runTileCacheTests();
    runAnalysisRuntimeTests();
    runTilePersistTests();
    runAnalysisWorkbookTests();
    runAnalysisOverlayTests();
    runPlotAxisTests();
    runChartGridTests();
    runProtocolV2Tests();
    runControlV2Tests();
    runLiveV2Tests();
    runVideoV2Tests();

    std::fprintf(stdout, "photon-tests: %d passed, %d failed\n", gPassed, gFailed);
    return gFailed == 0 ? 0 : 1;
}
