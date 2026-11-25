#pragma once

#include <algorithm>
#include <chrono>
#include <cmath>
#include <cstdint>
#include <cstdio>
#include <cstring>
#include <ctime>
#include <string>
#include <string_view>

namespace photon::ui {

inline bool unixMsLooksLikeWall(std::uint64_t ms) {
    return ms > 100000000000ull;
}

inline std::uint64_t unixWallMs() {
    const auto ms =
        std::chrono::duration_cast<std::chrono::milliseconds>(std::chrono::system_clock::now().time_since_epoch())
            .count();
    return ms > 0 ? static_cast<std::uint64_t>(ms) : 0;
}

// Live chrome: leftover catalog/replay cursors must not freeze the titlebar.
// If the playhead is missing or more than 2s behind wall, show now.
inline std::uint64_t liveTitlebarClockMs(std::uint64_t cursorMs) {
    const std::uint64_t wall = unixWallMs();
    if (cursorMs == 0 || !unixMsLooksLikeWall(cursorMs)) {
        return wall;
    }
    if (wall > cursorMs && wall - cursorMs > 2000ull) {
        return wall;
    }
    return cursorMs;
}

inline bool localTmFromUnixMs(std::uint64_t ms, std::tm& out) {
    const auto sec = static_cast<std::time_t>(ms / 1000);
    std::tm tm{};
#if defined(_WIN32)
    if (localtime_s(&tm, &sec) != 0) {
        return false;
    }
#else
    if (localtime_r(&sec, &tm) == nullptr) {
        return false;
    }
#endif
    out = tm;
    return true;
}

inline bool isReplayLogDate(std::string_view ymd) {
    return !ymd.empty();
}

inline std::string localYmdFromUnixMs(std::uint64_t ms) {
    std::tm tm{};
    if (!localTmFromUnixMs(ms, tm)) {
        return {};
    }
    char buf[16];
    std::snprintf(buf, sizeof(buf), "%04d-%02d-%02d", tm.tm_year + 1900, tm.tm_mon + 1, tm.tm_mday);
    return buf;
}

inline bool localDayRangeMs(const std::string& ymd, std::uint64_t& startMs, std::uint64_t& endMs) {
    int y = 0;
    int m = 0;
    int d = 0;
    if (std::sscanf(ymd.c_str(), "%d-%d-%d", &y, &m, &d) != 3 || y < 1970 || m < 1 || m > 12 || d < 1 ||
        d > 31) {
        return false;
    }
    std::tm tm{};
    tm.tm_year = y - 1900;
    tm.tm_mon = m - 1;
    tm.tm_mday = d;
    tm.tm_hour = 0;
    tm.tm_min = 0;
    tm.tm_sec = 0;
    const auto t0 = std::mktime(&tm);
    if (t0 == static_cast<std::time_t>(-1)) {
        return false;
    }
    tm.tm_mday += 1;
    const auto t1 = std::mktime(&tm);
    if (t1 == static_cast<std::time_t>(-1) || t1 <= t0) {
        return false;
    }
    startMs = static_cast<std::uint64_t>(t0) * 1000ull;
    endMs = static_cast<std::uint64_t>(t1) * 1000ull;
    return true;
}

inline bool sessionOverlapsLocalYmd(std::uint64_t minMs, std::uint64_t maxMs, const std::string& ymd) {
    if (ymd.empty() || maxMs < minMs) {
        return false;
    }
    std::uint64_t day0 = 0;
    std::uint64_t day1 = 0;
    if (!localDayRangeMs(ymd, day0, day1)) {
        return localYmdFromUnixMs(minMs) == ymd || localYmdFromUnixMs(maxMs) == ymd;
    }
    return maxMs > day0 && minMs < day1;
}

inline int displayHour12(int hour) {
    const int h = hour % 12;
    return h == 0 ? 12 : h;
}

enum class ClockParts : std::uint8_t {
    Time = 0,
    TimeMs = 1,
    DateTime = 2,
};

// Local wall clock when `ms` looks like unix milliseconds; otherwise elapsed
// session time. Browser/WASM uses the viewer's timezone.
inline int formatLocalClock(std::uint64_t ms, char* buf, std::size_t n,
                            ClockParts parts = ClockParts::Time) {
    if (buf == nullptr || n == 0) {
        return 0;
    }
    if (ms == 0) {
        return std::snprintf(buf, n, "--:--:--");
    }
    if (!unixMsLooksLikeWall(ms)) {
        const auto sec = ms / 1000;
        const auto msec = static_cast<unsigned>(ms % 1000);
        const auto s = static_cast<unsigned>(sec % 60);
        const auto m = static_cast<unsigned>((sec / 60) % 60);
        const auto h = static_cast<unsigned>(sec / 3600);
        if (parts == ClockParts::TimeMs) {
            return std::snprintf(buf, n, "%u:%02u:%02u.%03u", h, m, s, msec);
        }
        return std::snprintf(buf, n, "%u:%02u:%02u", h, m, s);
    }
    std::tm tm{};
    if (!localTmFromUnixMs(ms, tm)) {
        return std::snprintf(buf, n, "--:--:--");
    }
    const int hour = displayHour12(tm.tm_hour);
    const char* ampm = tm.tm_hour < 12 ? "AM" : "PM";
    const auto msec = static_cast<unsigned>(ms % 1000);
    static constexpr const char* kMonths[] = {"Jan", "Feb", "Mar", "Apr", "May", "Jun",
                                              "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"};
    const int month = tm.tm_mon >= 0 && tm.tm_mon < 12 ? tm.tm_mon : 0;
    if (parts == ClockParts::DateTime) {
        return std::snprintf(buf, n, "%s %d, %d:%02d:%02d %s", kMonths[month], tm.tm_mday, hour,
                             tm.tm_min, tm.tm_sec, ampm);
    }
    if (parts == ClockParts::TimeMs) {
        return std::snprintf(buf, n, "%d:%02d:%02d.%03u %s", hour, tm.tm_min, tm.tm_sec, msec, ampm);
    }
    return std::snprintf(buf, n, "%d:%02d:%02d %s", hour, tm.tm_min, tm.tm_sec, ampm);
}

// ImPlot callback for value axes: plain numbers, never scientific notation. Large
// values get thousands separators (2,500,000); smaller ones as many decimals as
// their size needs, without trailing zeros (96.2, 0.125).
inline int formatPlotValue(double v, char* buf, int size, void*) {
    if (size <= 0) return 0;
    if (!std::isfinite(v)) return std::snprintf(buf, size, "%s", "");
    const double a = std::fabs(v);
    if (a < 1e-12) return std::snprintf(buf, size, "0");
    if (a >= 10000.0) {
        // Whole number with thousands separators.
        char digits[64];
        const int n = std::snprintf(digits, sizeof(digits), "%.0f", a);
        if (n <= 0 || n >= static_cast<int>(sizeof(digits))) return 0;
        char out[96];
        int o = 0;
        if (v < 0.0) out[o++] = '-';
        for (int i = 0; i < n; ++i) {
            if (i > 0 && (n - i) % 3 == 0) out[o++] = ',';
            out[o++] = digits[i];
        }
        out[o] = '\0';
        return std::snprintf(buf, size, "%s", out);
    }
    int decimals = 0;
    if (a < 0.001) {
        decimals = 6;
    } else if (a < 0.01) {
        decimals = 5;
    } else if (a < 1.0) {
        decimals = 3;
    } else if (a < 10.0) {
        decimals = 2;
    } else if (a < 100.0) {
        decimals = 1;
    }
    char tmp[64];
    int n = std::snprintf(tmp, sizeof(tmp), "%.*f", decimals, v);
    if (n <= 0 || n >= static_cast<int>(sizeof(tmp))) return 0;
    if (decimals > 0) {
        while (n > 0 && tmp[n - 1] == '0') tmp[--n] = '\0';
        if (n > 0 && tmp[n - 1] == '.') tmp[--n] = '\0';
    }
    if (std::strcmp(tmp, "-0") == 0) return std::snprintf(buf, size, "0");
    return std::snprintf(buf, size, "%s", tmp);
}

// A value axis in a larger SI unit: an axis whose values reach the thousands in
// m, W, V, ... shows km, kW, kV (then M, G) instead, its ticks divided by div.
// Units that take no prefix here (rpm, mph, °C, %, g as in g-force) stay as they are.
struct UnitScale {
    double div = 1.0;
    std::string unit;
};

inline UnitScale chooseUnitScale(const std::string& unit, double lo, double hi) {
    static constexpr const char* kPrefixable[] = {"m", "W", "V", "A", "Wh", "Ah", "J", "Hz", "Pa", "N", "VA"};
    UnitScale s{1.0, unit};
    bool prefixable = false;
    for (const char* u : kPrefixable) {
        if (unit == u) {
            prefixable = true;
            break;
        }
    }
    if (!prefixable || !std::isfinite(lo) || !std::isfinite(hi)) {
        return s;
    }
    const double a = std::max(std::fabs(lo), std::fabs(hi));
    if (a >= 1e9) {
        s = {1e9, "G" + unit};
    } else if (a >= 1e6) {
        s = {1e6, "M" + unit};
    } else if (a >= 1e3) {
        s = {1e3, "k" + unit};
    }
    return s;
}

// formatPlotValue for an axis in a scaled unit: data points to the divisor.
inline int formatPlotValueScaled(double v, char* buf, int size, void* data) {
    const double div = data != nullptr ? *static_cast<const double*>(data) : 1.0;
    return formatPlotValue(div != 0.0 ? v / div : v, buf, size, nullptr);
}

// ImPlot callback: show meaningful clock ticks rather than rounded epoch values.
inline int formatPlotClock(double ms, char* buf, int size, void*) {
    if (size <= 0 || !std::isfinite(ms) || ms < 0.0) return 0;
    const auto stamp = static_cast<std::uint64_t>(std::llround(ms));
    unsigned hour = static_cast<unsigned>(stamp / 3600000);
    unsigned minute = static_cast<unsigned>((stamp / 60000) % 60);
    unsigned second = static_cast<unsigned>((stamp / 1000) % 60);
    const unsigned fraction = static_cast<unsigned>(stamp % 1000);
    if (unixMsLooksLikeWall(stamp)) {
        // Wall clock: 12-hour with AM/PM, as the titlebar and the LOGS drawer show it.
        std::tm tm{};
        if (!localTmFromUnixMs(stamp, tm)) return 0;
        const int h12 = tm.tm_hour % 12 == 0 ? 12 : tm.tm_hour % 12;
        const char* ampm = tm.tm_hour < 12 ? "AM" : "PM";
        if (fraction != 0) {
            return std::snprintf(buf, size, "%d:%02d:%02d.%03u %s", h12, tm.tm_min, tm.tm_sec, fraction, ampm);
        }
        return std::snprintf(buf, size, "%d:%02d:%02d %s", h12, tm.tm_min, tm.tm_sec, ampm);
    }
    if (fraction != 0) {
        return std::snprintf(buf, size, "%02u:%02u:%02u.%03u", hour, minute, second, fraction);
    }
    return std::snprintf(buf, size, "%02u:%02u:%02u", hour, minute, second);
}

struct TimelinePartRange {
    int lo = 0;
    int hi = 0;
};

inline TimelinePartRange timelineHourRange(std::uint64_t minMs, std::uint64_t maxMs) {
    TimelinePartRange r{0, 23};
    if (minMs == 0 || maxMs < minMs) {
        return r;
    }
    std::tm a{};
    std::tm b{};
    if (!localTmFromUnixMs(minMs, a) || !localTmFromUnixMs(maxMs, b)) {
        return r;
    }
    if (localYmdFromUnixMs(minMs) != localYmdFromUnixMs(maxMs)) {
        return r;
    }
    r.lo = a.tm_hour;
    r.hi = b.tm_hour;
    return r;
}

inline TimelinePartRange timelineMinuteRange(std::uint64_t minMs, std::uint64_t maxMs, int hour) {
    TimelinePartRange r{0, 59};
    if (minMs == 0 || maxMs < minMs) {
        return r;
    }
    std::tm a{};
    std::tm b{};
    if (!localTmFromUnixMs(minMs, a) || !localTmFromUnixMs(maxMs, b)) {
        return r;
    }
    if (localYmdFromUnixMs(minMs) != localYmdFromUnixMs(maxMs)) {
        return r;
    }
    if (hour < a.tm_hour || hour > b.tm_hour) {
        r.lo = 0;
        r.hi = 0;
        return r;
    }
    if (hour == a.tm_hour) {
        r.lo = a.tm_min;
    }
    if (hour == b.tm_hour) {
        r.hi = b.tm_min;
    }
    if (r.lo > r.hi) {
        r.hi = r.lo;
    }
    return r;
}

inline TimelinePartRange timelineSecondRange(std::uint64_t minMs, std::uint64_t maxMs, int hour, int minute) {
    TimelinePartRange r{0, 59};
    if (minMs == 0 || maxMs < minMs) {
        return r;
    }
    std::tm a{};
    std::tm b{};
    if (!localTmFromUnixMs(minMs, a) || !localTmFromUnixMs(maxMs, b)) {
        return r;
    }
    if (localYmdFromUnixMs(minMs) != localYmdFromUnixMs(maxMs)) {
        return r;
    }
    if (hour < a.tm_hour || hour > b.tm_hour) {
        r.lo = 0;
        r.hi = 0;
        return r;
    }
    if (hour == a.tm_hour && minute < a.tm_min) {
        r.lo = 0;
        r.hi = 0;
        return r;
    }
    if (hour == b.tm_hour && minute > b.tm_min) {
        r.lo = 0;
        r.hi = 0;
        return r;
    }
    if (hour == a.tm_hour && minute == a.tm_min) {
        r.lo = a.tm_sec;
    }
    if (hour == b.tm_hour && minute == b.tm_min) {
        r.hi = b.tm_sec;
    }
    if (r.lo > r.hi) {
        r.hi = r.lo;
    }
    return r;
}

inline int formatLocalClock(double ms, char* buf, std::size_t n, ClockParts parts = ClockParts::Time) {
    if (buf == nullptr || n == 0) {
        return 0;
    }
    if (!(ms >= 0.0)) {
        return std::snprintf(buf, n, "--:--:--");
    }
    return formatLocalClock(static_cast<std::uint64_t>(ms), buf, n, parts);
}

}  // namespace photon::ui
