#pragma once

#include "vfs_session.hpp"
#include <algorithm>

namespace vfs {

inline constexpr unsigned audioSampleRate = 24000;
inline constexpr size_t audioDmaSamples = audioSampleRate / 200; // 5 ms of mono PCM
inline constexpr size_t audioDmaDescriptors = 4; // TX completion counts use this ring depth.

class CaptureStream {
public:
    bool enabled() const { return enabled_; }

    void setEnabled(bool enabled) {
        if (enabled == enabled_) return;
        enabled_ = enabled;
        reset();
    }

    // While enabled, the backend writes signed 16-bit mono PCM into this buffer.
    uint8_t* writeData() { return reinterpret_cast<uint8_t*>(pcm_) + received_; }
    size_t writableBytes() const { return sizeof(pcm_) - received_; }

    // Commit only bytes accepted by the backend. A gap invalidates the whole prefix.
    void commit(Session& session, size_t bytes, uint32_t ms) {
        received_ += bytes;
        if (received_ == sizeof(pcm_)) {
            int16_t out[320];
            filter_.convert(pcm_, out);
            // Nominal 20 ms frame plus 16 samples of FIR delay.
            session.capture(out, ms - 21);
            received_ = 0;
        }
    }

    void gap(Session& session, uint32_t ms) {
        reset();
        session.captureGap(ms);
    }

private:
    void reset() {
        received_ = 0;
        filter_ = Converter{};
    }

    Converter filter_;
    int16_t pcm_[480]{};
    size_t received_ = 0;
    bool enabled_ = false;
};

class PlaybackStream {
public:
    // A true result requires the backend to flush hardware before further writes.
    bool sync(const Session& session) {
        if (serial_ == session.flushSerial()) return false;
        serial_ = session.flushSerial();
        current_.n = 0;
        sent_ = padded_ = 0;
        pending_.clear();
        oldest_.n = 0;
        return true;
    }

    void drain(Session& session, uint32_t completed, uint32_t ms) {
        if (!oldest_.n && pending_.size()) oldest_ = pending_.pop();
        if (oldest_.n && completed - oldest_.fence < (uint32_t{1} << 31)) {
            session.drained(oldest_.epoch, oldest_.n, ms);
            oldest_.n = 0;
        }
    }

    bool prepare(Session& session) {
        if (pending_.full()) return false;
        if (current_.n) return true;
        if (!session.speaker(current_)) return false;
        padded_ = (current_.n + audioDmaSamples - 1) / audioDmaSamples * audioDmaSamples;
        std::fill(current_.pcm + current_.n, current_.pcm + padded_, 0);
        return true;
    }

    const uint8_t* readData() const {
        return reinterpret_cast<const uint8_t*>(current_.pcm) + sent_;
    }
    size_t readableBytes() const { return padded_ * sizeof(int16_t) - sent_; }

    // Pass the accepted byte count and a TX completion count sampled after the write.
    void consume(size_t bytes, uint32_t completed) {
        sent_ += bytes;
        if (!readableBytes()) {
            // Estimate one DMA revolution from the completion count after the write.
            pending_.push() = {completed + uint32_t(audioDmaDescriptors), current_.epoch, current_.n};
            current_.n = 0;
            sent_ = padded_ = 0;
        }
    }

private:
    struct Pending { uint32_t fence; uint16_t epoch, n; };
    Ring<Pending, audioDmaDescriptors> pending_;
    Pending oldest_{};
    Speaker current_{};
    uint32_t serial_ = 0;
    size_t sent_ = 0, padded_ = 0;
};

} // namespace vfs
