#pragma once

#include <cstdint>

namespace photon::ui {

// Flags of a frame handed to the video decoder: a keyframe, and a frame that
// carries SPS/PPS (decoder configuration).
inline constexpr std::uint8_t kVideoFlagKeyframe = 1 << 0;
inline constexpr std::uint8_t kVideoFlagConfig = 1 << 1;

}  // namespace photon::ui
