#pragma once

#include "afe_pipeline.hpp"
#include "audio_stream.hpp"
#include "vfs_device.hpp"
#include <mutex>

namespace vfs::afe {

// Both indices are 16 kHz sample ticks on the esp_timer timebase after
// measured route-delay compensation. Each read contains contiguous pairs.
struct Block {
    static constexpr size_t capacity=160;
    uint64_t micFirst, refFirst;
    int16_t mic[capacity], ref[capacity];
};

// Board I/O is nonblocking and runs only on Device's owner task. Acquire
// hardware lazily within the active call, never in the port constructor.
class Port {
public:
    virtual ~Port()=default;
    virtual bool referenceVerified() const=0;
    virtual bool capture(bool enable)=0; // discard pending RX on each change
    virtual int read(Block&)=0; // pairs, 0 pending, -1 gap, less than -1 fatal
    virtual void conditionUplink(int16_t (&)[320]) {}
    // 24 kHz mono PCM16. Silence on underrun, completions count 120 samples.
    // Refill only space the nonblocking port already owns.
    virtual unsigned refillPages() const { return 1; }
    virtual int write(const uint8_t* pcm, size_t bytes)=0; // accepted bytes, 0 pending, <0 fault
    virtual uint32_t completedBlocks() const=0;
    virtual bool flushOutput()=0;
    virtual void shutdown()=0; // release even partially opened hardware
};

struct Metrics {
    size_t chunk=0;
    uint32_t workerFailures=0, gaps=0, maxAgeMs=0;
    uint32_t inputOverruns=0, stalls=0;
    Error lastWorkerFault=Error::None;
};

// Construct off the task stack. Backend and port must outlive this instance.
// Join the worker after shutdown() and before destroying this object.
class Audio final : public vfs::Audio {
public:
    Audio(Port& port, Backend& backend): port_(port), pipe_(backend) {}
    bool service(Session& session, uint32_t ms) override;
    // A locally opened window may keep playing a muted session. There is
    // deliberately no upload sink in this path, even with an active link.
    bool local(Session* playback, uint32_t ms);
    void shutdown() override;
    void process(); // one separate DSP worker, call continuously including while muted
    Error error() const { return last_; } // Device owner only
    Metrics metrics() { std::lock_guard<std::mutex> g(lock_); return metrics_; }
private:
    struct Input { Block block; size_t count; };
    struct Output { uint64_t first; alignas(16) int16_t pcm[320]; };
    static_assert(alignof(Output)>=16 && offsetof(Output,pcm)%16==0);
    bool receive(Session*, uint32_t);
    bool play(Session&, uint32_t);
    bool suspend();
    bool gap(Session&, uint32_t, Error);
    bool fail(Error);
    void workerFault(Error);
    Port& port_;
    Pipeline pipe_;
    PlaybackStream speaker_;
    Error last_=Error::Inactive;
    uint16_t epoch_=0;
    uint32_t serial_=0, startMs_=0;
    bool active_=false, listening_=false, recovering_=false;
    // Lock covers only the mailbox. No hardware, WSS or ESP-SR call holds it.
    std::mutex lock_;
    Metrics metrics_{};
    uint32_t requested_=0;
    bool ready_=false;
    Error fault_=Error::None;
    Ring<Input,4> input_;
    Ring<Output,2> output_;
    uint32_t running_=0; // DSP worker only
};

} // namespace vfs::afe
