#pragma once

#include "photon_ui/tile_cache.hpp"

#include <algorithm>
#include <cmath>
#include <cstddef>
#include <cstdint>
#include <cstdio>
#include <vector>

namespace photon::ui {

inline bool plotTimesCrossGap(double lo, double hi, const std::vector<std::pair<double, double>>& gaps) {
    for (const auto& gap : gaps) {
        if (gap.first > hi) break;
        if (lo < gap.second && hi >= gap.first) return true;
    }
    return false;
}

template <typename Draw>
inline void forEachPlotSegment(const std::vector<double>& times,
                               const std::vector<std::pair<double, double>>& gaps, Draw&& draw) {
    std::size_t start = 0;
    for (std::size_t i = 1; i < times.size(); ++i) {
        if (plotTimesCrossGap(times[i - 1], times[i], gaps)) {
            draw(start, i - start);
            start = i;
        }
    }
    if (start < times.size()) draw(start, times.size() - start);
}

inline void capPlotArrays(PlotArrays& a, std::uint32_t maxPoints) {
    if (maxPoints == 0 || a.t.size() <= maxPoints) {
        return;
    }
    if (a.y.size() != a.t.size()) {
        const auto n = std::min(a.t.size(), a.y.size());
        a.t.resize(n);
        a.y.resize(n);
        if (!a.yMin.empty()) {
            a.yMin.resize(std::min(a.yMin.size(), n));
        }
        if (!a.yMax.empty()) {
            a.yMax.resize(std::min(a.yMax.size(), n));
        }
        if (a.t.size() <= maxPoints) {
            return;
        }
    }
    if (!a.envelope) {
        a.yMin = a.y;
        a.yMax = a.y;
        a.envelope = true;
    }
    while (a.t.size() > maxPoints && a.t.size() >= 2) {
        PlotArrays next;
        next.gaps = a.gaps;
        next.envelope = true;
        next.incomplete = a.incomplete;
        next.t.reserve((a.t.size() + 1) / 2);
        next.y.reserve((a.t.size() + 1) / 2);
        next.yMin.reserve((a.t.size() + 1) / 2);
        next.yMax.reserve((a.t.size() + 1) / 2);
        for (std::size_t i = 0; i < a.t.size();) {
            if (i + 1 >= a.t.size() || plotTimesCrossGap(a.t[i], a.t[i + 1], a.gaps)) {
                next.t.push_back(a.t[i]);
                next.y.push_back(a.y[i]);
                next.yMin.push_back(i < a.yMin.size() ? a.yMin[i] : a.y[i]);
                next.yMax.push_back(i < a.yMax.size() ? a.yMax[i] : a.y[i]);
                ++i;
                continue;
            }
            const double y0 = a.y[i];
            const double y1 = a.y[i + 1];
            const double mn0 = i < a.yMin.size() ? a.yMin[i] : y0;
            const double mn1 = i + 1 < a.yMin.size() ? a.yMin[i + 1] : y1;
            const double mx0 = i < a.yMax.size() ? a.yMax[i] : y0;
            const double mx1 = i + 1 < a.yMax.size() ? a.yMax[i + 1] : y1;
            next.t.push_back(a.t[i]);
            next.y.push_back((y0 + y1) * 0.5);
            next.yMin.push_back(std::min(mn0, mn1));
            next.yMax.push_back(std::max(mx0, mx1));
            i += 2;
        }
        if (next.t.size() >= a.t.size()) break;
        a = std::move(next);
    }
}

// True when the first n points can be drawn. A NaN point is a break in the line (a
// gap, or a span not loaded yet): ImPlot draws nothing there, so it is allowed. An
// infinite value is not, and at least one point must be finite.
inline bool plotArraysDrawable(const PlotArrays& hist, int n) {
    if (n <= 0 || static_cast<std::size_t>(n) > hist.t.size() || static_cast<std::size_t>(n) > hist.y.size()) {
        return false;
    }
    bool anyFinite = false;
    for (int i = 0; i < n; ++i) {
        const auto k = static_cast<std::size_t>(i);
        if (std::isinf(hist.t[k]) || std::isinf(hist.y[k])) {
            return false;
        }
        if (std::isfinite(hist.t[k]) && std::isfinite(hist.y[k])) {
            anyFinite = true;
        }
        if (hist.envelope && k < hist.yMin.size() && k < hist.yMax.size() &&
            (std::isinf(hist.yMin[k]) || std::isinf(hist.yMax[k]))) {
            return false;
        }
    }
    return anyFinite;
}

inline void padPlotAxis(double& lo, double& hi) {
    const double pad = std::max(1.0e-3, (hi - lo) * 0.12);
    lo -= pad;
    hi += pad;
    if (hi <= lo) {
        hi = lo + 1.0;
    }
}

// ImPlotFlags_Equal + a non-square limit box shrinks the drawable plot
// to a sliver. Use a square window around the data.
inline void squareEqualLimits(double& x0, double& x1, double& y0, double& y1) {
    const double cx = 0.5 * (x0 + x1);
    const double cy = 0.5 * (y0 + y1);
    double hx = std::max(std::abs(x1 - cx), 0.5);
    double hy = std::max(std::abs(y1 - cy), 0.5);
    const double h = std::max(hx, hy);
    x0 = cx - h;
    x1 = cx + h;
    y0 = cy - h;
    y1 = cy + h;
}

inline void extendYFromLineMedian(const std::vector<double>& y, double& lo, double& hi, bool& have);

// Axis range from the line that is drawn: all of it, peaks included, except
// spikes one sample wide. A sensor glitch is a single sample far from both
// neighbours; a real peak (a burst of current, a temperature rise) lasts longer.
// Each value is replaced by the median of itself and its two neighbours, which
// removes one-sample spikes and keeps anything two samples wide or more. NaNs
// (line breaks) split the line, and short runs are taken as they are.
//
// A signal that flips between two levels sample by sample (Pack V jumping
// between 99.9 and 122.8 V) has no two neighbours alike, so the median keeps
// only one level; the range of all values but the top and bottom 5% is taken
// too, and the axis covers both. Each level of such a flip is about half the
// samples, while glitches rarer than 5% stay out.
inline void extendYFromLine(const std::vector<double>& y, double& lo, double& hi, bool& have) {
    std::vector<double> all;
    all.reserve(y.size());
    for (double v : y) {
        if (std::isfinite(v)) {
            all.push_back(v);
        }
    }
    if (all.size() >= 8) {
        std::sort(all.begin(), all.end());
        const std::size_t skip = std::max<std::size_t>(1, all.size() / 20);
        const double tlo = all[skip];
        const double thi = all[all.size() - 1 - skip];
        if (!have) {
            lo = tlo;
            hi = thi;
            have = true;
        } else {
            lo = std::min(lo, tlo);
            hi = std::max(hi, thi);
        }
    }
    extendYFromLineMedian(y, lo, hi, have);
}

// The median-of-three part of extendYFromLine.
inline void extendYFromLineMedian(const std::vector<double>& y, double& lo, double& hi, bool& have) {
    auto consider = [&](double v) {
        if (!have) {
            lo = v;
            hi = v;
            have = true;
            return;
        }
        lo = std::min(lo, v);
        hi = std::max(hi, v);
    };
    std::size_t i = 0;
    while (i < y.size()) {
        if (!std::isfinite(y[i])) {
            ++i;
            continue;
        }
        std::size_t end = i;
        while (end < y.size() && std::isfinite(y[end])) {
            ++end;
        }
        const std::size_t n = end - i;
        if (n < 3) {
            for (std::size_t k = i; k < end; ++k) {
                consider(y[k]);
            }
        } else {
            for (std::size_t k = i; k < end; ++k) {
                const double a = y[k == i ? k : k - 1];
                const double b = y[k];
                const double c = y[k + 1 == end ? k : k + 1];
                consider(std::max(std::min(a, b), std::min(std::max(a, b), c)));
            }
        }
        i = end;
    }
}

inline void extendYFromPlot(const PlotArrays& hist, double& lo, double& hi, bool& have) {
    auto consider = [&](double v) {
        if (!std::isfinite(v)) {
            return;
        }
        if (!have) {
            lo = v;
            hi = v;
            have = true;
            return;
        }
        lo = std::min(lo, v);
        hi = std::max(hi, v);
    };
    if (hist.envelope && hist.yMin.size() == hist.t.size() && hist.yMax.size() == hist.t.size()) {
        for (double v : hist.yMin) {
            consider(v);
        }
        for (double v : hist.yMax) {
            consider(v);
        }
        return;
    }
    for (double v : hist.y) {
        consider(v);
    }
}

inline void extendRange(const std::vector<double>& values, double& lo, double& hi, bool& have) {
    for (double v : values) {
        if (!std::isfinite(v)) {
            continue;
        }
        if (!have) {
            lo = v;
            hi = v;
            have = true;
        } else {
            lo = std::min(lo, v);
            hi = std::max(hi, v);
        }
    }
}

inline double clampPlotTimeMs(double t) {
    if (!std::isfinite(t) || t < 0.0) {
        return 0.0;
    }
    return t;
}

inline void containPlotTime(double t, double& lo, double& hi, double minBound = 0.0, double maxBound = 0.0) {
    t = clampPlotTimeMs(t);
    if (maxBound > minBound) {
        t = std::min(maxBound, std::max(minBound, t));
    }
    double span = hi - lo;
    if (!(span > 1.0)) {
        span = 1000.0;
    }
    if (t < lo) {
        lo = t;
        hi = t + span;
    } else if (t > hi) {
        hi = t;
        lo = t - span;
    }
    if (lo < minBound) {
        hi += minBound - lo;
        lo = minBound;
    }
    if (maxBound > minBound && hi > maxBound) {
        lo -= hi - maxBound;
        hi = maxBound;
        if (lo < minBound) {
            lo = minBound;
        }
    }
}

// Keep `span` and put `t` in the middle. Bounds only slide the window, they do not shrink it
// unless the data range itself is shorter than the span.
inline void centerPlotWindow(double t, double span, double& lo, double& hi, double minBound = 0.0,
                             double maxBound = 0.0) {
    t = clampPlotTimeMs(t);
    if (!(span > 1.0)) {
        span = 1000.0;
    }
    if (maxBound > minBound) {
        t = std::min(maxBound, std::max(minBound, t));
        const double boundSpan = maxBound - minBound;
        if (span > boundSpan) {
            span = boundSpan;
        }
    }
    lo = t - span * 0.5;
    hi = lo + span;
    if (lo < minBound) {
        hi += minBound - lo;
        lo = minBound;
    }
    if (maxBound > minBound && hi > maxBound) {
        lo -= hi - maxBound;
        hi = maxBound;
        if (lo < minBound) {
            lo = minBound;
        }
    }
}

// Slide a window by `deltaMs` without changing its span.
inline void shiftPlotWindow(double& lo, double& hi, double deltaMs, double minBound = 0.0,
                            double maxBound = 0.0) {
    double span = hi - lo;
    if (!(span > 1.0)) {
        span = 1000.0;
    }
    if (maxBound > minBound && span > maxBound - minBound) {
        span = maxBound - minBound;
    }
    lo += deltaMs;
    hi = lo + span;
    if (lo < minBound) {
        hi += minBound - lo;
        lo = minBound;
    }
    if (maxBound > minBound && hi > maxBound) {
        lo -= hi - maxBound;
        hi = maxBound;
        if (lo < minBound) {
            lo = minBound;
        }
    }
}

// Exploration keeps the zoomed span, even when it exceeds the recording.
// Permit margins at the ends while keeping some recorded data in the window.
inline void panTimeWindow(double& lo, double& hi, double delta, double dataMin = 0.0,
                          double dataMax = 0.0) {
    const double span = hi - lo;
    if (!std::isfinite(delta) || !std::isfinite(lo) || !std::isfinite(hi) || !(span > 0.0)) return;
    double next = lo + delta;
    if (dataMax > dataMin) {
        const double overlap = std::min(span * 0.1, dataMax - dataMin);
        next = std::clamp(next, dataMin - span + overlap, dataMax - overlap);
    }
    lo = std::max(0.0, next);
    hi = lo + span;
}

inline void panValueWindow(double& lo, double& hi, double pixelDelta, double plotHeight) {
    if (!std::isfinite(lo) || !std::isfinite(hi) || !(hi > lo) || !std::isfinite(pixelDelta) ||
        !std::isfinite(plotHeight) || !(plotHeight > 0.0)) return;
    const double delta = pixelDelta / plotHeight * (hi - lo);
    lo += delta;
    hi += delta;
}

// Keeps a value zoom (lo..hi) on the data fitted at fitLo..fitHi: the view never
// leaves the data (see below). Zooming out
// stops once the axis would show the line from zero (or four times its own
// range, for data near zero), and the axis never crosses into a sign the data
// does not have: a pack voltage is not labelled in negative volts. False when
// there is no fitted data to keep the zoom on.
inline bool limitValueZoom(double fitLo, double fitHi, double& lo, double& hi) {
    if (!std::isfinite(fitLo) || !std::isfinite(fitHi) || !(fitHi > fitLo) || !std::isfinite(lo) ||
        !std::isfinite(hi) || !(hi > lo)) {
        return false;
    }
    const double fit = fitHi - fitLo;
    const double maxSpan = std::max(fit * 4.0, std::max(std::fabs(fitLo), std::fabs(fitHi)) * 1.25);
    if (hi - lo > maxSpan) {
        const double mid = 0.5 * (lo + hi);
        lo = mid - 0.5 * maxSpan;
        hi = mid + 0.5 * maxSpan;
    }
    // The axis stays on the data, with a quarter of its range to spare either
    // side: zoomed out, all of it is in view; zoomed in, the view cannot be
    // dragged more than that past it.
    const double buffer = 0.25 * fit;
    fitLo -= buffer;
    fitHi += buffer;
    const double span = hi - lo;
    if (span >= fitHi - fitLo) {
        if (lo > fitLo) {
            lo = fitLo;
            hi = lo + span;
        } else if (hi < fitHi) {
            hi = fitHi;
            lo = hi - span;
        }
    } else {
        if (lo < fitLo) {
            lo = fitLo;
            hi = lo + span;
        } else if (hi > fitHi) {
            hi = fitHi;
            lo = hi - span;
        }
    }
    if (fitLo + buffer >= 0.0 && lo < 0.0) {
        hi -= lo;
        lo = 0.0;
    } else if (fitHi - buffer <= 0.0 && hi > 0.0) {
        lo -= hi;
        hi = 0.0;
    }
    return hi > lo;
}

// How much one wheel event zooms: a mouse notch (1.0) halves or doubles the span;
// a trackpad's small steps zoom by as little as they scroll.
inline double plotWheelZoomFactor(float wheel) {
    const double f = std::exp2(-static_cast<double>(wheel));
    return std::clamp(f, 0.25, 4.0);
}

// Keeps a zoomed time window on a recorded run (runMin..runMax, Unix ms): the
// widest window is the whole run, and a window is slid back inside it. Past the
// run there is no data, and a window of a day turns the run into a sliver. A 5%
// margin is kept at each end.
// Nothing changes when the run's span is unknown (runMax <= runMin).
inline void fitWindowToRun(double runMin, double runMax, double& lo, double& hi) {
    if (!(runMax > runMin) || !std::isfinite(lo) || !std::isfinite(hi) || !(hi > lo)) {
        return;
    }
    // 5% of the run to spare at each end, so its first and last samples are
    // not drawn against the plot's edge.
    const double margin = 0.05 * std::max(runMax - runMin, 2000.0);
    runMin -= margin;
    runMax += margin;
    const double runSpan = runMax - runMin;
    const double span = std::min(hi - lo, runSpan);
    if (hi - lo > span) {
        const double mid = 0.5 * (lo + hi);
        lo = mid - 0.5 * span;
        hi = lo + span;
    }
    if (lo < runMin) {
        lo = runMin;
        hi = lo + span;
    }
    if (hi > runMin + runSpan) {
        hi = runMin + runSpan;
        lo = hi - span;
    }
}

inline constexpr float kPlotWindowMinSec = 2.0f;
inline constexpr float kPlotWindowMaxSec = 86400.0f;
inline constexpr double kPlotWindowMinMs = 2000.0;
inline constexpr double kPlotWindowMaxMs = 86400000.0;

struct PlotTimePreset {
    const char* label;
    float sec;
};

// Grafana-style relative ranges. The live edge keeps moving; these only set the span.
inline constexpr PlotTimePreset kPlotTimePresets[] = {
    {"15s", 15.0f}, {"1m", 60.0f},   {"5m", 300.0f},   {"15m", 900.0f},
    {"1h", 3600.0f}, {"3h", 10800.0f}, {"6h", 21600.0f}, {"24h", 86400.0f},
};

inline float clampPlotWindowSec(float sec) {
    if (!std::isfinite(sec) || sec < kPlotWindowMinSec) {
        return kPlotWindowMinSec;
    }
    if (sec > kPlotWindowMaxSec) {
        return kPlotWindowMaxSec;
    }
    return sec;
}

inline int matchPlotTimePreset(float sec) {
    if (!std::isfinite(sec)) {
        return -1;
    }
    const int n = static_cast<int>(sizeof(kPlotTimePresets) / sizeof(kPlotTimePresets[0]));
    for (int i = 0; i < n; ++i) {
        const float tol = std::max(0.5f, kPlotTimePresets[i].sec * 0.02f);
        if (std::fabs(sec - kPlotTimePresets[i].sec) <= tol) {
            return i;
        }
    }
    return -1;
}

inline void formatPlotWindowLabel(float sec, char* buf, int size) {
    if (buf == nullptr || size <= 0) {
        return;
    }
    sec = clampPlotWindowSec(sec);
    if (sec >= 3600.0f - 0.5f) {
        const float hours = sec / 3600.0f;
        if (std::fabs(hours - std::round(hours)) < 0.05f) {
            std::snprintf(buf, static_cast<std::size_t>(size), "%.0fh", hours);
        } else {
            std::snprintf(buf, static_cast<std::size_t>(size), "%.1fh", hours);
        }
        return;
    }
    if (sec >= 60.0f - 0.5f) {
        const float mins = sec / 60.0f;
        if (std::fabs(mins - std::round(mins)) < 0.05f) {
            std::snprintf(buf, static_cast<std::size_t>(size), "%.0fm", mins);
        } else {
            std::snprintf(buf, static_cast<std::size_t>(size), "%.1fm", mins);
        }
        return;
    }
    std::snprintf(buf, static_cast<std::size_t>(size), "%.0fs", sec);
}

inline bool sanitizePlotWindow(double& lo, double& hi, double minSpanMs = kPlotWindowMinMs,
                               double maxSpanMs = kPlotWindowMaxMs) {
    if (!std::isfinite(lo) || !std::isfinite(hi)) {
        return false;
    }
    if (hi < lo) {
        std::swap(lo, hi);
    }
    double span = hi - lo;
    if (!(span > 1.0)) {
        hi = lo + minSpanMs;
        span = minSpanMs;
    }
    if (span > maxSpanMs) {
        hi = lo + maxSpanMs;
    }
    if (lo < 0.0) {
        hi -= lo;
        lo = 0.0;
    }
    return hi > lo && std::isfinite(lo) && std::isfinite(hi);
}

// Zoom the [lo, hi] window by `factor` (<1 in, >1 out) keeping `focusMs` at the
// same fractional position inside the window (playhead-centered zoom).
inline void zoomTimeWindowAround(double focusMs, double& lo, double& hi, double factor,
                                 double minSpanMs = kPlotWindowMinMs, double maxSpanMs = kPlotWindowMaxMs) {
    focusMs = clampPlotTimeMs(focusMs);
    if (!sanitizePlotWindow(lo, hi, minSpanMs, maxSpanMs)) {
        lo = std::max(0.0, focusMs - minSpanMs * 0.5);
        hi = lo + minSpanMs;
    }
    double span = hi - lo;
    if (!(span > 1.0)) {
        span = minSpanMs;
        lo = std::max(0.0, focusMs - span * 0.5);
        hi = lo + span;
    }
    double u = (focusMs - lo) / span;
    if (!std::isfinite(u)) {
        u = 0.5;
    }
    u = std::max(0.0, std::min(1.0, u));
    double next = span * factor;
    if (!std::isfinite(next)) {
        next = span;
    }
    next = std::max(minSpanMs, std::min(maxSpanMs, next));
    lo = focusMs - next * u;
    hi = focusMs + next * (1.0 - u);
    if (!sanitizePlotWindow(lo, hi, minSpanMs, maxSpanMs)) {
        lo = std::max(0.0, focusMs - minSpanMs * 0.5);
        hi = lo + minSpanMs;
    }
}

// factor < 1 zooms in. The anchor stays at the same fraction of the range.
inline void zoomValueWindowAround(double anchor, double& lo, double& hi, double factor) {
    if (!std::isfinite(anchor) || !std::isfinite(lo) || !std::isfinite(hi) || !(hi > lo)) {
        return;
    }
    if (!std::isfinite(factor) || factor <= 0.0) {
        return;
    }
    factor = std::max(0.25, std::min(4.0, factor));
    const double span = hi - lo;
    double u = (anchor - lo) / span;
    if (!std::isfinite(u)) {
        u = 0.5;
    }
    u = std::max(0.0, std::min(1.0, u));
    const double next = std::max(span * factor, span * 1.0e-6);
    lo = anchor - next * u;
    hi = anchor + next * (1.0 - u);
    if (!(hi > lo)) {
        hi = lo + std::max(std::abs(anchor) * 1.0e-6, 1.0e-6);
    }
}

// Equal-width bins over the finite samples. xs are bin centers.
inline void fillHistogram(const std::vector<double>& values, int bins, std::vector<double>& xs,
                          std::vector<double>& counts) {
    xs.clear();
    counts.clear();
    if (bins < 4) {
        bins = 4;
    }
    if (bins > 80) {
        bins = 80;
    }
    double lo = 0.0;
    double hi = 0.0;
    bool have = false;
    for (double v : values) {
        if (!std::isfinite(v)) {
            continue;
        }
        if (!have) {
            lo = hi = v;
            have = true;
            continue;
        }
        lo = std::min(lo, v);
        hi = std::max(hi, v);
    }
    if (!have) {
        return;
    }
    if (!(hi > lo)) {
        hi = lo + 1.0;
    }
    const double width = (hi - lo) / static_cast<double>(bins);
    xs.resize(static_cast<std::size_t>(bins));
    counts.assign(static_cast<std::size_t>(bins), 0.0);
    for (int i = 0; i < bins; ++i) {
        xs[static_cast<std::size_t>(i)] = lo + (static_cast<double>(i) + 0.5) * width;
    }
    for (double v : values) {
        if (!std::isfinite(v)) {
            continue;
        }
        int bin = static_cast<int>(std::floor((v - lo) / width));
        if (bin < 0) {
            bin = 0;
        }
        if (bin >= bins) {
            bin = bins - 1;
        }
        counts[static_cast<std::size_t>(bin)] += 1.0;
    }
}

inline bool samplePlotArraysAt(const PlotArrays& hist, double tMs, double& y) {
    const std::size_t n = hist.t.size();
    if (n == 0 || hist.y.size() != n || !std::isfinite(tMs)) {
        return false;
    }
    std::size_t first = n;
    std::size_t last = n;
    bool decreasing = false;
    double prevT = 0.0;
    bool havePrev = false;
    for (std::size_t i = 0; i < n; ++i) {
        if (!std::isfinite(hist.t[i]) || !std::isfinite(hist.y[i])) {
            continue;
        }
        if (first == n) {
            first = i;
        }
        if (havePrev && hist.t[i] < prevT) {
            decreasing = true;
        }
        prevT = hist.t[i];
        havePrev = true;
        last = i;
    }
    if (first == n) {
        return false;
    }
    if (tMs <= hist.t[first]) {
        y = hist.y[first];
        return true;
    }
    if (tMs >= hist.t[last]) {
        y = hist.y[last];
        return true;
    }
    auto lerp = [&](std::size_t a, std::size_t b) -> bool {
        const double t0 = hist.t[a];
        const double t1 = hist.t[b];
        const double y0 = hist.y[a];
        const double y1 = hist.y[b];
        if (!(t1 > t0)) {
            y = y0;
            return std::isfinite(y);
        }
        const double u = (tMs - t0) / (t1 - t0);
        y = y0 + (y1 - y0) * u;
        return std::isfinite(y);
    };
    if (decreasing) {
        std::size_t prev = first;
        std::size_t matchA = n;
        std::size_t matchB = n;
        for (std::size_t i = first + 1; i <= last; ++i) {
            if (!std::isfinite(hist.t[i]) || !std::isfinite(hist.y[i])) {
                continue;
            }
            if (hist.t[i] < hist.t[prev]) {
                prev = i;
                continue;
            }
            if (tMs >= hist.t[prev] && tMs <= hist.t[i]) {
                matchA = prev;
                matchB = i;
            }
            prev = i;
        }
        if (matchA != n) {
            return lerp(matchA, matchB);
        }
        y = hist.y[last];
        return true;
    }
    std::size_t lo = first;
    std::size_t hi = last;
    while (hi - lo > 1) {
        const std::size_t mid = lo + (hi - lo) / 2;
        if (!std::isfinite(hist.t[mid])) {
            std::size_t m = mid;
            while (m > lo && !std::isfinite(hist.t[m])) {
                --m;
            }
            if (m == lo || !std::isfinite(hist.t[m])) {
                hi = mid;
                continue;
            }
            if (hist.t[m] <= tMs) {
                lo = m;
            } else {
                hi = m;
            }
            continue;
        }
        if (hist.t[mid] <= tMs) {
            lo = mid;
        } else {
            hi = mid;
        }
    }
    return lerp(lo, hi);
}

}  // namespace photon::ui
