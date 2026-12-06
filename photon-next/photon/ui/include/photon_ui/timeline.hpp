#pragma once

#include <cstdint>

namespace photon::ui {

// What the timeline is doing. mode in TimelineStatus holds one of these as a byte.
enum class TimelineMode : std::uint8_t {
    Unknown = 0,
    Pause = 1,
    Play = 2,
    Live = 3,
    Buffering = 4,
};

// The client's timeline: its mode, the cursor, and the span it can move over, in
// Unix ms. totalBatches is how many batches a replay holds, when known.
struct TimelineStatus {
    std::uint8_t mode = 0;
    std::uint64_t cursorMs = 0;
    std::uint64_t minTimeMs = 0;
    std::uint64_t maxTimeMs = 0;
    std::uint64_t totalBatches = 0;
};

}  // namespace photon::ui
