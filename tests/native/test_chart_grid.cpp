// The Plots/Mechanical chart boards (chart_grid_model.hpp) and the plot panning
// and gap helpers (plot_time.hpp) the ported Oct 31 UI uses.
#include "photon_ui/chart_grid_model.hpp"
#include "photon_ui/plot_time.hpp"
#include "photon_ui/view_document.hpp"
#include "test_harness.hpp"

#include <cstddef>
#include <limits>
#include <string>
#include <utility>
#include <vector>

void runChartGridTests() {
    using namespace photon::ui;
    {
        // A saved manual value zoom (yUser) is ignored on load, and not saved: one
        // taken while bad data was on screen flattened every later run's line.
        const std::string text = R"({"panels":[{"id":"v","name":"V","layout":{"columns":24,"rowHeight":24},
            "widgets":[{"id":"p","kind":"plot","rect":{"x":0,"y":0,"w":12,"h":13},
            "plot":{"type":"line","title":"Pack V","options":{"yUser":true,"yUserLo":-2e14,"yUserHi":2e14},
            "sources":[{"messageName":"BPS_Status","signalName":"Main_Battery_Voltage"}]}}]}]})";
        CustomViewDocument doc;
        std::string error;
        CHECK(parseCustomViews(text, &doc, &error));
        CHECK(doc.views.size() == 1 && doc.views[0].cells.size() == 1);
        if (doc.views.size() == 1 && doc.views[0].cells.size() == 1) {
            CHECK(!doc.views[0].cells[0].yUser);
        }
    }
    // Old 12-column layouts move onto the 24-column, 24 px grid once.
    CustomView v;
    v.columns = 12;
    v.rowHeight = 160;
    ViewCell c;
    c.kind = ViewCellKind::Line;
    c.rect = {6, 2, 6, 2};
    v.cells.push_back(c);
    migrateGridUnits(v);
    CHECK(v.columns == 24);
    CHECK(near(v.rowHeight, 24));
    CHECK(v.cells[0].rect.x == 12);
    CHECK(v.cells[0].rect.w == 12);
    CHECK(v.cells[0].rect.y == 13);
    CHECK(v.cells[0].rect.h == 13);
    const auto once = v.cells[0].rect;
    migrateGridUnits(v);
    CHECK(sameGridRect(once, v.cells[0].rect));

    const auto bounds = boundedGridRect({-2, -4, 99, 0}, 8, 13);
    CHECK(bounds.x == 0);
    CHECK(bounds.y == 0);
    CHECK(bounds.w == 24);
    CHECK(bounds.h == 13);

    // Moving a panel pushes the ones it lands on down; reversing restores them.
    std::vector<GridEntry> original{{"a", {0, 0, 12, 14}}, {"b", {12, 0, 12, 14}}, {"c", {12, 14, 12, 14}}};
    auto moved = reflowGrid(original, 0, {12, 0, 12, 14});
    CHECK(moved[1].rect.y == 14);
    CHECK(moved[2].rect.y == 28);
    for (std::size_t i = 0; i < 3; ++i) {
        for (std::size_t j = i + 1; j < 3; ++j) {
            CHECK(!gridOverlap(moved[i].rect, moved[j].rect));
        }
    }
    const auto reverse = reflowGrid(original, 0, original[0].rect);
    for (std::size_t i = 0; i < 3; ++i) {
        CHECK(sameGridRect(original[i].rect, reverse[i].rect));
    }
    // Moving the right-hand chart left trims its left neighbor in place.
    auto shared = reflowGrid(original, 1, {9, 0, 12, 14});
    CHECK(shared[0].rect.x == 0 && shared[0].rect.w == 9 && shared[0].rect.y == 0);
    CHECK(shared[1].rect.x == 9 && shared[1].rect.y == 0);
    CHECK(!gridOverlap(shared[0].rect, shared[1].rect));
    // Expanding the left chart trims the right neighbor from its left edge.
    shared = reflowGrid(original, 0, {0, 0, 15, 14});
    CHECK(shared[1].rect.x == 15 && shared[1].rect.w == 9 && shared[1].rect.y == 0);
    auto limited = original;
    limited[0].minW = 10;
    shared = reflowGrid(limited, 1, {9, 0, 12, 14});
    CHECK(shared[0].rect.w == 12 && shared[0].rect.y >= 14);
    std::vector<GridEntry> values{{"value", {0, 0, 4, 4}, false, 2}, {"plot", {4, 0, 12, 14}}};
    shared = reflowGrid(values, 0, {0, 14, 4, 4});
    CHECK(shared[0].rect.y == 14 && shared[0].rect.h == 4 && shared[0].rect.w == 4);
    // Fixed panels never move, and nothing lands on them.
    original.push_back({"value", {0, 30, 24, 4}, true});
    moved = reflowGrid(original, 0, {0, 30, 12, 14});
    CHECK(moved[0].rect.y == 34);
    CHECK(sameGridRect(original[3].rect, moved[3].rect));
    CHECK(sameGridRect(reflowGrid(original, 3, {5, 0, 1, 1})[3].rect, original[3].rect));

    // Value pan ranges only grow, per axis, and ignore non-finite input.
    ExploringValueRange left, right;
    left.include(-10, 10);
    right.include(100, 200);
    left.include(-1, 1);
    CHECK(near(left.lo, -10));
    CHECK(near(left.hi, 10));
    left.include(-20, 30);
    CHECK(near(left.lo, -20));
    CHECK(near(left.hi, 30));
    CHECK(near(right.lo, 100));
    CHECK(near(right.hi, 200));
    left.include(std::numeric_limits<double>::quiet_NaN(), 999);
    left.include(5, 5);
    CHECK(near(left.lo, -20));
    CHECK(near(left.hi, 30));

    // Wheel/drag panning keeps the zoomed span, even past the recording's ends.
    {
        double lo = 100000, hi = 130000;
        for (int i = 0; i < 4; ++i) {
            zoomTimeWindowAround((lo + hi) * 0.5, lo, hi, 2.0);
        }
        const double span = hi - lo;
        const double start = lo;
        panTimeWindow(lo, hi, 5000, 100000, 130000);
        CHECK(near(hi - lo, span));
        CHECK(near(lo, start + 5000));
        panTimeWindow(lo, hi, -5000, 100000, 130000);
        CHECK(near(lo, start));
        panTimeWindow(lo, hi, 1e9, 100000, 130000);
        CHECK(near(hi - lo, span));
        CHECK(lo < 130000);
    }
    {
        double lo = -10, hi = 30;
        panValueWindow(lo, hi, 100, 400);
        CHECK(near(lo, 0));
        CHECK(near(hi, 40));
        panValueWindow(lo, hi, -100, 400);
        CHECK(near(lo, -10));
        CHECK(near(hi, 30));
    }

    // An explicit gap splits a line; no gaps (server tiles mark gaps with NaN) draws it whole.
    {
        const std::vector<double> t{0, 1, 2, 10, 11};
        std::vector<std::pair<std::size_t, std::size_t>> parts;
        forEachPlotSegment(t, {{3.0, 9.0}}, [&](std::size_t b, std::size_t n) { parts.emplace_back(b, n); });
        CHECK(parts.size() == 2);
        CHECK(parts.size() == 2 && parts[0].first == 0 && parts[0].second == 3);
        CHECK(parts.size() == 2 && parts[1].first == 3 && parts[1].second == 2);
        parts.clear();
        forEachPlotSegment(t, {}, [&](std::size_t b, std::size_t n) { parts.emplace_back(b, n); });
        CHECK(parts.size() == 1 && parts[0].second == t.size());
    }
}
