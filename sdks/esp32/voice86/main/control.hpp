#pragma once
#include <cstdint>

namespace voice86 {
constexpr int cellMv(int pinMv) { return (pinMv*16+2)/5; }
constexpr bool safeStart(int low, int high) {
    return low>=3550 && low<=high && high<=4250 && high-low<=120;
}
constexpr bool canRun(int mv) { return mv>=3450 && mv<=4280; }

class Key {
    bool raw_=false, stable_=false, armed_=false;
    uint32_t changed_=0;
public:
    // Require a stable idle level after boot, including wake with SW1 held down.
    bool release(bool down, uint32_t ms) {
        if (down!=raw_) { raw_=down; changed_=ms; }
        if (ms-changed_<15) return false;
        const bool released=armed_ && stable_ && !down;
        if (!down) armed_=true;
        stable_=down;
        return released;
    }
};

enum class Action { None, Local, LocalUnavailable, Offline, Unavailable, Dial, Ready, Hangup, AudioError };

// Link health is separate from permission to start a new call.
class Control {
    enum class Call { Idle, Connecting, Active };
    Call call_=Call::Idle;
    uint32_t start_=0;
public:
    bool busy() const { return call_!=Call::Idle; }
    bool connecting() const { return call_==Call::Connecting; }
    bool acceptsAudio() const { return call_==Call::Active; }
    Action finish(Action outcome) { call_=Call::Idle; return outcome; }
    Action press(bool ip, bool ticket, uint32_t ms) {
        if (busy()) return finish(Action::Hangup);
        if (!ip) return Action::Local;
        if (!ticket) return Action::LocalUnavailable;
        call_=Call::Connecting;
        start_=ms;
        return Action::Dial;
    }
    Action update(bool ip, bool authenticated, uint32_t ms) {
        if (!busy()) return Action::None;
        if (!ip) return finish(Action::Offline);
        if (connecting() && ms-start_>=8000) return finish(Action::Unavailable);
        if (connecting() && authenticated) {
            call_=Call::Active;
            return Action::Ready;
        }
        if (acceptsAudio() && !authenticated) return finish(Action::Unavailable);
        return Action::None;
    }
};
} // namespace voice86
