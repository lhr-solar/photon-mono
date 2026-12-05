#pragma once

#include "imgui.h"

#include <cstdint>
#include <set>
#include <string>
#include <vector>

namespace photon::ui {

struct UiContext;

// Left-edge LOGS tab. It slides open a panel with the timeline (LIVE / PLAY /
// PAUSE and an HOUR / MIN / SEC scrubber), a calendar of the days that have runs,
// and the selected day's runs. A run is pinned for replay with a click; Live goes
// back to the live run. Each run has a CSV button for the Export CSV dialog. The
// client's log lines sit in a collapsed section at the bottom.
class LogDrawer {
public:
    void draw(UiContext& ui, ImVec2 size);
    // Draws the Export CSV dialog; call once per frame after the screens.
    void drawExportPopup(UiContext& ui);
    float occupiedWidth() const { return tabW_ + width_; }
    bool exportDialogOpen() const { return exportOpen_; }

private:
    enum class ExportScope { Mapped, Pick, All };

    bool open_ = false;
    float width_ = 0.0f;
    float tabW_ = 28.0f;
    int calYear_ = 2026;
    int calMonth_ = 7;
    std::string selectedDate_;
    bool calReady_ = false;
    bool runsDateApplied_ = false;  // the calendar opened on the newest run's day
    int tlLevel_ = 0;
    std::uint8_t tlDragging_ = 0;
    std::uint64_t localCursorMs_ = 0;
    bool draggingTl_ = false;
    bool showLog_ = false;
    bool exportOpen_ = false;
    std::string exportSession_;
    std::uint64_t exportDurMs_ = 0;
    int exportRate_ = 2;  // 0 raw, 1 10 Hz, 2 1 Hz
    ExportScope exportScope_ = ExportScope::Mapped;
    char exportFilter_[64]{};
    std::set<std::string> exportPicked_;

    void ensureCalendar(const UiContext& ui);
    void scrubTo(UiContext& ui, std::uint64_t cursorMs);
    void drawTab(UiContext& ui, ImVec2 size);
    void drawPanel(UiContext& ui, ImVec2 size);
    void drawTimeline(UiContext& ui);
    void drawCalendar(UiContext& ui);
    void drawRuns(UiContext& ui, float height);
    void drawLog(UiContext& ui);
    void startExportDownload(UiContext& ui, const std::vector<std::string>& keys) const;
    void openPendingDownload(UiContext& ui) const;
};

}  // namespace photon::ui
