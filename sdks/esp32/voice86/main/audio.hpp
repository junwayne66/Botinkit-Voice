#pragma once
#include "control.hpp"
#include "prompt.hpp"
#include "power.hpp"
#include "activity.hpp"
#include "driver/i2s_std.h"
#include "freertos/FreeRTOS.h"
#include <memory>

namespace voice86 {
class AudioPort final : public vfs::afe::Port {
    Power& supply_;
    Bus bus_;
    mutable portMUX_TYPE mux_=portMUX_INITIALIZER_UNLOCKED;
    i2s_chan_handle_t tx_=nullptr, rx_=nullptr;
    bool txOn_=false, rxOn_=false;
    PairedConverter filter_;
    int lag_=-1;
    int probeStatus_=0;
    Alignment peaks_{};
    int micSwing_=0, refSwing_=0;
    unsigned promptStatus_=0;
    uint32_t lastTx_=0;
    uint32_t start_=0;
    int emitted_=0, media_=-1;
    Render previous_{};
    vfs::PlaybackRx received_{};
    unsigned maxPoll_=0;
    uint32_t poll_=0;
    Prompt cue_, announcement_;
    int volume_=80;
    bool announce_=false, quietRx_=false;
    bool feedCue(Prompt&);
    bool prompting_=false, capturing_=false, readyTone_=false;
    std::unique_ptr<Probe> probe_;
    int take(Pair&);
    int submit(const int16_t*,int);
    static bool sent(i2s_chan_handle_t,i2s_event_data_t*,void*);
    static bool received(i2s_chan_handle_t,i2s_event_data_t*,void*);
public:
    explicit AudioPort(Power& supply):supply_(supply) {}
    bool start(bool duplex);
    bool calibrate(uint32_t ms);
    int lag() const { return lag_; }
    int probeStatus() const { return probeStatus_; }
    const Alignment& peaks() const { return peaks_; }
    int micSwing() const { return micSwing_; }
    int refSwing() const { return refSwing_; }
    unsigned promptStatus() const { return promptStatus_; }
    uint32_t renderedBlocks() const { return txOn_ ? completedBlocks() : lastTx_; }
    bool referenceVerified() const override { return (lag_>=0 || quietRx_) && supply_.enabled(); }
    bool startQuiet();
    void setVolume(int percent) { volume_=percent; }
    void say(PromptId);
    bool announced() const { return !announce_; }
    void localPrompt(PromptId);
    bool capture(bool enable) override;
    bool capturing() const { return capturing_; }
    int read(vfs::afe::Block&) override;
    void conditionUplink(int16_t (&pcm)[320]) override {
        for (auto& sample:pcm) sample=nearSample(sample);
    }
    unsigned refillPages() const override { return queuedPages; }
    int write(const uint8_t*,size_t) override;
    uint32_t completedBlocks() const override;
    bool flushOutput() override;
    void progress(const vfs::Session&,uint32_t ms);
    Render rendered() const;
    const vfs::PlaybackRx& receivedAudio() const { return received_; }
    unsigned maxPoll() const { return maxPoll_; }
    void shutdown() override;
    void prompt(Action);
    void pumpPrompt();
    bool prompting() const { return prompting_; }
};

class CallAudio final : public vfs::Audio {
    const Control& permission_;
    AudioPort& port_;
    Activity engine_;
    vfs::afe::Audio audio_;
    bool failed_=false;
    bool local_=false;
    uint32_t localStart_=0;
    LocalWindow window_;
    unsigned prefixes_=0,hits_=0;
    Command lastCmd_=Command::None;
    void processCommand(vfs::Session&,uint32_t);
public:
    CallAudio(const Control& c, AudioPort& p):permission_(c),port_(p),audio_(p,engine_) {}
    bool prepare() { return engine_.prepare(); }
    bool local() const { return local_; }
    void startLocal(uint32_t ms, bool unavailable);
    bool stepLocal(uint32_t ms);
    int commandStatus() const { return engine_.commandStatus(); }
    unsigned commandTime() const { return engine_.commandTime(); }
    unsigned commandFrames() const { return engine_.commandFrames(); }
    int level() const { return window_.gain(); }
    unsigned prefixes() const { return prefixes_; }
    unsigned hits() const { return hits_; }
    unsigned lastCommand() const { return unsigned(lastCmd_); }
    bool isolated() const { return window_.isolated(); }
    Activity::Status activity() const { return engine_.status(); }
    bool process() { audio_.process(); return engine_.takeNotification(); }
    void observe() { engine_.observe(); }
    void clearError() { failed_=false; }
    bool failed() const { return failed_; }
    auto error() const { return audio_.error(); }
    vfs::afe::Metrics metrics() { return audio_.metrics(); }
    bool service(vfs::Session&, uint32_t) override;
    void shutdown() override;
};
} // namespace voice86
