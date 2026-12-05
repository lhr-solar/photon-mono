#pragma once

namespace photon::ui {

struct UiContext;

// The connection popup opened from the titlebar's state button. It replaces the
// Network tab: server URL, reconnect, what the server said in hello, and the
// control log.
class ConnectionSettings {
public:
    void draw(UiContext& ui);

private:
    char url_[128] = "";
    bool hydrated_ = false;
};

}  // namespace photon::ui
