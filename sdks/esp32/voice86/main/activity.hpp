#pragma once
#include "esp_sr.hpp"
#include "vad_frames.hpp"
#include "esp_vadn_models.h"
#include "esp_mn_models.h"
#include "local.hpp"
#include <atomic>

namespace voice86 {
// The DSP owner publishes complete observations. Only the observer owns
// the VADNet instance, including resets, and it has no access to playback.
class Activity final : public vfs::afe::Backend {
    vfs::afe::EspSr sr_;
    VadFrames frames_;
    VadInbox inbox_;
    // After prepare(), only the DSP task feeds/resets frames and consumes notify_.
    bool notify_=false;
    std::atomic<unsigned> skipped_{0}, aecUs_{0}, nsUs_{0};
    const esp_vadn_iface_t* vad_=nullptr;
    model_iface_data_t* net_=nullptr;
    bool voiced_=false;
    const esp_mn_iface_t* mn_=nullptr;
    model_iface_data_t* commands_=nullptr;
    std::atomic<int> mnReady_{0};
    std::atomic<unsigned> mnPeak_{0}, mnFrames_{0};
    std::atomic<Command> candidate_{Command::None};
    struct Recognizer {
        CommandAudio audio;
        VadFrames frames;
    };
    Recognizer* input_=nullptr;
    unsigned mnHop_=0;
    bool loadCommands(char* name);
    Command recognize(int16_t* samples);
    void publish(const int16_t* samples,unsigned n);
    std::atomic<unsigned> hop_{0}, total_{0}, speech_{0}, starts_{0}, peakUs_{0};
public:
    struct Status { unsigned hop, total, speech, starts, peakUs, skipped, aecUs, nsUs; };
    Status status() const { return {hop_,total_,speech_,starts_,peakUs_,skipped_,aecUs_,nsUs_}; }
    int commandStatus() const { return mnReady_; }
    unsigned commandTime() const { return mnPeak_; }
    unsigned commandFrames() const { return mnFrames_; }
    void clearCommands() { inbox_.reset(); candidate_=Command::None; }
    Command takeCommand() { return candidate_.exchange(Command::None); }
    bool takeNotification() { const bool ready=notify_; notify_=false; return ready; }
    void observe();
    bool prepare();
    bool reset() override;
    void close() override;
    vfs::afe::Format format() const override { return sr_.format(); }
    bool echo(const int16_t* mr,int16_t* out) override;
    void denoise(int16_t* mono,int16_t* out) override;
};
}
