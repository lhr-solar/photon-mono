#pragma once

#include <cstdint>
#include <vector>

namespace photon::ui {

// Samples of one client signal, independent of the network protocol. Each
// timestamp (Unix milliseconds) pairs with the value at the same index; values
// are already scaled into the signal's unit.
struct TelemetryBlock {
    std::uint32_t signalId = 0;
    std::vector<double> timestamps;
    std::vector<double> values;
};

}  // namespace photon::ui
