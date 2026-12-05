#include "photon_ui/clock_format.hpp"
#include "photon_ui/plot_color.hpp"
#include "photon_ui/plot_time.hpp"
#include "test_harness.hpp"

#include <cmath>
#include <cstring>
#include <limits>
#include <string>

void runPlotAxisTests() {
    using photon::ui::PlotArrays;
    using photon::ui::capPlotArrays;
    using photon::ui::samplePlotArraysAt;
    using photon::ui::containPlotTime;
    using photon::ui::zoomTimeWindowAround;

    {
        PlotArrays hist;
        hist.t = {1000.0, 2000.0, 3000.0};
        hist.y = {10.0, 20.0, 40.0};
        double y = 0.0;
        CHECK(samplePlotArraysAt(hist, 1000.0, y));
        CHECK(near(y, 10.0));
        CHECK(samplePlotArraysAt(hist, 1500.0, y));
        CHECK(near(y, 15.0));
        CHECK(samplePlotArraysAt(hist, 2500.0, y));
        CHECK(near(y, 30.0));
        CHECK(samplePlotArraysAt(hist, 3000.0, y));
        CHECK(near(y, 40.0));
        CHECK(!samplePlotArraysAt(PlotArrays{}, 1500.0, y));
    }

    {
        PlotArrays hist;
        const double nan = std::numeric_limits<double>::quiet_NaN();
        hist.t = {1000.0, 1500.0, 2000.0, 2500.0};
        hist.y = {nan, 10.0, nan, 30.0};
        double y = 0.0;
        CHECK(samplePlotArraysAt(hist, 1500.0, y));
        CHECK(near(y, 10.0));
        CHECK(samplePlotArraysAt(hist, 4000.0, y));
        CHECK(near(y, 30.0));
        PlotArrays allNan;
        allNan.t = {nan};
        allNan.y = {nan};
        CHECK(!samplePlotArraysAt(allNan, 1500.0, y));
        // A NaN point is a break in the line, so the series still draws.
        CHECK(photon::ui::plotArraysDrawable(hist, 4));
        CHECK(!photon::ui::plotArraysDrawable(allNan, 1));
        PlotArrays clean;
        clean.t = {1000.0, 2000.0};
        clean.y = {1.0, 2.0};
        CHECK(photon::ui::plotArraysDrawable(clean, 2));
        CHECK(!photon::ui::plotArraysDrawable(clean, 3));
        PlotArrays infinite;
        infinite.t = {1000.0, 2000.0};
        infinite.y = {1.0, HUGE_VAL};
        CHECK(!photon::ui::plotArraysDrawable(infinite, 2));
    }

    {
        PlotArrays hist;
        hist.t = {0.0, 100.0, 50.0, 60.0};
        hist.y = {0.0, 100.0, 5.0, 15.0};
        double y = 0.0;
        CHECK(samplePlotArraysAt(hist, 55.0, y));
        CHECK(near(y, 10.0));
        CHECK(samplePlotArraysAt(hist, 0.0, y));
        CHECK(near(y, 0.0));
    }

    {
        PlotArrays hist;
        for (int i = 0; i < 64; ++i) {
            hist.t.push_back(static_cast<double>(i));
            hist.y.push_back(static_cast<double>(i));
        }
        capPlotArrays(hist, 8);
        CHECK(hist.t.size() <= 8);
        CHECK(hist.y.size() == hist.t.size());
        CHECK(hist.t.front() == 0.0);
    }

    {
        double lo = 0.0;
        double hi = 10000.0;
        zoomTimeWindowAround(2500.0, lo, hi, 0.5);
        CHECK(near(lo, 1250.0));
        CHECK(near(hi, 6250.0));
        // Playhead at 2500 stays at the same fraction of the window.
        const double u = (2500.0 - lo) / (hi - lo);
        CHECK(near(u, 0.25));
    }

    {
        // Cursor at the right edge (live / follow): zoom in keeps it on the right.
        double lo = 0.0;
        double hi = 15000.0;
        zoomTimeWindowAround(15000.0, lo, hi, 0.5);
        CHECK(near(hi, 15000.0));
        CHECK(near(lo, 7500.0));
    }

    {
        using photon::ui::sanitizePlotWindow;
        double lo = std::numeric_limits<double>::quiet_NaN();
        double hi = 1000.0;
        CHECK(!sanitizePlotWindow(lo, hi));
        lo = 8000.0;
        hi = 2000.0;
        CHECK(sanitizePlotWindow(lo, hi));
        CHECK(lo < hi);
        lo = std::numeric_limits<double>::quiet_NaN();
        hi = std::numeric_limits<double>::quiet_NaN();
        zoomTimeWindowAround(5000.0, lo, hi, 0.5);
        CHECK(std::isfinite(lo) && std::isfinite(hi));
        CHECK(hi > lo);
    }

    {
        double lo = 8000.0;
        double hi = 10000.0;
        zoomTimeWindowAround(9000.0, lo, hi, 2.0);
        CHECK(lo >= 0.0);
        CHECK(near((9000.0 - lo) / (hi - lo), 0.5, 1e-6, 1e-6));
    }

    {
        using photon::ui::zoomValueWindowAround;
        double lo = 0.0;
        double hi = 10.0;
        zoomValueWindowAround(2.0, lo, hi, 0.5);
        CHECK(near(lo, 1.0));
        CHECK(near(hi, 6.0));
        const double u = (2.0 - lo) / (hi - lo);
        CHECK(near(u, 0.2));
    }

    {
        using photon::ui::fillHistogram;
        std::vector<double> xs;
        std::vector<double> counts;
        fillHistogram({1.0, 1.0, 1.0, 3.0}, 4, xs, counts);
        CHECK(xs.size() == 4);
        CHECK(counts.size() == 4);
        CHECK(near(counts[0], 3.0));
        CHECK(near(counts[3], 1.0));
        fillHistogram({}, 8, xs, counts);
        CHECK(xs.empty());
    }

    {
        double lo = 10000.0;
        double hi = 20000.0;
        containPlotTime(8000.0, lo, hi);
        CHECK(near(lo, 8000.0));
        CHECK(near(hi, 18000.0));
        containPlotTime(25000.0, lo, hi);
        CHECK(near(hi, 25000.0));
        CHECK(near(lo, 15000.0));
    }

    {
        double lo = 5000.0;
        double hi = 15000.0;
        containPlotTime(1000.0, lo, hi, 4000.0, 20000.0);
        CHECK(near(lo, 4000.0));
        CHECK(near(hi, 14000.0));
    }

    {
        using photon::ui::centerPlotWindow;
        using photon::ui::shiftPlotWindow;
        double lo = 0.0;
        double hi = 0.0;
        centerPlotWindow(15000.0, 10000.0, lo, hi);
        CHECK(near(lo, 10000.0));
        CHECK(near(hi, 20000.0));
        centerPlotWindow(1000.0, 10000.0, lo, hi, 0.0, 50000.0);
        CHECK(near(lo, 0.0));
        CHECK(near(hi, 10000.0));
        centerPlotWindow(48000.0, 10000.0, lo, hi, 0.0, 50000.0);
        CHECK(near(lo, 40000.0));
        CHECK(near(hi, 50000.0));
        lo = 10000.0;
        hi = 20000.0;
        shiftPlotWindow(lo, hi, -3000.0);
        CHECK(near(lo, 7000.0));
        CHECK(near(hi, 17000.0));
        shiftPlotWindow(lo, hi, -20000.0, 0.0, 50000.0);
        CHECK(near(lo, 0.0));
        CHECK(near(hi, 10000.0));
    }

    {
        using photon::ui::formatHexColor;
        using photon::ui::parseHexColor;
        float rgba[4]{};
        CHECK(parseHexColor("#f80", rgba));
        CHECK(near(rgba[0], 1.0));
        CHECK(near(rgba[1], 0x88 / 255.0));
        CHECK(near(rgba[2], 0.0));
        CHECK(near(rgba[3], 1.0));
        CHECK(parseHexColor("00ff88", rgba));
        CHECK(near(rgba[0], 0.0));
        CHECK(near(rgba[1], 1.0));
        CHECK(near(rgba[2], 0x88 / 255.0));
        CHECK(parseHexColor("#11223344", rgba));
        CHECK(near(rgba[3], 0x44 / 255.0));
        CHECK(!parseHexColor("", rgba));
        CHECK(!parseHexColor("zz", rgba));
        CHECK(formatHexColor(1.0f, 0.0f, 0.5f) == "#FF0080");
        CHECK(formatHexColor(1.0f, 1.0f, 1.0f, 0.5f) == "#FFFFFF80");
    }

    {
        using photon::ui::ClockParts;
        using photon::ui::formatLocalClock;
        char buf[48]{};
        CHECK(formatLocalClock(std::uint64_t{0}, buf, sizeof(buf)) > 0);
        CHECK(std::strcmp(buf, "--:--:--") == 0);
        formatLocalClock(std::uint64_t{3661000}, buf, sizeof(buf));
        CHECK(std::strcmp(buf, "1:01:01") == 0);
        formatLocalClock(std::uint64_t{3661123}, buf, sizeof(buf), ClockParts::TimeMs);
        CHECK(std::strcmp(buf, "1:01:01.123") == 0);
        formatLocalClock(std::uint64_t{1757088000000}, buf, sizeof(buf), ClockParts::DateTime);
        const bool ampm = std::strstr(buf, " AM") != nullptr || std::strstr(buf, " PM") != nullptr;
        CHECK(ampm);
        CHECK(std::strstr(buf, ",") != nullptr);
    }

    {
        // Value axes: plain numbers, never scientific notation.
        using photon::ui::formatPlotValue;
        char buf[64]{};
        const auto fmt = [&](double v) {
            formatPlotValue(v, buf, static_cast<int>(sizeof(buf)), nullptr);
            return std::string(buf);
        };
        CHECK(fmt(0.0) == "0");
        CHECK(fmt(96.27) == "96.3");
        CHECK(fmt(5.0) == "5");
        CHECK(fmt(0.125) == "0.125");
        CHECK(fmt(-20.0) == "-20");
        CHECK(fmt(12345.0) == "12,345");
        CHECK(fmt(-2500000.0) == "-2,500,000");
        CHECK(fmt(2.5e12) == "2,500,000,000,000");
        CHECK(fmt(0.0004) == "0.0004");
        CHECK(fmt(1e7).find('e') == std::string::npos);

        // Larger SI units once an axis reaches the thousands.
        using photon::ui::chooseUnitScale;
        using photon::ui::formatPlotValueScaled;
        const auto km = chooseUnitScale("m", 0.0, 12000.0);
        CHECK(km.unit == "km" && km.div == 1e3);
        photon::ui::AxisFormat kmFmt{km.div, photon::ui::axisDecimals(0.0, 12.0)};
        formatPlotValueScaled(12000.0, buf, static_cast<int>(sizeof(buf)), &kmFmt);
        CHECK(std::string(buf) == "12");

        // Decimals follow the tick spacing, not the size: a 0.01 V wide axis at
        // 100 V tells its ticks apart instead of reading 100 six times.
        using photon::ui::axisDecimals;
        CHECK(axisDecimals(99.995, 100.005) == 3);
        photon::ui::AxisFormat tight{1.0, axisDecimals(99.995, 100.005)};
        formatPlotValueScaled(100.002, buf, static_cast<int>(sizeof(buf)), &tight);
        CHECK(std::string(buf) == "100.002");
        CHECK(axisDecimals(0.0, 140.0) == 0);
        CHECK(axisDecimals(0.0, 1.0) == 1);
        photon::ui::AxisFormat big{1.0, 0};
        formatPlotValueScaled(-12345.0, buf, static_cast<int>(sizeof(buf)), &big);
        CHECK(std::string(buf) == "-12,345");
        CHECK(chooseUnitScale("W", -2500.0, 100.0).unit == "kW");
        CHECK(chooseUnitScale("Wh", 0.0, 3.2e6).unit == "MWh");
        CHECK(chooseUnitScale("V", 0.0, 140.0).unit == "V");      // below a thousand: unchanged
        CHECK(chooseUnitScale("rpm", 0.0, 5000.0).unit == "rpm");  // takes no prefix
        CHECK(chooseUnitScale("g", 0.0, 5000.0).unit == "g");      // g-force, not grams
    }

    {
        // Plot clock ticks: 12-hour with AM/PM for wall-clock times.
        using photon::ui::formatPlotClock;
        char buf[48]{};
        formatPlotClock(1757088000000.0, buf, static_cast<int>(sizeof(buf)), nullptr);
        CHECK(std::strstr(buf, " AM") != nullptr || std::strstr(buf, " PM") != nullptr);
        // A sub-second tick: no AM/PM, no trailing zeros.
        formatPlotClock(1757088000200.0, buf, static_cast<int>(sizeof(buf)), nullptr);
        CHECK(std::strstr(buf, "M") == nullptr);
        CHECK(std::strstr(buf, ".2") != nullptr && std::strstr(buf, ".200") == nullptr);
        formatPlotClock(3661000.0, buf, static_cast<int>(sizeof(buf)), nullptr);
        CHECK(std::strcmp(buf, "01:01:01") == 0);  // elapsed time, not a wall clock
    }

    {
        // A zoomed window stays on the run: at most the whole run, slid inside it.
        using photon::ui::fitWindowToRun;
        double lo = 1000.0 - 43200000.0;
        double hi = 1000.0 + 43200000.0;  // a day around a 9 minute run
        fitWindowToRun(0.0 + 1000.0, 1000.0 + 540000.0, lo, hi);
        CHECK(lo == -26000.0 && hi == 568000.0);  // the run and 5% at each end
        lo = 500000.0;
        hi = 600000.0;  // past the run's end: slid back
        fitWindowToRun(1000.0, 541000.0, lo, hi);
        CHECK(hi == 568000.0 && lo == 468000.0);
        lo = 10.0;
        hi = 99999999.0;  // run unknown: unchanged
        fitWindowToRun(0.0, 0.0, lo, hi);
        CHECK(lo == 10.0 && hi == 99999999.0);
    }

    {
        // Ctrl+wheel zoom step: a mouse notch halves or doubles the window; a
        // trackpad's small step zooms a little; nothing runs away.
        using photon::ui::plotWheelZoomFactor;
        CHECK(std::fabs(plotWheelZoomFactor(1.0f) - 0.5) < 1e-9);
        CHECK(std::fabs(plotWheelZoomFactor(-1.0f) - 2.0) < 1e-9);
        CHECK(plotWheelZoomFactor(0.1f) > 0.9 && plotWheelZoomFactor(0.1f) < 1.0);
        CHECK(plotWheelZoomFactor(10.0f) == 0.25);
        CHECK(plotWheelZoomFactor(-10.0f) == 4.0);
    }

    {
        // Value zoom: out as far as the line from zero, never into negative volts.
        using photon::ui::limitValueZoom;
        double lo = -5000.0;
        double hi = 5000.0;
        CHECK(limitValueZoom(118.128, 118.134, lo, hi));
        CHECK(lo == 0.0);
        CHECK(hi > 118.134 && hi <= 118.134 * 1.25 + 1e-6);
        lo = 118.0;
        hi = 118.3;  // a zoom inside the limit is kept as it is
        CHECK(limitValueZoom(118.128, 118.134, lo, hi));
        CHECK(lo == 118.0 && hi == 118.3);
        lo = -10.0;
        hi = 10.0;  // current near zero, both signs: four times its range
        CHECK(limitValueZoom(-0.06, 0.04, lo, hi));
        CHECK(hi - lo <= 0.1 * 4.0 + 1e-9);
        lo = 200.0;
        hi = 201.0;  // dragged off the data, zoomed out: back over all of it
        CHECK(limitValueZoom(118.128, 118.134, lo, hi));
        CHECK(lo <= 118.128 && hi >= 118.134 && std::fabs((hi - lo) - 1.0) < 1e-9);
        lo = 118.140;
        hi = 118.142;  // zoomed in past the data's top: back to a quarter-range above it
        CHECK(limitValueZoom(118.128, 118.134, lo, hi));
        CHECK(std::fabs(hi - 118.1355) < 1e-9 && std::fabs(lo - 118.1335) < 1e-9);
        lo = -3.0e7;
        hi = 3.0e7;
        CHECK(!limitValueZoom(0.0, 0.0, lo, hi));  // nothing fitted: drop the zoom
    }

    {
        // The pointer readout: whole clock with milliseconds and AM/PM.
        using photon::ui::formatReadoutClock;
        char buf[48]{};
        formatReadoutClock(1757088000789.0, buf, static_cast<int>(sizeof(buf)));
        CHECK(std::strstr(buf, ".789 ") != nullptr);
        CHECK(std::strstr(buf, " AM") != nullptr || std::strstr(buf, " PM") != nullptr);
        formatReadoutClock(3661005.0, buf, static_cast<int>(sizeof(buf)));
        CHECK(std::strcmp(buf, "01:01:01.005") == 0);
    }

    {
        using photon::ui::timelineHourRange;
        using photon::ui::timelineMinuteRange;
        using photon::ui::timelineSecondRange;
        using photon::ui::localTmFromUnixMs;
        const std::uint64_t t0 = 1757088000000ull;
        const std::uint64_t t1 = t0 + 90ull * 1000ull;
        std::tm a{};
        std::tm b{};
        CHECK(localTmFromUnixMs(t0, a));
        CHECK(localTmFromUnixMs(t1, b));
        const auto hours = timelineHourRange(t0, t1);
        CHECK(hours.lo == a.tm_hour);
        CHECK(hours.hi == b.tm_hour);
        const auto mins = timelineMinuteRange(t0, t1, a.tm_hour);
        CHECK(mins.lo == a.tm_min);
        CHECK(mins.hi >= mins.lo);
        if (a.tm_hour == b.tm_hour) {
            CHECK(mins.hi == b.tm_min);
        }
        const auto secs = timelineSecondRange(t0, t1, a.tm_hour, a.tm_min);
        CHECK(secs.lo == a.tm_sec);
        if (a.tm_hour == b.tm_hour && a.tm_min == b.tm_min) {
            CHECK(secs.hi == b.tm_sec);
        } else {
            CHECK(secs.hi == 59);
        }
        const auto empty = timelineHourRange(0, 0);
        CHECK(empty.lo == 0);
        CHECK(empty.hi == 23);
    }

    {
        using photon::ui::squareEqualLimits;
        double x0 = -2.0;
        double x1 = 2.0;
        double y0 = -0.1;
        double y1 = 0.1;
        squareEqualLimits(x0, x1, y0, y1);
        CHECK(near(x1 - x0, y1 - y0));
        CHECK(x1 - x0 >= 4.0 - 1e-9);
        double a0 = 10.0;
        double a1 = 12.0;
        double b0 = -1.0;
        double b1 = 1.0;
        squareEqualLimits(a0, a1, b0, b1);
        CHECK(near(a1 - a0, b1 - b0));
        CHECK(near(0.5 * (a0 + a1), 11.0));
        CHECK(near(0.5 * (b0 + b1), 0.0));
    }

    {
        using photon::ui::clampPlotWindowSec;
        using photon::ui::formatPlotWindowLabel;
        using photon::ui::kPlotTimePresets;
        using photon::ui::matchPlotTimePreset;
        CHECK(near(clampPlotWindowSec(0.0f), 2.0f));
        CHECK(near(clampPlotWindowSec(300.0f), 300.0f));
        CHECK(near(clampPlotWindowSec(200000.0f), 86400.0f));
        const int fiveMin = matchPlotTimePreset(300.0f);
        CHECK(fiveMin >= 0);
        if (fiveMin >= 0) {
            CHECK(std::strcmp(kPlotTimePresets[fiveMin].label, "5m") == 0);
        }
        const int day = matchPlotTimePreset(86400.0f);
        CHECK(day >= 0);
        if (day >= 0) {
            CHECK(std::strcmp(kPlotTimePresets[day].label, "24h") == 0);
        }
        CHECK(matchPlotTimePreset(1234.0f) < 0);
        char label[16]{};
        formatPlotWindowLabel(15.0f, label, static_cast<int>(sizeof(label)));
        CHECK(std::strcmp(label, "15s") == 0);
        formatPlotWindowLabel(90.0f, label, static_cast<int>(sizeof(label)));
        CHECK(std::strcmp(label, "1.5m") == 0);
        formatPlotWindowLabel(3600.0f, label, static_cast<int>(sizeof(label)));
        CHECK(std::strcmp(label, "1h") == 0);
        formatPlotWindowLabel(5400.0f, label, static_cast<int>(sizeof(label)));
        CHECK(std::strcmp(label, "1.5h") == 0);
        double lo = 0.0;
        double hi = 10.0 * 3600.0 * 1000.0;
        CHECK(photon::ui::sanitizePlotWindow(lo, hi));
        CHECK(near(hi - lo, 10.0 * 3600.0 * 1000.0));
    }

    {
        using photon::ui::extendYFromLine;
        std::vector<double> y(40, 4.0);
        y[3] = 0.0;
        y[30] = 80.0;
        double lo = 0.0;
        double hi = 1.0;
        bool have = false;
        extendYFromLine(y, lo, hi, have);
        CHECK(have);
        CHECK(lo > -1.0);
        CHECK(hi < 20.0);
        CHECK(lo <= 4.0);
        CHECK(hi >= 4.0);

        // A real peak (a few samples of high current) stays in view.
        std::vector<double> amps(60, 0.0);
        for (int k = 20; k < 24; ++k) {
            amps[static_cast<std::size_t>(k)] = 38.0;
        }
        amps[45] = -241.0;  // a one-sample glitch does not stretch the axis
        lo = 0.0;
        hi = 1.0;
        have = false;
        extendYFromLine(amps, lo, hi, have);
        CHECK(have);
        CHECK(hi >= 38.0);
        CHECK(lo > -1.0);

        // A signal flipping between two levels each sample keeps both in view.
        std::vector<double> volts;
        for (int k = 0; k < 80; ++k) {
            volts.push_back(k % 2 == 0 ? 99.94 : 122.77);
        }
        lo = 0.0;
        hi = 1.0;
        have = false;
        extendYFromLine(volts, lo, hi, have);
        CHECK(have);
        CHECK(lo <= 99.94 && hi >= 122.77);
    }
}
