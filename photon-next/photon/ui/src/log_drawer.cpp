#include "photon_ui/log_drawer.hpp"

#include "photon_ui/arena.hpp"
#include "photon_ui/client.hpp"
#include "photon_ui/clock_format.hpp"
#include "photon_ui/scene3d.hpp"
#include "photon_ui/screen.hpp"
#include "photon_ui/signal_map.hpp"
#include "photon_ui/theme.hpp"

#include "imgui.h"

#ifdef __EMSCRIPTEN__
#include <emscripten.h>
#endif

#include <algorithm>
#include <cctype>
#include <chrono>
#include <cmath>
#include <cstdio>
#include <cstring>
#include <ctime>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

#ifdef __EMSCRIPTEN__
// Starts a download of url in the page (the server sends it as an attachment).
EM_JS(void, photon_open_url, (const char* url), {
    var href = UTF8ToString(url);
    var a = document.createElement("a");
    a.href = href;
    a.download = "";
    a.rel = "noopener";
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
});
#endif

namespace photon::ui {
namespace {

constexpr float kOpenW = 300.0f;
constexpr float kTabW = 28.0f;
constexpr std::size_t kLogLinesShown = 200;

bool parseYmd(const std::string& date, int* year, int* month, int* day) {
    if (date.size() < 10) {
        return false;
    }
    int y = 0;
    int m = 0;
    int d = 0;
    if (std::sscanf(date.c_str(), "%d-%d-%d", &y, &m, &d) != 3) {
        return false;
    }
    if (y < 1970 || m < 1 || m > 12 || d < 1 || d > 31) {
        return false;
    }
    if (year != nullptr) {
        *year = y;
    }
    if (month != nullptr) {
        *month = m;
    }
    if (day != nullptr) {
        *day = d;
    }
    return true;
}

int daysInMonth(int year, int month) {
    static constexpr int kDays[] = {0, 31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31};
    if (month == 2 && ((year % 4 == 0 && year % 100 != 0) || (year % 400 == 0))) {
        return 29;
    }
    if (month < 1 || month > 12) {
        return 30;
    }
    return kDays[month];
}

int firstWeekday(int year, int month) {
    std::tm tm{};
    tm.tm_year = year - 1900;
    tm.tm_mon = month - 1;
    tm.tm_mday = 1;
    tm.tm_hour = 12;
    std::mktime(&tm);
    return tm.tm_wday;
}

const char* monthName(int month) {
    static constexpr const char* kNames[] = {"",    "January", "February", "March",     "April",   "May",
                                             "June", "July",    "August",   "September", "October", "November",
                                             "December"};
    if (month < 1 || month > 12) {
        return "";
    }
    return kNames[month];
}

std::string formatDuration(double seconds) {
    if (seconds >= 3600.0) {
        const int h = static_cast<int>(seconds / 3600.0);
        const int m = static_cast<int>((seconds - static_cast<double>(h) * 3600.0) / 60.0);
        char buf[32];
        std::snprintf(buf, sizeof(buf), "%dh %02dm", h, m);
        return buf;
    }
    if (seconds >= 60.0) {
        const int m = static_cast<int>(seconds / 60.0);
        const int s = static_cast<int>(seconds - static_cast<double>(m) * 60.0);
        char buf[32];
        std::snprintf(buf, sizeof(buf), "%dm %02ds", m, s);
        return buf;
    }
    char buf[24];
    std::snprintf(buf, sizeof(buf), "%.0fs", seconds);
    return buf;
}

void formatClock(std::uint64_t ms, char* buf, std::size_t n) {
    formatLocalClock(ms, buf, n, ClockParts::TimeMs);
}

int displayHour(int hour) {
    const int h = hour % 12;
    return h == 0 ? 12 : h;
}

std::uint64_t setTimelinePart(std::uint64_t ms, int level, int value) {
    const auto sec = static_cast<std::time_t>(ms / 1000);
    std::tm tm{};
#if defined(_WIN32)
    localtime_s(&tm, &sec);
#else
    localtime_r(&sec, &tm);
#endif
    if (level == 0) {
        tm.tm_hour = value;
    } else if (level == 1) {
        tm.tm_min = value;
    } else {
        tm.tm_sec = value;
    }
    tm.tm_isdst = -1;
    const auto out = std::mktime(&tm);
    if (out < 0) {
        return ms;
    }
    return static_cast<std::uint64_t>(out) * 1000ull + (ms % 1000);
}

std::uint64_t wallNowMs() {
    return static_cast<std::uint64_t>(std::chrono::duration_cast<std::chrono::milliseconds>(
                                          std::chrono::system_clock::now().time_since_epoch())
                                          .count());
}

// A run's span in Unix ms. A live run (or one with no end yet) ends now.
std::uint64_t runStartMs(const ctrl2::Run& run) {
    return run.startMs > 0 ? static_cast<std::uint64_t>(run.startMs) : 0;
}

std::uint64_t runEndMs(const ctrl2::Run& run) {
    if (run.live || run.endMs <= 0 || run.endMs < run.startMs) {
        return wallNowMs();
    }
    return static_cast<std::uint64_t>(run.endMs);
}

bool runOnDate(const ctrl2::Run& run, const std::string& ymd) {
    const auto start = runStartMs(run);
    return start != 0 && unixMsLooksLikeWall(start) && sessionOverlapsLocalYmd(start, runEndMs(run), ymd);
}

const ctrl2::Run* liveRun(const ClientArena& arena) {
    for (const auto& run : arena.runs) {
        if (run.live) {
            return &run;
        }
    }
    return nullptr;
}

struct TimelineNav {
    int value = 0;
    bool changed = false;
    bool committed = false;
    bool hidden = false;
};

TimelineNav drawTimelineNavigator(int level, int value, int lo, int hi, ImVec2 size, std::uint8_t& dragging,
                                  const char* clock, bool closable) {
    static constexpr const char* kNames[] = {"HOUR", "MIN", "SEC"};
    if (lo > hi) {
        std::swap(lo, hi);
    }
    if (lo < 0) {
        lo = 0;
    }
    TimelineNav result{};
    result.value = value < lo ? lo : (value > hi ? hi : value);
    ImGui::InvisibleButton("##TimelineTime", size);
    const ImVec2 min = ImGui::GetItemRectMin();
    const ImVec2 max = ImGui::GetItemRectMax();
    const bool hovered = ImGui::IsItemHovered();
    const bool active = ImGui::IsItemActive();
    ImDrawList* draw = ImGui::GetWindowDrawList();
    const float height = size.y;
    const ImU32 fill = theme::u32(theme::withAlpha(hovered || active ? theme::foreground() : theme::card(),
                                                    hovered || active ? 0.10f : 0.92f));
    draw->AddRectFilled(min, max, fill, theme::kFrameRounding);
    draw->AddRect(min, max, theme::u32(theme::withAlpha(theme::border(), 0.45f)), theme::kFrameRounding);

    const float closeW = (level > 0 && closable) ? height : 0.0f;
    const float labelW = std::min(height * 2.2f, size.x * 0.28f);
    float clockW = size.x >= 200.0f ? std::min(height * 3.4f, size.x * 0.34f) : 0.0f;
    float railMin = min.x + closeW + labelW + 6.0f;
    float railMax = max.x - clockW - 8.0f;
    if (railMax < railMin + 20.0f) {
        clockW = 0.0f;
        railMin = min.x + closeW + 8.0f;
        railMax = max.x - 6.0f;
    }

    const float mouseX = ImGui::GetIO().MousePos.x;
    const std::uint8_t bit = static_cast<std::uint8_t>(1u << level);
    const bool closeHover = closable && level > 0 && hovered && mouseX < min.x + closeW;
    if (ImGui::IsItemActivated()) {
        if (closeHover) {
            result.hidden = true;
            dragging = 0;
        } else if (mouseX >= railMin && mouseX <= railMax) {
            dragging = static_cast<std::uint8_t>(dragging | bit);
        } else {
            dragging = static_cast<std::uint8_t>(dragging & ~bit);
        }
    }
    const int span = hi - lo;
    if (active && (dragging & bit) != 0 && railMax > railMin) {
        const float n = std::clamp((mouseX - railMin) / (railMax - railMin), 0.0f, 1.0f);
        result.value = lo + static_cast<int>(std::round(n * static_cast<float>(span)));
        result.value = std::clamp(result.value, lo, hi);
        result.changed = true;
    }
    if (ImGui::IsItemDeactivated()) {
        result.committed = (dragging & bit) != 0;
        dragging = static_cast<std::uint8_t>(dragging & ~bit);
    }

    if (closable && level > 0) {
        const ImVec2 c0(min.x + 3.0f, min.y + 3.0f);
        const ImVec2 c1(min.x + closeW - 3.0f, max.y - 3.0f);
        draw->AddRectFilled(c0, c1, theme::u32(theme::withAlpha(theme::danger(), closeHover ? 0.45f : 0.22f)),
                            theme::kFrameRounding);
        const ImVec2 xsz = ImGui::CalcTextSize("x");
        draw->AddText(ImVec2(c0.x + (c1.x - c0.x - xsz.x) * 0.5f, c0.y + (c1.y - c0.y - xsz.y) * 0.5f),
                      theme::u32(theme::foreground()), "x");
    }

    theme::pushSmallFont();
    const ImVec2 nameSz = ImGui::CalcTextSize(kNames[level]);
    draw->AddText(ImVec2(min.x + closeW + 8.0f, min.y + (height - nameSz.y) * 0.5f), theme::u32(theme::mutedFg()),
                  kNames[level]);
    theme::popSmallFont();

    const float baseline = max.y - 6.0f;
    draw->AddLine(ImVec2(railMin, baseline), ImVec2(railMax, baseline),
                  theme::u32(theme::withAlpha(theme::border(), 0.7f)), 1.0f);
    const int count = hi - lo + 1;
    const float railW = railMax - railMin;
    const int major = count <= 10 ? 1 : count <= 20 ? 2 : (level == 0 ? (railW >= 240.0f ? 3 : 6)
                                                                     : (railW >= 220.0f ? 10 : 15));
    for (int tick = lo; tick <= hi; ++tick) {
        const float x = count <= 1 ? (railMin + railMax) * 0.5f
                                   : railMin + railW * static_cast<float>(tick - lo) / static_cast<float>(count - 1);
        const bool selected = tick == result.value;
        const bool isMajor = ((tick - lo) % major) == 0;
        const float h = selected ? 12.0f : isMajor ? 8.0f : 3.5f;
        const ImU32 col = selected ? theme::u32(theme::primary())
                                   : theme::u32(theme::withAlpha(theme::mutedFg(), 0.7f));
        draw->AddLine(ImVec2(x, baseline - h), ImVec2(x, baseline), col, selected ? 2.0f : 1.0f);
        if (isMajor && railW >= 120.0f && (level > 0 || ((tick - lo) % (major * 2)) == 0 || selected)) {
            char label[8];
            if (level == 0) {
                std::snprintf(label, sizeof(label), "%d%s", displayHour(tick), tick < 12 ? "a" : "p");
            } else {
                std::snprintf(label, sizeof(label), "%02d", tick);
            }
            theme::pushSmallFont();
            const ImVec2 tsz = ImGui::CalcTextSize(label);
            draw->AddText(ImVec2(x - tsz.x * 0.5f, min.y + 2.0f), theme::u32(theme::mutedFg()), label);
            theme::popSmallFont();
        }
    }
    if (clockW > 0.0f && clock != nullptr) {
        theme::pushSmallFont();
        const ImVec2 tsz = ImGui::CalcTextSize(clock);
        draw->AddText(ImVec2(max.x - clockW, min.y + (height - tsz.y) * 0.5f), theme::u32(theme::foreground()),
                      clock);
        theme::popSmallFont();
    }
    return result;
}

void drawSectionLabel(const char* text) {
    theme::pushSmallFont();
    ImGui::TextColored(theme::mutedFg(), "%s", text);
    theme::popSmallFont();
}

std::string catalogKey(const ctrl::CatalogSignal& sig) {
    if (sig.message.empty()) {
        return sig.name;
    }
    return sig.message + "." + sig.name;
}

std::string urlEncode(std::string_view in) {
    std::string out;
    out.reserve(in.size());
    for (const unsigned char c : in) {
        if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' ||
            c == '_' || c == '.' || c == '~') {
            out.push_back(static_cast<char>(c));
        } else {
            char buf[8];
            std::snprintf(buf, sizeof(buf), "%%%02X", c);
            out.append(buf);
        }
    }
    return out;
}

bool filterMatch(const std::string& hay, const char* needle) {
    if (needle == nullptr || needle[0] == '\0') {
        return true;
    }
    auto lower = [](char c) {
        return static_cast<char>(std::tolower(static_cast<unsigned char>(c)));
    };
    const std::size_t n = std::strlen(needle);
    if (hay.size() < n) {
        return false;
    }
    for (std::size_t i = 0; i + n <= hay.size(); ++i) {
        bool ok = true;
        for (std::size_t j = 0; j < n; ++j) {
            if (lower(hay[i + j]) != lower(needle[j])) {
                ok = false;
                break;
            }
        }
        if (ok) {
            return true;
        }
    }
    return false;
}

const char* rateLabel(int rate) {
    if (rate == 0) {
        return "Raw";
    }
    if (rate == 1) {
        return "10 Hz";
    }
    return "1 Hz";
}

// The tile level the server exports a rate at: 0 raw, else the level whose
// bucket is 100 ms (10 Hz) or 1 s (1 Hz), from hello_ack's levels.
int exportLevel(const ClientArena& arena, int rate) {
    if (rate == 0) {
        return 0;
    }
    const std::int64_t bucket = rate == 1 ? 100 : 1000;
    const auto& levels = arena.server.levels;
    for (std::size_t i = 0; i < levels.size(); ++i) {
        if (levels[i] == bucket) {
            return static_cast<int>(i);
        }
    }
    return rate == 1 ? 2 : 3;  // the server's levels: 0, 10, 100, 1000, ...
}

std::string formatBytes(double bytes) {
    char buf[32];
    if (bytes >= 1024.0 * 1024.0 * 1024.0) {
        std::snprintf(buf, sizeof(buf), "%.1f GB", bytes / (1024.0 * 1024.0 * 1024.0));
    } else if (bytes >= 1024.0 * 1024.0) {
        std::snprintf(buf, sizeof(buf), "%.0f MB", bytes / (1024.0 * 1024.0));
    } else if (bytes >= 1024.0) {
        std::snprintf(buf, sizeof(buf), "%.0f KB", bytes / 1024.0);
    } else {
        std::snprintf(buf, sizeof(buf), "%.0f B", bytes);
    }
    return buf;
}

}  // namespace

void LogDrawer::ensureCalendar(const UiContext& ui) {
    // Open on the newest run's day once the runs list arrives (runs come newest first).
    if (!runsDateApplied_ && !ui.arena.runs.empty()) {
        for (const auto& run : ui.arena.runs) {
            const auto start = runStartMs(run);
            if (start != 0 && unixMsLooksLikeWall(start)) {
                selectedDate_ = localYmdFromUnixMs(start);
                break;
            }
        }
        runsDateApplied_ = true;
        calReady_ = false;
    }
    if (selectedDate_.empty()) {
        selectedDate_ = localYmdFromUnixMs(wallNowMs());
    }
    if (!calReady_) {
        int y = 2026;
        int m = 7;
        parseYmd(selectedDate_, &y, &m, nullptr);
        calYear_ = y;
        calMonth_ = m;
        calReady_ = true;
    }
}

void LogDrawer::drawTab(UiContext& ui, ImVec2 size) {
    ImDrawList* draw = ImGui::GetWindowDrawList();
    const ImVec2 p0 = ImGui::GetCursorScreenPos();
    const ImVec2 p1 = ImVec2(p0.x + tabW_, p0.y + size.y);
    const ImU32 bg = theme::u32(open_ ? theme::card() : theme::titlebar());
    draw->AddRectFilled(p0, p1, bg);
    draw->AddLine(ImVec2(p1.x - 1.0f, p0.y), p1, theme::u32(theme::border()));

    ImGui::SetCursorScreenPos(p0);
    if (ImGui::InvisibleButton("##logs-tab", ImVec2(tabW_, size.y))) {
        open_ = !open_;
        if (open_ && ui.client.helloOk()) {
            ui.client.requestRuns();
        }
    }
    const bool hovered = ImGui::IsItemHovered();
    if (hovered) {
        draw->AddRectFilled(p0, p1, theme::u32(theme::withAlpha(theme::foreground(), 0.06f)));
        ImGui::SetTooltip(open_ ? "Hide the logs" : "Timeline, calendar and runs");
    }

    theme::pushSmallFont();
    float y = p0.y + 16.0f;
    for (const char* c = "LOGS"; *c != '\0'; ++c) {
        const char ch[2] = {*c, 0};
        const ImVec2 sz = ImGui::CalcTextSize(ch);
        draw->AddText(ImVec2(p0.x + (tabW_ - sz.x) * 0.5f, y),
                      theme::u32(open_ || hovered ? theme::foreground() : theme::mutedFg()), ch);
        y += sz.y + 2.0f;
    }
    theme::popSmallFont();
    const char* chevron = open_ ? "<" : ">";
    const ImVec2 csz = ImGui::CalcTextSize(chevron);
    draw->AddText(ImVec2(p0.x + (tabW_ - csz.x) * 0.5f, p1.y - 22.0f), theme::u32(theme::mutedFg()), chevron);
}

// Moves the playhead to cursorMs. On Live this pins the live run first: scrubbing
// back into it is replay of what the run has so far.
void LogDrawer::scrubTo(UiContext& ui, std::uint64_t cursorMs) {
    if (!ui.arena.catalogPinned()) {
        const ctrl2::Run* live = liveRun(ui.arena);
        if (live == nullptr) {
            return;
        }
        ui.arena.pinRun(*live);
    }
    ui.arena.applyPinnedTimeline(proto::TimelineMode::Pause, cursorMs);
    localCursorMs_ = ui.arena.timeline().cursorMs;
}

void LogDrawer::drawTimeline(UiContext& ui) {
    const auto& tl = ui.arena.timeline();
    if (!draggingTl_ && tl.cursorMs != 0) {
        localCursorMs_ = tl.cursorMs;
    }
    if (localCursorMs_ == 0) {
        localCursorMs_ = ui.arena.displayCursorMs();
    }

    drawSectionLabel("Timeline");
    char clock[40];
    formatClock(localCursorMs_, clock, sizeof(clock));
    const auto mode = static_cast<proto::TimelineMode>(tl.mode);
    const char* modeText = "----";
    switch (mode) {
        case proto::TimelineMode::Pause:
            modeText = "PAUSE";
            break;
        case proto::TimelineMode::Play:
            modeText = "PLAY";
            break;
        case proto::TimelineMode::Live:
            modeText = "LIVE";
            break;
        case proto::TimelineMode::Buffering:
            modeText = "BUFFERING";
            break;
        default:
            break;
    }
    ImGui::TextUnformatted(clock);
    ImGui::SameLine();
    ImGui::TextColored(mode == proto::TimelineMode::Buffering ? theme::warning() : theme::mutedFg(), "%s",
                       modeText);

    const auto sec = static_cast<std::time_t>(localCursorMs_ / 1000);
    std::tm cursorDate{};
#if defined(_WIN32)
    localtime_s(&cursorDate, &sec);
#else
    localtime_r(&sec, &cursorDate);
#endif
    // A pinned run scrubs within its span, down to the second; Live offers the whole day.
    const bool recorded = ui.arena.catalogPinned() && tl.maxTimeMs > tl.minTimeMs;
    if (recorded) {
        tlLevel_ = 2;
    } else if (mode == proto::TimelineMode::Live && !draggingTl_) {
        tlLevel_ = std::min(tlLevel_, 2);
    }
    const TimelinePartRange hours =
        recorded ? timelineHourRange(tl.minTimeMs, tl.maxTimeMs) : TimelinePartRange{0, 23};
    const TimelinePartRange minutes =
        recorded ? timelineMinuteRange(tl.minTimeMs, tl.maxTimeMs, cursorDate.tm_hour) : TimelinePartRange{0, 59};
    const TimelinePartRange seconds =
        recorded ? timelineSecondRange(tl.minTimeMs, tl.maxTimeMs, cursorDate.tm_hour, cursorDate.tm_min)
                 : TimelinePartRange{0, 59};

    const auto applyNav = [&](int level, const TimelineNav& nav) {
        if (nav.hidden) {
            tlLevel_ = 0;
            tlDragging_ = 0;
            draggingTl_ = false;
            return;
        }
        if (nav.changed) {
            draggingTl_ = true;
            tlLevel_ = recorded ? 2 : level;
            localCursorMs_ = setTimelinePart(localCursorMs_, level, nav.value);
            if (ui.arena.catalogPinned()) {
                ui.arena.applyPinnedTimeline(proto::TimelineMode::Pause, localCursorMs_);
                localCursorMs_ = ui.arena.timeline().cursorMs;
            } else {
                // Live: preview while dragging; the run is pinned on release.
                ui.arena.setPreviewCursor(localCursorMs_, true);
            }
            formatClock(localCursorMs_, clock, sizeof(clock));
        }
        if (nav.committed) {
            draggingTl_ = false;
            ui.arena.setPreviewCursor(0, false);
            scrubTo(ui, localCursorMs_);
            tlLevel_ = recorded ? 2 : std::min(level + 1, 2);
        }
    };

    const float barH = 28.0f;
    const float barW = ImGui::GetContentRegionAvail().x;
    ImGui::PushID("tl-hour");
    applyNav(0, drawTimelineNavigator(0, cursorDate.tm_hour, hours.lo, hours.hi, ImVec2(barW, barH), tlDragging_,
                                      clock, !recorded));
    ImGui::PopID();
    if (tlLevel_ >= 1) {
        ImGui::PushID("tl-min");
        applyNav(1, drawTimelineNavigator(1, cursorDate.tm_min, minutes.lo, minutes.hi, ImVec2(barW, barH),
                                          tlDragging_, clock, !recorded));
        ImGui::PopID();
    }
    if (tlLevel_ >= 2) {
        ImGui::PushID("tl-sec");
        applyNav(2, drawTimelineNavigator(2, cursorDate.tm_sec, seconds.lo, seconds.hi, ImVec2(barW, barH),
                                          tlDragging_, clock, !recorded));
        ImGui::PopID();
    }

    const float btnW = (ImGui::GetContentRegionAvail().x - theme::kGridGap * 2.0f) / 3.0f;
    if (ImGui::Button("Live", ImVec2(btnW, 0.0f))) {
        draggingTl_ = false;
        tlLevel_ = 0;
        ui.arena.setPreviewCursor(0, false);
        ui.arena.unpinRun();
    }
    ImGui::SameLine(0.0f, theme::kGridGap);
    if (ImGui::Button("Play", ImVec2(btnW, 0.0f))) {
        draggingTl_ = false;
        std::uint64_t t = ui.arena.displayCursorMs();
        if (!ui.arena.catalogPinned()) {
            const ctrl2::Run* live = liveRun(ui.arena);
            if (live != nullptr) {
                ui.arena.pinRun(*live);
            }
        }
        if (t == 0) {
            t = ui.arena.timeline().minTimeMs;
        }
        ui.arena.applyPinnedTimeline(proto::TimelineMode::Play, t);
    }
    ImGui::SameLine(0.0f, theme::kGridGap);
    if (ImGui::Button("Pause", ImVec2(btnW, 0.0f))) {
        draggingTl_ = false;
        scrubTo(ui, ui.arena.displayCursorMs());
    }
}

void LogDrawer::drawCalendar(UiContext& ui) {
    drawSectionLabel("Calendar");

    const float avail = ImGui::GetContentRegionAvail().x;
    const ImVec2 nav0 = ImGui::GetCursorScreenPos();
    const float navH = ImGui::GetFrameHeight();
    if (ImGui::SmallButton("<##cal-prev")) {
        --calMonth_;
        if (calMonth_ < 1) {
            calMonth_ = 12;
            --calYear_;
        }
    }
    char header[40];
    std::snprintf(header, sizeof(header), "%s %d", monthName(calMonth_), calYear_);
    const ImVec2 headerSz = ImGui::CalcTextSize(header);
    ImGui::SetCursorScreenPos(ImVec2(nav0.x + std::max(0.0f, (avail - headerSz.x) * 0.5f), nav0.y));
    ImGui::TextUnformatted(header);
    ImGui::SetCursorScreenPos(ImVec2(nav0.x + avail - 20.0f, nav0.y));
    if (ImGui::SmallButton(">##cal-next")) {
        ++calMonth_;
        if (calMonth_ > 12) {
            calMonth_ = 1;
            ++calYear_;
        }
    }
    ImGui::SetCursorScreenPos(ImVec2(nav0.x, nav0.y + navH + 6.0f));
    ImGui::Dummy(ImVec2(avail, 0.0f));

    const float gap = 3.0f;
    const float cellW = (avail - gap * 6.0f) / 7.0f;
    const float cellH = 28.0f;
    const float dowH = 16.0f;
    static constexpr const char* kDow[] = {"Su", "Mo", "Tu", "We", "Th", "Fr", "Sa"};
    const ImVec2 grid0 = ImGui::GetCursorScreenPos();
    ImDrawList* draw = ImGui::GetWindowDrawList();
    theme::pushSmallFont();
    for (int i = 0; i < 7; ++i) {
        const ImVec2 p(grid0.x + (cellW + gap) * static_cast<float>(i), grid0.y);
        const ImVec2 sz = ImGui::CalcTextSize(kDow[i]);
        draw->AddText(ImVec2(p.x + (cellW - sz.x) * 0.5f, p.y), theme::u32(theme::mutedFg()), kDow[i]);
    }
    theme::popSmallFont();

    const int dim = daysInMonth(calYear_, calMonth_);
    const int wd = firstWeekday(calYear_, calMonth_);
    const int weeks = (wd + dim + 6) / 7;
    ImGui::PushStyleVar(ImGuiStyleVar_FramePadding, ImVec2(0.0f, 4.0f));
    int day = 1;
    for (int row = 0; row < weeks; ++row) {
        for (int col = 0; col < 7; ++col) {
            const int slot = row * 7 + col;
            const ImVec2 p(grid0.x + (cellW + gap) * static_cast<float>(col),
                           grid0.y + dowH + 4.0f + (cellH + gap) * static_cast<float>(row));
            ImGui::SetCursorScreenPos(p);
            if (slot < wd || day > dim) {
                ImGui::Dummy(ImVec2(cellW, cellH));
                continue;
            }
            char ymd[16];
            std::snprintf(ymd, sizeof(ymd), "%04d-%02d-%02d", calYear_, calMonth_, day);
            const std::string date = ymd;
            // The day's runs, oldest first: a click on a day with runs plays its first run.
            const ctrl2::Run* first = nullptr;
            for (const auto& run : ui.arena.runs) {
                if (runOnDate(run, date) && (first == nullptr || runStartMs(run) < runStartMs(*first))) {
                    first = &run;
                }
            }
            const bool hasRuns = first != nullptr;
            const bool selected = selectedDate_ == date;
            char label[16];
            std::snprintf(label, sizeof(label), "%d##cal%d", day, day);
            if (selected) {
                ImGui::PushStyleColor(ImGuiCol_Button, theme::withAlpha(theme::active(), 0.85f));
                ImGui::PushStyleColor(ImGuiCol_Text, theme::foreground());
            } else if (hasRuns) {
                ImGui::PushStyleColor(ImGuiCol_Button, theme::withAlpha(theme::primary(), 0.28f));
                ImGui::PushStyleColor(ImGuiCol_Text, theme::foreground());
            } else {
                ImGui::PushStyleColor(ImGuiCol_Button, theme::withAlpha(theme::muted(), 0.12f));
                ImGui::PushStyleColor(ImGuiCol_Text, theme::mutedFg());
            }
            if (ImGui::Button(label, ImVec2(cellW, cellH))) {
                const bool changed = selectedDate_ != date;
                selectedDate_ = date;
                if (hasRuns && changed) {
                    tlLevel_ = 0;
                    if (first->live) {
                        ui.arena.unpinRun();
                    } else {
                        ui.arena.pinRun(*first);
                    }
                }
            }
            ImGui::PopStyleColor(2);
            ++day;
        }
    }
    ImGui::PopStyleVar();
    ImGui::SetCursorScreenPos(ImVec2(grid0.x, grid0.y + dowH + 4.0f + (cellH + gap) * static_cast<float>(weeks)));
    ImGui::Dummy(ImVec2(avail, 0.0f));
}

// Below this share of seconds with data, a run is marked missing frames.
constexpr double kMissingFramesBelow = 0.9;

void LogDrawer::drawRuns(UiContext& ui, float height) {
    drawSectionLabel("Runs");
    if (!ui.client.helloOk() && ui.arena.runs.empty()) {
        ImGui::TextColored(theme::mutedFg(), "Loading runs…");
        return;
    }
    std::vector<const ctrl2::Run*> rows;
    for (const auto& run : ui.arena.runs) {
        if (selectedDate_.empty() || runOnDate(run, selectedDate_)) {
            rows.push_back(&run);
        }
    }
    std::sort(rows.begin(), rows.end(), [](const ctrl2::Run* a, const ctrl2::Run* b) {
        if (a->startMs != b->startMs) {
            return a->startMs > b->startMs;
        }
        return a->id > b->id;
    });
    if (rows.empty()) {
        ImGui::TextColored(theme::mutedFg(), "No runs this day.");
        return;
    }

    const bool pinned = ui.arena.catalogPinned();
    const std::string& pinnedId = ui.arena.pinnedRunId();
    ImGui::BeginChild("##runs-list", ImVec2(0.0f, height), ImGuiChildFlags_None);
    for (std::size_t i = 0; i < rows.size(); ++i) {
        const ctrl2::Run& run = *rows[i];
        const auto t0 = runStartMs(run);
        const auto t1 = runEndMs(run);
        const double durS = t1 > t0 ? static_cast<double>(t1 - t0) / 1000.0 : 0.0;
        // A run with data in under 90% of its seconds dropped frames on the way
        // (link dropouts), or is an old recording that kept little: say so, so a
        // run that plays with gaps or blank values does not look broken.
        const bool missingFrames = !run.live && run.coverage > 0.0 && run.coverage < kMissingFramesBelow;
        // "missing frames" goes on a second line: the drawer is too narrow for it
        // after the times and the duration.
        const char* tag = run.live ? "  LIVE" : (missingFrames ? "\nmissing frames" : "");
        char label[160];
        if (t0 != 0 && unixMsLooksLikeWall(t0)) {
            char a[32];
            char b[32];
            formatLocalClock(t0, a, sizeof(a), ClockParts::Time);
            formatLocalClock(t1, b, sizeof(b), ClockParts::Time);
            std::snprintf(label, sizeof(label), "%s–%s  %s%s", a, run.live ? "now" : b, formatDuration(durS).c_str(),
                          tag);
        } else {
            std::snprintf(label, sizeof(label), "%s  %s%s", run.id.c_str(), formatDuration(durS).c_str(), tag);
        }
        const bool sel = run.live ? !pinned || pinnedId == run.id : pinned && pinnedId == run.id;
        ImGui::PushID(static_cast<int>(i));
        const float csvW = 44.0f;
        const float labelW = std::max(16.0f, ImGui::GetContentRegionAvail().x - csvW);
        if (run.live) {
            ImGui::PushStyleColor(ImGuiCol_Text, theme::accent());
        } else if (missingFrames) {
            ImGui::PushStyleColor(ImGuiCol_Text, theme::warning());
        }
        const float rowH = missingFrames ? ImGui::GetTextLineHeight() * 2.0f : 0.0f;
        if (ImGui::Selectable(label, sel, ImGuiSelectableFlags_None, ImVec2(labelW, rowH))) {
            tlLevel_ = 0;
            if (run.live) {
                ui.arena.unpinRun();
            } else {
                ui.arena.pinRun(run);
            }
        }
        if (run.live || missingFrames) {
            ImGui::PopStyleColor();
        }
        if (ImGui::IsItemHovered()) {
            char cover[64] = "";
            if (run.coverage > 0.0) {
                std::snprintf(cover, sizeof(cover), "\ndata in %.0f%% of its seconds", run.coverage * 100.0);
            }
            ImGui::SetTooltip("%s\nrev %lld, dbc %.12s%s%s%s", run.id.c_str(), static_cast<long long>(run.rev),
                              run.dbcSha.c_str(), run.source.empty() ? "" : "\nsource ", run.source.c_str(), cover);
        }
        ImGui::SameLine(0.0f, 4.0f);
        if (ImGui::SmallButton("CSV")) {
            exportOpen_ = true;
            exportSession_ = run.id;
            exportDurMs_ = t1 > t0 ? t1 - t0 : 0;
            setMapsOverlayHoldOff(true);
        }
        if (ImGui::IsItemHovered()) {
            ImGui::SetTooltip("Download selected signals as CSV");
        }
        ImGui::PopID();
    }
    ImGui::EndChild();
}

void LogDrawer::drawLog(UiContext& ui) {
    ImGui::SetNextItemOpen(showLog_, ImGuiCond_Always);
    showLog_ = ImGui::CollapsingHeader("Log##client-log");
    if (!showLog_) {
        return;
    }
    ImGui::BeginChild("##log-lines", ImVec2(0.0f, 0.0f), ImGuiChildFlags_None);
    const auto& lines = ui.arena.logs();
    const std::size_t first = lines.size() > kLogLinesShown ? lines.size() - kLogLinesShown : 0;
    theme::pushSmallFont();
    for (std::size_t i = first; i < lines.size(); ++i) {
        const LogLine& line = lines[i];
        char t[32];
        formatLocalClock(line.tMs, t, sizeof(t), ClockParts::Time);
        ImGui::TextColored(line.error ? theme::danger() : theme::mutedFg(), "%s  %s", t, line.text.c_str());
    }
    theme::popSmallFont();
    if (ImGui::GetScrollY() >= ImGui::GetScrollMaxY() - 4.0f) {
        ImGui::SetScrollHereY(1.0f);
    }
    ImGui::EndChild();
}

void LogDrawer::drawPanel(UiContext& ui, ImVec2 size) {
    ImGui::PushStyleColor(ImGuiCol_ChildBg, theme::card());
    ImGui::PushStyleVar(ImGuiStyleVar_WindowPadding, ImVec2(12.0f, 10.0f));
    ImGui::BeginChild("##logs-panel", size, ImGuiChildFlags_Borders | ImGuiChildFlags_AlwaysUseWindowPadding,
                      ImGuiWindowFlags_NoScrollbar);
    ImGui::PopStyleVar();
    ImGui::Text("Logs");
    ImGui::Separator();
    drawTimeline(ui);
    ImGui::Dummy(ImVec2(0.0f, 6.0f));
    ImGui::Separator();
    drawCalendar(ui);
    ImGui::Dummy(ImVec2(0.0f, 6.0f));
    ImGui::Separator();
    // The runs take the rest, less the log's header (and its lines when open).
    const float logH = ImGui::GetFrameHeightWithSpacing() + (showLog_ ? size.y * 0.25f : 0.0f);
    const float runsH = std::max(60.0f, ImGui::GetContentRegionAvail().y - logH - ImGui::GetTextLineHeightWithSpacing());
    drawRuns(ui, runsH);
    drawLog(ui);
    ImGui::EndChild();
    ImGui::PopStyleColor();
}

void LogDrawer::draw(UiContext& ui, ImVec2 size) {
    tabW_ = kTabW;
    ensureCalendar(ui);
    const float target = open_ ? kOpenW : 0.0f;
    const float step = ImGui::GetIO().DeltaTime * 1400.0f;
    if (width_ < target) {
        width_ = std::min(target, width_ + step);
    } else if (width_ > target) {
        width_ = std::max(target, width_ - step);
    }

    const ImVec2 origin = ImGui::GetCursorScreenPos();
    drawTab(ui, size);
    if (width_ > 1.0f) {
        ImGui::SetCursorScreenPos(ImVec2(origin.x + tabW_, origin.y));
        drawPanel(ui, ImVec2(width_, size.y));
    }
    setMapsOverlayHoldOff(exportOpen_);
    openPendingDownload(ui);
}

void LogDrawer::startExportDownload(UiContext& ui, const std::vector<std::string>& keys) const {
    if (exportSession_.empty()) {
        return;
    }
    std::string query = "session=";
    query += urlEncode(exportSession_);
    query += "&level=";
    query += std::to_string(exportLevel(ui.arena, exportRate_));
    if (exportScope_ == ExportScope::All) {
        query += "&signals=all";
    } else {
        for (const auto& key : keys) {
            query += "&sig=";
            query += urlEncode(key);
        }
    }
    // The server hands out a one-time ticket first; the download starts when it arrives.
    ui.client.requestExport(std::move(query));
}

void LogDrawer::openPendingDownload(UiContext& ui) const {
    const std::string url = ui.client.takeExportUrl();
    if (url.empty()) {
        return;
    }
#ifdef __EMSCRIPTEN__
    photon_open_url(url.c_str());
    ui.arena.pushLog("CSV export started");
#else
    // The desktop app has no browser of its own: the link goes on the clipboard.
    ImGui::SetClipboardText(url.c_str());
    ui.arena.pushLog("CSV export link copied to the clipboard; open it in a browser within 60 s");
#endif
}

void LogDrawer::drawExportPopup(UiContext& ui) {
    if (exportOpen_ && !ImGui::IsPopupOpen("Export CSV")) {
        ImGui::OpenPopup("Export CSV");
    }
    setMapsOverlayHoldOff(exportOpen_);
    const ImGuiViewport* vp = ImGui::GetMainViewport();
    const ImVec2 center = vp != nullptr ? vp->GetCenter() : ImGui::GetCursorScreenPos();
    ImGui::SetNextWindowPos(center, ImGuiCond_Appearing, ImVec2(0.5f, 0.5f));
    ImGui::SetNextWindowSize(ImVec2(520.0f, 560.0f), ImGuiCond_Appearing);
    ImGui::PushStyleVar(ImGuiStyleVar_WindowPadding, theme::kContentWindowPadding);
    ImGui::PushStyleVar(ImGuiStyleVar_WindowRounding, theme::kPopupRounding);
    ImGui::PushStyleColor(ImGuiCol_PopupBg, theme::card());
    ImGui::PushStyleColor(ImGuiCol_Border, theme::border());
    if (!ImGui::BeginPopupModal("Export CSV", &exportOpen_,
                                ImGuiWindowFlags_NoCollapse | ImGuiWindowFlags_NoSavedSettings)) {
        ImGui::PopStyleColor(2);
        ImGui::PopStyleVar(2);
        return;
    }

    ImGui::TextUnformatted(exportSession_.c_str());
    theme::pushSmallFont();
    ImGui::TextColored(theme::mutedFg(), "%s  %s", formatDuration(static_cast<double>(exportDurMs_) / 1000.0).c_str(),
                       rateLabel(exportRate_));
    theme::popSmallFont();
    ImGui::Separator();

    ImGui::TextColored(theme::mutedFg(), "Rate");
    if (ImGui::RadioButton("1 Hz", exportRate_ == 2)) {
        exportRate_ = 2;
    }
    ImGui::SameLine();
    if (ImGui::RadioButton("10 Hz", exportRate_ == 1)) {
        exportRate_ = 1;
    }
    ImGui::SameLine();
    if (ImGui::RadioButton("Raw", exportRate_ == 0)) {
        exportRate_ = 0;
    }
    if (ImGui::IsItemHovered()) {
        ImGui::SetTooltip("Every stored sample. A full run is about a gigabyte.");
    }

    ImGui::Dummy(ImVec2(0.0f, 4.0f));
    ImGui::TextColored(theme::mutedFg(), "Signals");
    if (ImGui::RadioButton("Mapped", exportScope_ == ExportScope::Mapped)) {
        exportScope_ = ExportScope::Mapped;
    }
    if (ImGui::IsItemHovered()) {
        ImGui::SetTooltip("Channels already on Pit, Dynamics, and 3D.");
    }
    ImGui::SameLine();
    if (ImGui::RadioButton("Selected", exportScope_ == ExportScope::Pick)) {
        exportScope_ = ExportScope::Pick;
    }
    ImGui::SameLine();
    if (ImGui::RadioButton("All", exportScope_ == ExportScope::All)) {
        exportScope_ = ExportScope::All;
    }

    std::vector<std::string> mapped;
    ui.arena.signalMap().collectMappedKeys(mapped, MapScreen::Pit | MapScreen::Dynamics | MapScreen::Scene3d);
    std::vector<std::string> downloadKeys = mapped;
    if (exportScope_ == ExportScope::Pick) {
        downloadKeys.assign(exportPicked_.begin(), exportPicked_.end());
    }

    if (exportScope_ == ExportScope::Pick) {
        ImGui::SetNextItemWidth(-1.0f);
        ImGui::InputTextWithHint("##export-filter", "Filter signals", exportFilter_, sizeof(exportFilter_));
        if (ImGui::SmallButton("Mapped##export-add-mapped")) {
            exportPicked_.insert(mapped.begin(), mapped.end());
        }
        ImGui::SameLine();
        if (ImGui::SmallButton("Clear##export-clear")) {
            exportPicked_.clear();
        }
        ImGui::BeginChild("##export-sigs", ImVec2(0.0f, -88.0f),
                          ImGuiChildFlags_Borders | ImGuiChildFlags_AlwaysUseWindowPadding);
        if (!ui.arena.haveSignalCatalog) {
            ImGui::TextColored(theme::mutedFg(), "Signal list is still loading.");
        } else {
            int shown = 0;
            for (const auto& sig : ui.arena.signalCatalog) {
                const std::string key = catalogKey(sig);
                if (!filterMatch(key, exportFilter_)) {
                    continue;
                }
                ++shown;
                bool on = exportPicked_.count(key) != 0;
                ImGui::PushID(static_cast<int>(sig.id));
                if (ImGui::Checkbox(key.c_str(), &on)) {
                    if (on) {
                        exportPicked_.insert(key);
                    } else {
                        exportPicked_.erase(key);
                    }
                }
                ImGui::PopID();
            }
            if (shown == 0) {
                ImGui::TextColored(theme::mutedFg(), "No signals match.");
            }
        }
        ImGui::EndChild();
    } else {
        ImGui::BeginChild("##export-summary", ImVec2(0.0f, -88.0f),
                          ImGuiChildFlags_Borders | ImGuiChildFlags_AlwaysUseWindowPadding);
        if (exportScope_ == ExportScope::Mapped) {
            if (mapped.empty()) {
                ImGui::TextColored(theme::mutedFg(), "No mapped dash signals yet.");
            } else {
                ImGui::Text("%d mapped signals", static_cast<int>(mapped.size()));
                theme::pushSmallFont();
                for (const auto& key : mapped) {
                    ImGui::TextUnformatted(key.c_str());
                }
                theme::popSmallFont();
            }
        } else {
            ImGui::TextUnformatted("Every signal stored in this run.");
            if (exportRate_ == 0) {
                ImGui::TextColored(theme::warning(), "Raw + all signals is about a gigabyte.");
            }
        }
        ImGui::EndChild();
    }

    // A rough size: rows times about 70 bytes a row.
    const double durS = static_cast<double>(exportDurMs_) / 1000.0;
    double rows = 0.0;
    if (exportScope_ != ExportScope::All) {
        const double hz = exportRate_ == 0 ? 50.0 : (exportRate_ == 1 ? 10.0 : 1.0);
        rows = static_cast<double>(downloadKeys.size()) * durS * hz;
    } else {
        const double hz = exportRate_ == 0 ? 50.0 : (exportRate_ == 1 ? 10.0 : 1.0);
        const double signals = ui.arena.signalCatalog.empty() ? 200.0 : static_cast<double>(ui.arena.signalCatalog.size());
        rows = std::max(1.0, durS) * hz * signals;
    }
    theme::pushSmallFont();
    if (exportScope_ == ExportScope::All && exportRate_ == 0) {
        ImGui::TextColored(theme::warning(), "About %s. Excel will not open this.", formatBytes(rows * 70.0).c_str());
    } else if (exportScope_ == ExportScope::Pick && downloadKeys.empty()) {
        ImGui::TextColored(theme::mutedFg(), "Pick at least one signal.");
    } else if (exportScope_ == ExportScope::Mapped && mapped.empty()) {
        ImGui::TextColored(theme::mutedFg(), "Wait for the signal map, or pick signals.");
    } else {
        ImGui::TextColored(theme::mutedFg(), "About %s", formatBytes(rows * 70.0).c_str());
    }
    theme::popSmallFont();

    const bool canGo = !exportSession_.empty() && ui.client.helloOk() && !ui.client.exportPending() &&
                       (exportScope_ == ExportScope::All ||
                        (exportScope_ == ExportScope::Mapped && !mapped.empty()) ||
                        (exportScope_ == ExportScope::Pick && !downloadKeys.empty()));
    if (!canGo) {
        ImGui::BeginDisabled();
    }
    if (ImGui::Button("Download", ImVec2(120.0f, 0.0f))) {
        startExportDownload(ui, downloadKeys);
        exportOpen_ = false;
        ImGui::CloseCurrentPopup();
    }
    if (!canGo) {
        ImGui::EndDisabled();
    }
    ImGui::SameLine();
    if (ImGui::Button("Cancel", ImVec2(90.0f, 0.0f))) {
        exportOpen_ = false;
        ImGui::CloseCurrentPopup();
    }

    ImGui::PopStyleColor(2);
    ImGui::PopStyleVar(2);
    ImGui::EndPopup();
}

}  // namespace photon::ui
