#include "photon_ui/app.hpp"

#include "photon_ui/alarms.hpp"
#include "photon_ui/clock_format.hpp"
#include "photon_ui/custom_view.hpp"
#include "photon_ui/gl_api.hpp"
#include "photon_ui/platform.hpp"
#include "photon_ui/scene3d.hpp"
#include "photon_ui/theme.hpp"

#include "imgui.h"
#include "imgui_impl_opengl3.h"
#include "imgui_impl_sdl2.h"
#include "implot.h"

#include <SDL.h>
// Windows only: on Linux it pulls in Xlib, whose None/Bool/Status macros break our enums.
#ifdef _WIN32
#include <SDL_syswm.h>
#endif
#ifdef __EMSCRIPTEN__
#include <emscripten/emscripten.h>
#include <emscripten/html5.h>
#endif

#include <algorithm>
#include <cstdint>
#include <cstdio>
#include <cstring>
#include <span>
#include <string>
#include <vector>

#ifdef __EMSCRIPTEN__
// clang-format off
EM_JS(void, photon_copy_screen_param, (char* buf, int n), {
    var params = new URLSearchParams(window.location.search);
    var s = params.get("screen");
    if (!s) {
        s = "";
    }
    stringToUTF8(s, buf, n);
});

// Copies the MCP link users paste into their own agent. It comes from database-mcp's
// resource metadata, which photon-server forwards, so it is the public address that
// Google sign-in expects even when this page was opened on loopback.
// Status: 0 idle, 1 working, 2 copied, 3 unavailable.
EM_JS(void, photon_agent_link_copy, (), {
    var show = function(s) {
        Module.photonAgentLink = s;
        setTimeout(function() { Module.photonAgentLink = 0; }, 3000);
    };
    Module.photonAgentLink = 1;
    // The metadata is cacheable for an hour; ask the server so "Unavailable" is current.
    fetch("/.well-known/oauth-protected-resource/mcp", {cache: "no-store"})
        .then(function(r) {
            if (!r.ok) {
                throw new Error("HTTP " + r.status);
            }
            return r.json();
        })
        .then(function(meta) {
            var link = meta.resource;
            var manual = function() {
                window.prompt("Copy this link into your agent:", link);
                Module.photonAgentLink = 0;
            };
            if (!navigator.clipboard || !window.isSecureContext) {
                manual();
                return;
            }
            return navigator.clipboard.writeText(link).then(function() { show(2); }, manual);
        })
        .catch(function() { show(3); });
});

EM_JS(int, photon_agent_link_status, (), { return Module.photonAgentLink | 0; });
// clang-format on
#else
extern "C" void photon_copy_screen_param(char* buf, int n);
#endif

namespace photon::ui {
namespace {

#ifdef __EMSCRIPTEN__
void drawAgentLink(ImVec2 size) {
    const int status = photon_agent_link_status();
    const char* label = status == 2 ? "Copied" : status == 3 ? "Unavailable" : "Agent link";
    if (ImGui::Button(label, size) && status != 1) {
        photon_agent_link_copy();
    }
    if (ImGui::IsItemHovered()) {
        ImGui::SetTooltip(status == 3 ? "The MCP server is not running, or Google sign-in is not set up."
                                      : "Copy a link for your own agent (Claude, Claude Code, Codex).\n"
                                        "It asks you to sign in with Google.");
    }
}
#endif

// The live run on the server, or "--" before hello_ack.
std::string sourceStatus(const ClientArena& arena, bool helloOk) {
    if (!helloOk) {
        return "--";
    }
    if (arena.server.liveRun.empty()) {
        return "No live run";
    }
    return "Live · " + arena.server.liveRun;
}

void formatClock(std::uint64_t ms, char* buf, std::size_t n) {
    formatLocalClock(ms, buf, n, ClockParts::DateTime);
}

ImVec4 stateColor(Client::State state) {
    switch (state) {
        case Client::State::HelloOk:
            return theme::success();
        case Client::State::Connecting:
        case Client::State::Connected:
            return theme::warning();
        default:
            return theme::danger();
    }
}

}  // namespace

bool App::init() {
    if (SDL_Init(SDL_INIT_VIDEO | SDL_INIT_TIMER) != 0) {
        std::fprintf(stderr, "SDL_Init failed: %s\n", SDL_GetError());
        return false;
    }

#ifdef __APPLE__
    // macOS only hands out a 3.2+ core context when it is asked for forward-compatible.
    SDL_GL_SetAttribute(SDL_GL_CONTEXT_FLAGS, SDL_GL_CONTEXT_FORWARD_COMPATIBLE_FLAG);
#else
    SDL_GL_SetAttribute(SDL_GL_CONTEXT_FLAGS, 0);
#endif
#ifdef __EMSCRIPTEN__
    SDL_GL_SetAttribute(SDL_GL_CONTEXT_PROFILE_MASK, SDL_GL_CONTEXT_PROFILE_ES);
    SDL_GL_SetAttribute(SDL_GL_CONTEXT_MAJOR_VERSION, 3);
    SDL_GL_SetAttribute(SDL_GL_CONTEXT_MINOR_VERSION, 0);
#else
    SDL_GL_SetAttribute(SDL_GL_CONTEXT_PROFILE_MASK, SDL_GL_CONTEXT_PROFILE_CORE);
    SDL_GL_SetAttribute(SDL_GL_CONTEXT_MAJOR_VERSION, 3);
    SDL_GL_SetAttribute(SDL_GL_CONTEXT_MINOR_VERSION, 3);
#endif
    SDL_GL_SetAttribute(SDL_GL_DOUBLEBUFFER, 1);
    SDL_GL_SetAttribute(SDL_GL_DEPTH_SIZE, 24);
    SDL_GL_SetAttribute(SDL_GL_STENCIL_SIZE, 8);

    int width = 1440, height = 900;
    Uint32 windowFlags = SDL_WINDOW_OPENGL | SDL_WINDOW_RESIZABLE | SDL_WINDOW_ALLOW_HIGHDPI;
#ifndef __EMSCRIPTEN__
    if (!nativePageOptions().capturePath.empty()) {
        width = nativePageOptions().captureWidth;
        height = nativePageOptions().captureHeight;
        windowFlags |= SDL_WINDOW_HIDDEN;
    }
#endif
    window_ = SDL_CreateWindow("photon", SDL_WINDOWPOS_CENTERED, SDL_WINDOWPOS_CENTERED, width, height,
                               windowFlags);
    if (window_ == nullptr) {
        std::fprintf(stderr, "SDL_CreateWindow failed: %s\n", SDL_GetError());
        return false;
    }
    gl_ = SDL_GL_CreateContext(window_);
    if (gl_ == nullptr) {
        std::fprintf(stderr, "SDL_GL_CreateContext failed: %s\n", SDL_GetError());
        return false;
    }
    SDL_GL_MakeCurrent(window_, gl_);
    SDL_GL_SetSwapInterval(1);

    IMGUI_CHECKVERSION();
    ImGui::CreateContext();
    ImPlot::CreateContext();
    ImPlot::GetInputMap().ZoomMod = ImGuiMod_Ctrl;
    ImPlot::GetInputMap().OverrideMod = ImGuiMod_None;
    ImGuiIO& io = ImGui::GetIO();
    io.ConfigFlags |= ImGuiConfigFlags_NavEnableKeyboard;
    io.ConfigDpiScaleFonts = true;
    io.IniFilename = nullptr;
#ifdef __EMSCRIPTEN__
    io.ConfigErrorRecoveryEnableAssert = false;
    io.ConfigErrorRecoveryEnableTooltip = false;
#else
    // Native: Pit/custom-view SetCursorScreenPos is recoverable. A hard
    // assert is not a fix.
    io.ConfigErrorRecoveryEnableAssert = false;
    io.ConfigErrorRecoveryEnableTooltip = false;
#endif
    if (!theme::loadFonts()) {
        std::fprintf(stderr, "photon: Inter/Tabler fonts missing from MEMFS /fonts — using default\n");
    }
    theme::loadPersisted();
    theme::apply();

    ImGui_ImplSDL2_InitForOpenGL(window_, gl_);
#ifdef __EMSCRIPTEN__
    ImGui_ImplOpenGL3_Init("#version 300 es");
#else
    ImGui_ImplOpenGL3_Init("#version 330");
    if (!photonGlLoadExtras()) {
        std::fprintf(stderr, "photon-ui: GL extras missing — 3D view will fail\n");
    }
#ifdef _WIN32
    // info.win exists only in an SDL built with its Windows video driver.
    SDL_SysWMinfo wminfo{};
    SDL_VERSION(&wminfo.version);
    if (nativePageOptions().capturePath.empty() && SDL_GetWindowWMInfo(window_, &wminfo) &&
        wminfo.subsystem == SDL_SYSWM_WINDOWS) {
        nativeHostAttach(wminfo.info.win.window);
    }
#endif
#endif

    screens_.push_back(std::make_unique<PitScreen>());
    screens_.push_back(std::make_unique<DashboardScreen>());
    screens_.push_back(std::make_unique<PlotsScreen>());
    screens_.push_back(std::make_unique<MechanicalScreen>());
    screens_.push_back(std::make_unique<PduScreen>());
    screens_.push_back(std::make_unique<LiveViewScreen>());
    screens_.push_back(std::make_unique<CanScreen>());
    char want[32]{};
    photon_copy_screen_param(want, static_cast<int>(sizeof(want)));
    if (std::strcmp(want, "dynamics") == 0) {
        for (auto& screen : screens_)
            if (auto* mechanical = dynamic_cast<MechanicalScreen*>(screen.get())) mechanical->openDynamics();
        std::strcpy(want, "mechanical");
    } else if (std::strcmp(want, "scene3d") == 0)
        std::strcpy(want, "live");
    else if (std::strcmp(want, "analysis") == 0)
        std::strcpy(want, "plots");
    else if (std::strcmp(want, "network") == 0) {
        std::strcpy(want, "pit");
        openConnection_ = true;
    }
    if (want[0] != '\0') {
        for (int i = 0; i < static_cast<int>(screens_.size()); ++i) {
            if (std::strcmp(screens_[static_cast<std::size_t>(i)]->id(), want) == 0) {
                active_ = i;
                break;
            }
        }
    }
    return true;
}

void App::shutdown() {
#ifndef __EMSCRIPTEN__
    // Scene3dRuntime and VideoDecoder are process-lifetime objects. Their
    // destructors call glDelete* after this function has already killed the
    // context — that is an access violation on desktop.
    photonGlMarkContextLost();
    nativeHostShutdown();
#endif
    ImGui_ImplOpenGL3_Shutdown();
    ImGui_ImplSDL2_Shutdown();
    ImPlot::DestroyContext();
    ImGui::DestroyContext();
    if (gl_ != nullptr) {
        SDL_GL_DeleteContext(gl_);
        gl_ = nullptr;
    }
    if (window_ != nullptr) {
        SDL_DestroyWindow(window_);
        window_ = nullptr;
    }
    SDL_Quit();
}

void App::frame() {
    SDL_Event event;
    while (SDL_PollEvent(&event)) {
        ImGui_ImplSDL2_ProcessEvent(&event);
        if (event.type == SDL_QUIT) {
            running_ = false;
        }
    }

#ifdef __EMSCRIPTEN__
    double cssW = 0.0;
    double cssH = 0.0;
    emscripten_get_element_css_size("#canvas", &cssW, &cssH);
    const double dpr = emscripten_get_device_pixel_ratio();
    if (cssW > 1.0 && cssH > 1.0) {
        SDL_SetWindowSize(window_, static_cast<int>(cssW + 0.5), static_cast<int>(cssH + 0.5));
        emscripten_set_canvas_element_size("#canvas", static_cast<int>(cssW * dpr + 0.5),
                                           static_cast<int>(cssH * dpr + 0.5));
    }
#endif

    client_.tick(nowMs());
    arena_.tickPinnedPlayback(nowMs());
    if (arena_.consumeSessionFollow()) {
        for (auto& screen : screens_) {
            screen->onSessionChanged();
        }
    }
    client_.beginInterest();
    arena_.alarms().subscribe(client_);
    arena_.maybePrimeHistory(client_);
    const auto tlMode = static_cast<proto::TimelineMode>(arena_.timeline().mode);
    const bool playing = tlMode == proto::TimelineMode::Live || tlMode == proto::TimelineMode::Play;
    // On Live the cursor follows the newest data and freezes when the car goes
    // quiet, so ages measured against it never grow. Use the station clock.
    const bool onLiveTimeline = tlMode == proto::TimelineMode::Live && !arena_.catalogPinned();
    const double liveNow = onLiveTimeline ? arena_.liveNowMs() : 0.0;
    arena_.alarms().evaluate(arena_, client_.helloOk(), playing,
                             liveNow > 0.0 ? liveNow : static_cast<double>(arena_.timeline().cursorMs));
    arena_.alarms().updateLink(client_.helloOk(), onLiveTimeline, arena_.dataSilenceMs(), nowMs());
    if (arena_.signalMap().cellsMapped()) {
        arena_.refreshMappedCells();
    } else {
        arena_.holdReplayCells();
    }

    ImGui_ImplOpenGL3_NewFrame();
    ImGui_ImplSDL2_NewFrame();
    ImGui::NewFrame();
    drawShell();
    client_.commitInterest();
    ImGui::Render();

    ImGuiIO& io = ImGui::GetIO();
    const int fbW = static_cast<int>(io.DisplaySize.x * io.DisplayFramebufferScale.x);
    const int fbH = static_cast<int>(io.DisplaySize.y * io.DisplayFramebufferScale.y);
    glViewport(0, 0, fbW, fbH);
    const ImVec4 clear = theme::background();
    glClearColor(clear.x, clear.y, clear.z, 1.0f);
    glClear(GL_COLOR_BUFFER_BIT);
    ImGui_ImplOpenGL3_RenderDrawData(ImGui::GetDrawData());
#ifndef __EMSCRIPTEN__
    // 3D GLB parse can stall a frame; pump again so hello/catalog are not starved.
    client_.tick(nowMs());
#endif
    flushPlotImageExport();
#ifndef __EMSCRIPTEN__
    if (!nativePageOptions().capturePath.empty() && ++captureFrame_ >= nativePageOptions().captureFrames) {
        std::vector<unsigned char> pixels(static_cast<std::size_t>(fbW) * fbH * 4);
        glReadPixels(0, 0, fbW, fbH, GL_RGBA, GL_UNSIGNED_BYTE, pixels.data());
        const std::size_t stride = static_cast<std::size_t>(fbW) * 4;
        for (int y = 0; y < fbH / 2; ++y)
            std::swap_ranges(pixels.begin() + y * stride, pixels.begin() + (y + 1) * stride,
                             pixels.begin() + (fbH - 1 - y) * stride);
        SDL_Surface* surface =
            SDL_CreateRGBSurfaceWithFormatFrom(pixels.data(), fbW, fbH, 32, fbW * 4, SDL_PIXELFORMAT_RGBA32);
        if (surface) {
            if (SDL_SaveBMP(surface, nativePageOptions().capturePath.c_str()) != 0)
                std::fprintf(stderr, "Capture failed: %s\n", SDL_GetError());
            SDL_FreeSurface(surface);
        }
        running_ = false;
    }
#endif
    SDL_GL_SwapWindow(window_);
}

void App::drawShell() {
    const ImGuiViewport* vp = ImGui::GetMainViewport();
    ImGui::SetNextWindowPos(vp->WorkPos);
    ImGui::SetNextWindowSize(vp->WorkSize);
    ImGuiWindowFlags flags = ImGuiWindowFlags_NoTitleBar | ImGuiWindowFlags_NoResize |
                             ImGuiWindowFlags_NoMove | ImGuiWindowFlags_NoCollapse |
                             ImGuiWindowFlags_NoBringToFrontOnFocus | ImGuiWindowFlags_NoNavFocus |
                             ImGuiWindowFlags_NoScrollbar | ImGuiWindowFlags_NoScrollWithMouse;
    ImGui::PushStyleVar(ImGuiStyleVar_WindowRounding, 0.0f);
    ImGui::PushStyleVar(ImGuiStyleVar_WindowPadding, ImVec2(0.0f, 0.0f));
    ImGui::Begin("##photon", nullptr, flags);
    ImGui::PopStyleVar(2);

    const float barH =
        std::max(theme::kTitlebarH, ImGui::GetFontSize() + theme::kTitlebarPadding.y * 2.0f + 6.0f);
    const float alarmH = std::max(kAlarmStripH, ImGui::GetFontSize() + 16.0f);
    const float width = ImGui::GetContentRegionAvail().x;
    drawTitlebar(ImVec2(width, barH));

    ImGui::SetCursorPos(ImVec2(0.0f, barH));
    drawAlarmStrip(arena_.alarms(), ImVec2(width, alarmH));

    ImGui::SetCursorPos(ImVec2(0.0f, barH + alarmH));
    const ImVec2 rest = ImGui::GetContentRegionAvail();
    UiContext ctx{arena_, client_};
    ImGui::SetCursorScreenPos(ImGui::GetCursorScreenPos());
    logDrawer_.draw(ctx, rest);
    const float drawerW = logDrawer_.occupiedWidth();
    ImGui::SetCursorPos(ImVec2(drawerW, barH + alarmH));
    ImGui::PushStyleVar(ImGuiStyleVar_WindowPadding, theme::kContentWindowPadding);
    ImGui::BeginChild("##screen", ImVec2(std::max(80.0f, rest.x - drawerW), rest.y),
                      ImGuiChildFlags_AlwaysUseWindowPadding, ImGuiWindowFlags_NoScrollbar);
    ImGui::PopStyleVar();
    if (active_ >= 0 && active_ < static_cast<int>(screens_.size())) {
        screens_[static_cast<std::size_t>(active_)]->draw(ctx);
    }
    finishMaps3dFrame();
    ImGui::EndChild();
    logDrawer_.drawExportPopup(ctx);
    ImGui::End();
    const bool popupOpen = ImGui::IsPopupOpen("", ImGuiPopupFlags_AnyPopup);
    setMaps3dInteractive(!popupOpen);
    if (logDrawer_.exportDialogOpen() || mapsOverlayHoldOff()) {
        hideMaps3d();
    }
}

void App::drawTitlebar(ImVec2 size) {
    ImDrawList* draw = ImGui::GetWindowDrawList();
    const ImVec2 p0 = ImGui::GetCursorScreenPos();
    const ImVec2 p1 = ImVec2(p0.x + size.x, p0.y + size.y);
    draw->AddRectFilled(p0, p1, theme::u32(theme::titlebar()));
    draw->AddLine(ImVec2(p0.x, p1.y - 1.0f), ImVec2(p1.x, p1.y - 1.0f), theme::u32(theme::border()));

    const ImVec2 pad = theme::kTitlebarPadding;
    const float btnH = size.y - pad.y * 2.0f;
    ImGui::SetCursorScreenPos(ImVec2(p0.x + pad.x, p0.y + pad.y));
    ImGui::BeginGroup();
    ImGui::PushStyleVar(ImGuiStyleVar_FrameRounding, theme::kFrameRounding);
    ImGui::PushStyleVar(ImGuiStyleVar_FramePadding, ImVec2(12.0f, 6.0f));
    ImGui::PushStyleVar(ImGuiStyleVar_ItemSpacing, ImVec2(8.0f, 0.0f));
    const bool compact = size.x < 1300.0f;
    if (compact) {
        ImGui::SetNextItemWidth(180);
        if (ImGui::BeginCombo("##screen-picker", screens_[static_cast<std::size_t>(active_)]->label())) {
            for (int i = 0; i < static_cast<int>(screens_.size()); ++i) {
                if (ImGui::Selectable(screens_[static_cast<std::size_t>(i)]->label(), i == active_)) {
                    active_ = i;
                }
            }
            ImGui::EndCombo();
        }
    } else {
        for (int i = 0; i < static_cast<int>(screens_.size()); ++i) {
            const bool selected = i == active_;
            if (selected) {
                ImGui::PushStyleColor(ImGuiCol_Button, theme::withAlpha(theme::foreground(), 0.0f));
                ImGui::PushStyleColor(ImGuiCol_ButtonHovered, theme::withAlpha(theme::foreground(), 0.06f));
                ImGui::PushStyleColor(ImGuiCol_ButtonActive, theme::withAlpha(theme::foreground(), 0.10f));
                ImGui::PushStyleColor(ImGuiCol_Text, theme::foreground());
            } else {
                ImGui::PushStyleColor(ImGuiCol_Button, theme::withAlpha(theme::muted(), 0.0f));
                ImGui::PushStyleColor(ImGuiCol_ButtonHovered, theme::withAlpha(theme::foreground(), 0.05f));
                ImGui::PushStyleColor(ImGuiCol_ButtonActive, theme::withAlpha(theme::foreground(), 0.08f));
                ImGui::PushStyleColor(ImGuiCol_Text, theme::mutedFg());
            }
            if (ImGui::Button(screens_[static_cast<std::size_t>(i)]->label(), ImVec2(0.0f, btnH))) {
                active_ = i;
            }
            if (selected) {
                const ImVec2 a = ImGui::GetItemRectMin();
                const ImVec2 b = ImGui::GetItemRectMax();
                draw->AddRectFilled(ImVec2(a.x, b.y - 2.0f), ImVec2(b.x, b.y), theme::u32(theme::chrome()));
            }
            ImGui::PopStyleColor(4);
            ImGui::SameLine();
        }
    }
    ImGui::PopStyleVar(3);
    ImGui::EndGroup();

    const auto& tl = arena_.timeline();
    char clock[48];
    formatClock(liveTitlebarClockMs(tl.cursorMs), clock, sizeof(clock));
    const std::string source = sourceStatus(arena_, client_.helloOk());

    const float clusterGap = 8.0f;
    const ImVec2 stateSz = ImGui::CalcTextSize(client_.stateLabel());
    const ImVec2 sourceSz = ImGui::CalcTextSize(source.c_str());
    const ctrl::CatalogSignal* antenna = findAntennaSignal(arena_);
    char antBuf[72];
    if (antenna != nullptr) {
        const std::uint32_t antId = antenna->id;
        client_.ensureSubscribed(std::span<const std::uint32_t>(&antId, 1));
        const double antV = arena_.readout(antId, 0.0);
        if (antenna->unit.empty()) {
            std::snprintf(antBuf, sizeof(antBuf), "Ant  %.0f", antV);
        } else {
            std::snprintf(antBuf, sizeof(antBuf), "Ant  %.0f %s", antV, antenna->unit.c_str());
        }
    } else {
        std::snprintf(antBuf, sizeof(antBuf), "Ant  n/a");
    }
    const ImVec2 antSz = ImGui::CalcTextSize(antBuf);
    const ImVec2 clockSz = ImGui::CalcTextSize(clock);
    const bool onLive =
        static_cast<proto::TimelineMode>(tl.mode) == proto::TimelineMode::Live && !arena_.catalogPinned();
    const LinkStatus& link = arena_.alarms().link();
    const std::string linkText = onLive ? linkLabel(link) : std::string();
    const ImVec4 linkColor = link.health == LinkHealth::Stale ? theme::warning() : theme::danger();
    const ImVec2 linkSz = linkText.empty() ? ImVec2(0.0f, 0.0f) : ImGui::CalcTextSize(linkText.c_str());
    const float themeW = 64.0f;
#ifdef __EMSCRIPTEN__
    const float agentW = ImGui::CalcTextSize("Unavailable").x + ImGui::GetStyle().FramePadding.x * 2.0f;
#else
    const float agentW = 0.0f;
#endif
    const float clusterW = (agentW > 0.0f ? agentW + clusterGap : 0.0f) + themeW + clusterGap + stateSz.x +
                           ImGui::GetStyle().FramePadding.x * 2.0f + clusterGap + sourceSz.x + clusterGap +
                           antSz.x + (linkText.empty() ? 0.0f : clusterGap + linkSz.x) + clusterGap +
                           clockSz.x;
    if (compact) {
        ImGui::SameLine();
        if (ImGui::SmallButton("Controls")) ImGui::OpenPopup("##controls");
        ImGui::SameLine();
        if (ImGui::SmallButton(client_.stateLabel())) openConnection_ = true;
        if (ImGui::IsItemHovered()) ImGui::SetTooltip("Connection settings");
#ifdef __EMSCRIPTEN__
        ImGui::SameLine();
        drawAgentLink(ImVec2(agentW, btnH));
#endif
    }
    const bool controlsOpen = compact && ImGui::BeginPopup("##controls");
    if (!compact || controlsOpen) {
        if (!compact) ImGui::SetCursorScreenPos(ImVec2(p1.x - clusterW - pad.x, p0.y + pad.y));
        ImGui::BeginGroup();
        ImGui::PushStyleVar(ImGuiStyleVar_ItemSpacing, ImVec2(clusterGap, 0.0f));
#ifdef __EMSCRIPTEN__
        if (!compact) {
            drawAgentLink(ImVec2(agentW, btnH));
            ImGui::SameLine();
        }
#endif
        theme::drawSwitcher(ImVec2(themeW, btnH));
        if (!compact) ImGui::SameLine();
        ImGui::AlignTextToFramePadding();
        ImGui::PushStyleColor(ImGuiCol_Text, stateColor(client_.state()));
        if (ImGui::SmallButton(client_.stateLabel())) openConnection_ = true;
        ImGui::PopStyleColor();
        if (ImGui::IsItemHovered()) ImGui::SetTooltip("Connection settings");
        if (!compact) ImGui::SameLine();
        ImGui::TextColored(theme::primary(), "%s", source.c_str());
        if (!compact) ImGui::SameLine();
        ImGui::TextColored(antenna != nullptr ? theme::success() : theme::mutedFg(), "%s", antBuf);
        if (!linkText.empty()) {
            if (!compact) ImGui::SameLine();
            ImGui::TextColored(linkColor, "%s", linkText.c_str());
        }
        if (!compact) ImGui::SameLine();
        ImGui::TextUnformatted(clock);
        ImGui::PopStyleVar();
        ImGui::EndGroup();
        if (controlsOpen) ImGui::EndPopup();
    }
    if (openConnection_) {
        ImGui::OpenPopup("##connection");
        openConnection_ = false;
    }
    ImGui::SetNextWindowSize(ImVec2(420.0f, 0.0f), ImGuiCond_Appearing);
    if (ImGui::BeginPopup("##connection")) {
        UiContext context{arena_, client_};
        connection_.draw(context);
        ImGui::EndPopup();
    }
    ImGui::SetCursorScreenPos(ImVec2(p0.x, p1.y));
}

}  // namespace photon::ui
