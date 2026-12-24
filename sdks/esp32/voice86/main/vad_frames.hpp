#pragma once
#include <algorithm>
#include <cstdint>
#include <cstring>
#include <mutex>

namespace voice86 {
// TLS can delay the observer by several 32 ms hops. If the bounded
// observation queue overflows, invalidate the partial command and the
// in-flight result without touching the live audio path.
class VadInbox {
    using Guard=std::lock_guard<std::mutex>;
public:
    static constexpr unsigned capacity=24;
    struct Hop {
        alignas(16) int16_t samples[1024];
        unsigned count=0;
        uint32_t epoch=0;
        bool clean=false;
    };
    struct Storage { Hop fifo[capacity]{}; };
    void bind(Storage& storage) { storage_=&storage; }
    void reset() {
        Guard g(lock_);
        discard();
    }
    unsigned push(const int16_t* data, unsigned count) {
        Guard g(lock_);
        unsigned dropped=0;
        if (used_==capacity) {
            dropped=used_;
            discard();
        }
        auto& hop=storage_->fifo[(head_+used_)%capacity];
        ++used_;
        hop.count=count;
        std::copy_n(data,count,hop.samples);
        return dropped;
    }
    bool take(Hop& out) {
        Guard g(lock_);
        if (!used_ && !clean_) return false;
        if (used_) {
            auto& slot=storage_->fifo[head_];
            out=slot;
            slot={};
            head_=(head_+1)%capacity;
            --used_;
        } else out={};
        out.epoch=epoch_;
        out.clean=clean_;
        clean_=false;
        return true;
    }
    template<class Publish> void commit(const Hop& hop, Publish publish) {
        Guard g(lock_);
        if (hop.epoch==epoch_) publish();
    }
private:
    void discard() {
        while (used_) {
            storage_->fifo[head_]={};
            head_=(head_+1)%capacity;
            --used_;
        }
        ++epoch_;
        clean_=true;
    }
    std::mutex lock_;
    Storage* storage_=nullptr;
    unsigned head_=0, used_=0;
    uint32_t epoch_=0;
    bool clean_=false;
};
// Only the local command observer uses this window. Preserve the onset
// preceding VADNet and let MultiNet finish after the last voiced hop.
class CommandAudio {
    static constexpr unsigned lookback=240*16, hangover=640*16;
    alignas(16) int16_t history_[lookback]{};
    unsigned size_=0, remaining_=0;
public:
    void clear() {
        size_=remaining_=0;
        std::memset(history_,0,sizeof history_);
    }
    template<class Submit>
    bool push(const int16_t* pcm,unsigned n,bool speech,Submit submit) {
        if (!remaining_ && !speech) {
            const unsigned keep=std::min(size_,lookback-n);
            std::memmove(history_,history_+size_-keep,keep*sizeof(int16_t));
            std::copy_n(pcm,n,history_+keep);
            size_=keep+n;
            return false;
        }
        if (size_) {
            submit(history_,size_);
            clear();
        }
        submit(pcm,n);
        if (speech) remaining_=hangover;
        else remaining_-=std::min(n,remaining_);
        return remaining_==0;
    }
};

// VADNet owns its hop size. WSS always gets the complete, untouched NS output.
class VadFrames {
    alignas(16) int16_t samples_[1024]{};
    unsigned used_=0, hop_=0;
public:
    bool reset(unsigned hop) {
        used_=hop_=0;
        std::memset(samples_,0,sizeof samples_);
        if (!hop || hop>1024) return false;
        hop_=hop;
        return true;
    }

    template<class Detect>
    void feed(const int16_t* pcm, unsigned remaining, Detect detect) {
        while (hop_ && remaining) {
            unsigned n=std::min(hop_-used_,remaining);
            std::memcpy(samples_+used_,pcm,n*sizeof(*pcm));
            pcm+=n;
            remaining-=n;
            used_+=n;
            if (used_==hop_) {
                detect(samples_);
                used_=0;
            }
        }
    }
};
}
