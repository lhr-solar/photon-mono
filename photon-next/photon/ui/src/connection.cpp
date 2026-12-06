#include "photon_ui/connection.hpp"

#include "photon_ui/client.hpp"
#include "photon_ui/page_url.hpp"
#include "photon_ui/screen.hpp"
#include "photon_ui/theme.hpp"

#include "imgui.h"

#include <cstdio>
#include <string>

namespace photon::ui {
namespace {

void statusRow(const char* label, const std::string& value) {
    ImGui::TextColored(theme::mutedFg(), "%s", label);
    ImGui::SameLine(110.0f);
    ImGui::TextUnformatted(value.empty() ? "--" : value.c_str());
}

}  // namespace

void ConnectionSettings::draw(UiContext& ui) {
    if (!hydrated_) {
        std::snprintf(url_, sizeof(url_), "%s", ui.arena.wsUrl.c_str());
        hydrated_ = true;
    }

    ImGui::Text("Connection");
    ImGui::Separator();
    const bool shared = pageIsSharedConsole();
    if (shared) {
        ImGui::TextWrapped("This website. Any laptop can open the page and sign in.");
    } else {
        ImGui::InputText("Server URL", url_, sizeof(url_));
    }
    if (ImGui::Button("Reconnect")) {
        ui.client.setUrl(shared ? pageLiveUrl() : std::string(url_));
        ui.client.disconnect("user reconnect");
    }
    ImGui::SameLine();
    ImGui::TextColored(theme::mutedFg(), "%s", ui.client.stateLabel());

    ImGui::Spacing();
    if (shared) {
        statusRow("URL", ui.client.url());
    }
    statusRow("User", ui.arena.server.user);
    statusRow("Live run", ui.arena.server.liveRun);
    statusRow("Catalog", ui.arena.catalogSha.substr(0, 12));
    const auto& server = ui.arena.server;
    statusRow("Round trip", server.rttMs < 0.0 ? std::string() : std::to_string(static_cast<int>(server.rttMs)) + " ms");
    // The server thins live data when this link cannot carry it (protocol.md, live_rate).
    std::string live = "every sample";
    if (server.liveRate.paused) {
        live = "paused: link backed up";
    } else if (server.liveRate.intervalMs > 0) {
        live = "low/high/newest per " + std::to_string(server.liveRate.intervalMs) + " ms";
    }
    statusRow("Live data", server.helloOk ? live : std::string());
    statusRow("Signals",
              ui.arena.haveSignalCatalog ? std::to_string(ui.arena.signalCatalog.size()) : std::string());

    ImGui::Spacing();
    if (ImGui::CollapsingHeader("Diagnostics")) {
        for (const auto& feature : ui.arena.features) {
            ImGui::BulletText("%s", feature.c_str());
        }
        ImGui::BeginChild("##connection-log", ImVec2(0, 180), ImGuiChildFlags_None);
        for (const auto& line : ui.arena.logs()) {
            ImGui::TextColored(line.error ? theme::danger() : theme::foreground(), "%s", line.text.c_str());
        }
        if (ImGui::GetScrollY() >= ImGui::GetScrollMaxY() - 8.0f) {
            ImGui::SetScrollHereY(1.0f);
        }
        ImGui::EndChild();
    }
}

}  // namespace photon::ui
