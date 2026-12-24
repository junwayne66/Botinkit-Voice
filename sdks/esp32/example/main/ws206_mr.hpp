#pragma once

#include "afe_audio.hpp"
#include "ws206_audio.hpp"

namespace voice_board {

struct Mr206Calibration {
    // Board measurements must cover the selected slots, gain, clock and drift.
    // Revoke on a route change or reference loss. A silent speaker can yield zero R.
    bool (*routeVerified)()=nullptr;
    // First RX frame of this capture generation in esp_timer microseconds.
    // Supplied from the DMA clock, never from the time read() happens to run.
    bool (*firstFrameUs)(uint64_t&)=nullptr;
    int refLead24=0; // signed 24 kHz frames, positive if R arrives before M
};

// Single Device owner. Keep this and the AFE outside the owner task stack.
class Mr206 final : public vfs::afe::Port {
public:
    explicit Mr206(Bus206& bus,Mr206Calibration route={}) : bus_(bus),route_(route) {}
    bool referenceVerified() const override;
    bool capture(bool enable) override;
    int read(vfs::afe::Block&) override;
    int write(const uint8_t* pcm,size_t bytes) override;
    uint32_t completedBlocks() const override { return bus_.completedBlocks(); }
    bool flushOutput() override;
    void shutdown() override;

private:
    static constexpr size_t frame=480, converted=320;
    bool startPlayback();
    void clearRx();
    void pair(int16_t mic,int16_t ref);
    bool anchor();

    Bus206& bus_;
    const Mr206Calibration route_;
    bool open_=false, listening_=false, anchored_=false;
    uint64_t next_=0;
    size_t primed_=0, cursor_=0, used_=0, pending_=0;
    Bus206::Input raw_[Bus206::block]{};
    Bus206::Output stereo_[Bus206::block]{};
    int16_t delay_[frame]{}, mic_[frame]{}, ref_[frame]{};
    int16_t mic16_[converted]{}, ref16_[converted]{};
    vfs::Converter micFilter_, refFilter_;
};

} // namespace voice_board
