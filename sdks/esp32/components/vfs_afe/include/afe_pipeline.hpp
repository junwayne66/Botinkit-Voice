#pragma once

#include <cstddef>
#include <cstdint>
#include <cstring>

namespace vfs::afe {

// Chunk sizes are per-channel PCM samples, never bytes.
struct Format { size_t chunk, channels, rate; };
enum class Error {
    None, Inactive, Unverified, StaleEpoch, Alignment, InvalidBlock,
    FormatMismatch, BackendReset, Echo, Backlog, DeviceIO, Stalled
};

class Backend {
public:
    virtual ~Backend() = default;
    virtual bool reset() = 0; // Prepare an empty engine, including any DSP history.
    virtual void close() = 0; // Also valid after failed reset.
    virtual Format format() const = 0;
    // Both buffers are 16-byte aligned. Output of echo is exactly one mono chunk.
    virtual bool echo(const int16_t* interleavedMR, int16_t* mono) = 0;
    virtual void denoise(int16_t* mono, int16_t* out) = 0; // 320 samples
};

// Single owner task. Keep this object out of the audio task's stack.
// Backend must outlive Pipeline. No raw PCM bypass, even on DSP failure.
class Pipeline {
public:
    static constexpr size_t frame=320, maxBlock=512;
    explicit Pipeline(Backend& backend) : dsp_(backend) {}
    Pipeline(const Pipeline&)=delete;
    Pipeline& operator=(const Pipeline&)=delete;
    ~Pipeline() { stop(); }

    bool active() const { return active_; }
    Error error() const { return error_; }
    size_t chunk() const { return active_ ? format_.chunk : 0; }

    // Use a local, increasing capture generation. Stop on mute, disconnect,
    // clock loss or reference change. Re-enable only after re-verification.
    bool begin(uint32_t epoch, bool referenceVerified) {
        if (seen_ && (epoch==epoch_ || epoch-epoch_>=0x80000000u)) {
            if (epoch==epoch_ && !referenceVerified) return fail(Error::Unverified);
            error_=Error::StaleEpoch;
            return false;
        }
        stop();
        seen_=true;
        epoch_=epoch;
        if (!referenceVerified) {
            error_=Error::Unverified;
            return false;
        }
        if (!dsp_.reset()) {
            dsp_.close();
            error_=Error::BackendReset;
            return false;
        }
        active_=true;
        format_=dsp_.format();
        if (format_.channels!=2 || format_.rate!=16000 ||
            !format_.chunk || format_.chunk>maxBlock || format_.chunk%8)
            return fail(Error::FormatMismatch);
        error_=Error::None;
        return true;
    }

    void stop() {
        if (active_) dsp_.close();
        active_=false;
        positioned_=false;
        next_=first_=0;
        used_=ready_=0;
        std::memset(mr_,0,sizeof(mr_));
        std::memset(mono_,0,sizeof(mono_));
        error_=Error::Inactive;
    }

    // The driver maps measured playback reference and mic onto a shared
    // 16 kHz timeline. Reject gaps/skew; never infer alignment from arrival.
    bool push(uint32_t epoch, uint64_t micFirst, const int16_t* mic,
              uint64_t referenceFirst, const int16_t* ref, size_t count) {
        if (!current(epoch)) return false;
        if (!mic || !ref || !count || count>maxBlock) return fail(Error::InvalidBlock);
        if (micFirst!=referenceFirst || (positioned_ && micFirst!=next_))
            return fail(Error::Alignment);
        if (!positioned_) {
            first_=micFirst;
            positioned_=true;
        }
        next_=micFirst+count;
        for (size_t i=0;i<count;++i) {
            mr_[2*used_]=mic[i];
            mr_[2*used_+1]=ref[i];
            if (++used_!=format_.chunk) continue;
            if (ready_+used_>maxBlock+frame) return fail(Error::Backlog);
            if (!dsp_.echo(mr_,mono_+ready_)) return fail(Error::Echo);
            ready_+=used_;
            used_=0;
        }
        return true;
    }

    // The AEC block boundary generally differs from the 20 ms WSS frame. ESP-SR runs two NS hops per frame.
    int poll(uint32_t epoch, int16_t out[frame], uint64_t& firstSample) {
        if (!current(epoch)) return -1;
        if (ready_<frame) return 0;
        dsp_.denoise(mono_,out);
        ready_-=frame;
        std::memmove(mono_,mono_+frame,ready_*sizeof(int16_t));
        firstSample=first_;
        first_+=frame;
        return 1;
    }

private:
    bool current(uint32_t epoch) {
        error_=!active_ ? Error::Inactive : epoch!=epoch_ ? Error::StaleEpoch : Error::None;
        return error_==Error::None;
    }

    bool fail(Error error) {
        stop();
        error_=error;
        return false;
    }

    Backend& dsp_;
    Format format_{};
    Error error_=Error::Inactive;
    bool seen_=false, active_=false, positioned_=false;
    uint32_t epoch_=0;
    uint64_t next_=0, first_=0;
    size_t used_=0, ready_=0;
    alignas(16) int16_t mr_[2*maxBlock]{};
    alignas(16) int16_t mono_[maxBlock+frame]{};
};
} // namespace vfs::afe
