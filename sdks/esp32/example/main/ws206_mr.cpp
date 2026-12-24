#include "ws206_mr.hpp"
#include <cstdlib>
#include <cstring>

namespace voice_board {
using vfs::afe::Block;
static_assert(Bus206::rate==24000 && Bus206::block==120 && Block::capacity==160);

bool Mr206::referenceVerified() const {
    return route_.firstFrameUs && route_.routeVerified &&
           route_.refLead24>=-int(frame) && route_.refLead24<=int(frame) &&
           route_.routeVerified();
}

void Mr206::clearRx() {
    anchored_=false;
    next_=primed_=cursor_=used_=pending_=0;
    std::memset(raw_,0,sizeof(raw_));
    std::memset(delay_,0,sizeof(delay_));
    std::memset(mic_,0,sizeof(mic_));
    std::memset(ref_,0,sizeof(ref_));
    std::memset(mic16_,0,sizeof(mic16_));
    std::memset(ref16_,0,sizeof(ref16_));
    micFilter_=refFilter_=vfs::Converter{};
}

bool Mr206::capture(bool enable) {
    if (enable && !referenceVerified()) {
        if (listening_) shutdown();
        return false;
    }
    if (enable==listening_) return true;
    clearRx();
    if (!bus_.capture(enable)) {
        bus_.shutdown();
        open_=listening_=false;
        return false;
    }
    open_=true;
    listening_=enable;
    return true;
}

bool Mr206::anchor() {
    uint64_t us;
    if (!route_.firstFrameUs(us)) return false;
    // When R leads by k, pair M[k] with R[0]. When M leads, M[0] is
    // retained until R[k]. Both converters have 16 input samples of
    // FIR delay. Round only after mapping the compensated instant to 16 kHz.
    const auto micStart=us*24+uint64_t(std::max(0,route_.refLead24))*1000;
    if (micStart<16000) return false;
    next_=(micStart-16000)/1500;
    anchored_=true;
    return true;
}

void Mr206::pair(int16_t mic,int16_t ref) {
    if (route_.refLead24) {
        auto& earlier=route_.refLead24>0 ? ref : mic;
        const auto lag=size_t(std::abs(route_.refLead24));
        if (primed_<lag) {
            delay_[primed_++]=earlier;
            return;
        }
        std::swap(earlier,delay_[cursor_]);
        if (++cursor_==lag) cursor_=0;
    }
    mic_[used_]=mic;
    ref_[used_]=ref;
    if (++used_==frame) {
        micFilter_.convert(mic_,mic16_);
        refFilter_.convert(ref_,ref16_);
        used_=0;
        pending_=converted;
    }
}

int Mr206::read(Block& dst) {
    if (!listening_) return 0;
    if (!referenceVerified()) {
        shutdown();
        return -2;
    }
    const int n=bus_.read(raw_,Bus206::block);
    if (n<0 || n>int(Bus206::block) || (n && !anchored_ && !anchor())) {
        if (!capture(false)) return -2;
        return n==-1 ? -1 : -2;
    }
    // Board adapter normalizes slots: ES8311 ADC/DAC stereo or ES7210 TDM.
    // Drain 160 pairs per poll while ingesting up to 120 raw frames.
    for (int i=0;i<n;i++) pair(raw_[i].mic1,raw_[i].reference);
    if (!pending_) return 0;
    dst.micFirst=dst.refFirst=next_;
    std::copy_n(mic16_+converted-pending_,Block::capacity,dst.mic);
    std::copy_n(ref16_+converted-pending_,Block::capacity,dst.ref);
    pending_-=Block::capacity;
    next_+=Block::capacity;
    return Block::capacity;
}

bool Mr206::startPlayback() {
    if (open_) return true;
    if (!bus_.capture(false)) {
        bus_.shutdown();
        return false;
    }
    open_=true;
    return true;
}

int Mr206::write(const uint8_t* pcm,size_t bytes) {
    if (bytes%sizeof(int16_t) || (!pcm && bytes)) return -1;
    if (!bytes) return 0;
    if (!startPlayback()) return -1;
    const size_t count=std::min(bytes/sizeof(int16_t),Bus206::block);
    for (size_t i=0;i<count;++i) {
        int16_t sample;
        std::memcpy(&sample,pcm+sizeof(sample)*i,sizeof(sample));
        stereo_[i]={sample,sample};
    }
    const int n=bus_.write(stereo_,count);
    return n<0 || n>int(count) ? -1 : int(size_t(n)*sizeof(int16_t));
}

bool Mr206::flushOutput() {
    std::memset(stereo_,0,sizeof(stereo_));
    return startPlayback() && bus_.flushOutput();
}

void Mr206::shutdown() {
    clearRx();
    std::memset(stereo_,0,sizeof(stereo_));
    if (open_) bus_.shutdown();
    open_=listening_=false;
}
} // namespace voice_board
