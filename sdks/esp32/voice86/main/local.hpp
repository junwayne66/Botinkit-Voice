#pragma once
#include "control.hpp"

namespace voice86 {
enum class Command { None, Prefix, Up, Down, Battery };
enum class PromptId { None, Ready, Local, LocalUnavailable, Louder, Softer, Maximum, Minimum, Battery, Unknown };

constexpr int decivolts(int mv) { return canRun(mv) ? (mv+50)/100 : 0; }

// Owned by the call thread. No command is accepted outside the announced
// window. Stay isolated until the speaker and capture pipeline have drained.
class LocalWindow {
    enum class Stage { Open, Announce, Listen, Reply, Tail };
    Stage stage_=Stage::Open;
    int percent_=80;
    uint32_t since_=0;
public:
    bool isolated() const { return stage_!=Stage::Open; }
    bool listening() const { return stage_==Stage::Listen; }
    int gain() const { return percent_; }
    void clear() { stage_=Stage::Open; }
    PromptId beginOffline() {
        stage_=Stage::Announce;
        return PromptId::Local;
    }
    void cueEnded(uint32_t ms) {
        if (stage_==Stage::Announce) stage_=Stage::Listen;
        else if (stage_==Stage::Reply) stage_=Stage::Tail;
        else return;
        since_=ms;
    }
    bool finished(uint32_t ms) const { return stage_==Stage::Tail && ms-since_>=240; }
    PromptId accept(Command cmd, uint32_t ms) {
        if (stage_==Stage::Open && cmd==Command::Prefix) {
            stage_=Stage::Announce;
            return PromptId::Ready;
        }
        if (!listening()) return PromptId::None;
        if (ms-since_>=5000) {
            stage_=Stage::Reply;
            return PromptId::Unknown;
        }
        if (cmd==Command::None || cmd==Command::Prefix) return PromptId::None;
        stage_=Stage::Reply;
        if (cmd==Command::Battery) return PromptId::Battery;
        if (cmd==Command::Up) {
            if (percent_>=100) return PromptId::Maximum;
            percent_+=10;
            return PromptId::Louder;
        }
        if (percent_<=20) return PromptId::Minimum;
        percent_-=10;
        return PromptId::Softer;
    }
};
} // namespace voice86
