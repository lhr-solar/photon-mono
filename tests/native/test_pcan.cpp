#include "photon/pcan.hpp"
#include "test_harness.hpp"

#include <optional>
#include <string>

void runPcanTests();

void runPcanTests() {
    CHECK(photon::pcan::channelHandle(0) == std::nullopt);
    CHECK(photon::pcan::channelHandle(9) == std::nullopt);
    CHECK(photon::pcan::channelHandle(1) == static_cast<photon::pcan::Handle>(0x51));
    CHECK(photon::pcan::channelHandle(8) == static_cast<photon::pcan::Handle>(0x58));
    CHECK(photon::pcan::baudCode(125000) ==
          static_cast<photon::pcan::Baudrate>(photon::pcan::BaudCode::Baud125K));
    CHECK(photon::pcan::baudCode(250000) ==
          static_cast<photon::pcan::Baudrate>(photon::pcan::BaudCode::Baud250K));
    CHECK(photon::pcan::baudCode(500000) ==
          static_cast<photon::pcan::Baudrate>(photon::pcan::BaudCode::Baud500K));
    CHECK(photon::pcan::baudCode(1000000) ==
          static_cast<photon::pcan::Baudrate>(photon::pcan::BaudCode::Baud1M));
    CHECK(photon::pcan::baudCode(250) ==
          static_cast<photon::pcan::Baudrate>(photon::pcan::BaudCode::Baud250K));
    CHECK(photon::pcan::baudCode(123456) == std::nullopt);

    photon::pcan::Timestamp ts{};
    ts.millis = 1000;
    ts.millisOverflow = 1;
    CHECK(photon::pcan::hardwareTimestampMs(ts) == (1000ull + (1ull << 32)));
    CHECK(photon::pcan::toUnixMs(ts, 1'700'000'000'000ull, 1000ull) ==
          1'700'000'000'000ull + (1ull << 32));

    std::string loadError;
    auto missing = photon::pcan::Library::load("PhotonPcanDllDefinitelyMissing.dll", loadError);
    CHECK(!missing.has_value());
    CHECK(loadError == photon::pcan::kUnavailableMessage);

    std::string defaultError;
    auto probe = photon::pcan::Library::load(photon::pcan::kDllName, defaultError);
    if (!probe) {
        CHECK(defaultError == photon::pcan::kUnavailableMessage);
    } else {
        CHECK(probe->available());
    }

    std::string openError;
    auto dev = photon::pcan::Device::open(photon::pcan::Config{}, openError);
    if (!dev) {
        CHECK(!openError.empty());
    } else {
        CHECK(dev->valid());
        dev->close();
        CHECK(!dev->valid());
    }
}
