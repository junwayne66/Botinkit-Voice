#pragma once
#include "vfs_device.hpp"
#include "audio_stream.hpp"

namespace voice_board {

// Factory voice format. The verified BSP owns power, pins, codecs and clocks.
// All transfers are nonblocking; counts are PCM frames, not bytes.
class Bus206 {
public:
    static constexpr unsigned rate = vfs::audioSampleRate;
    static constexpr size_t block = vfs::audioDmaSamples, descriptors = vfs::audioDmaDescriptors;
    struct Input { int16_t mic1, reference, mic2, unused; };
    struct Output { int16_t left, right; };
    virtual ~Bus206() = default;
    virtual bool callKeyPressed() const = 0;
    // 24 kHz 16-bit, capture four TDM slots, render stereo STD.
    // Changing capture state must discard pending RX without stopping TX.
    virtual bool capture(bool enabled) = 0;
    virtual int read(Input* dst, size_t capacity) = 0; // -1: overrun, lower: fault
    // Underruns must emit silence. Count completed DMA blocks, never enqueues.
    virtual int write(const Output* src, size_t count) = 0;
    virtual uint32_t completedBlocks() const = 0;
    virtual bool flushOutput() = 0;
    virtual void shutdown() = 0;
};

class Audio206 final : public vfs::Audio {
public:
    // Synchronous view of successfully read frames in Bus206 slot order, before mixing.
    // Local DSP only. Keep the callback nonblocking and use frames only during the call.
    using RawInputObserver = void (*)(const Bus206::Input* frames, size_t count, void* context);
    explicit Audio206(Bus206& bus, RawInputObserver observer=nullptr, void* context=nullptr)
        : bus_(bus), observer_(observer), observerContext_(context) {}
    bool service(vfs::Session& session, uint32_t ms) override;
    void shutdown() override;
private:
    Bus206& bus_;
    RawInputObserver observer_;
    void* observerContext_;
    vfs::CaptureStream rx_;
    vfs::PlaybackStream tx_;
    Bus206::Input input_[Bus206::block];
    Bus206::Output output_[Bus206::block];
    bool active_=false;
};
} // namespace voice_board
