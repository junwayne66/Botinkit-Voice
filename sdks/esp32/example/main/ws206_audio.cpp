#include "ws206_audio.hpp"
#include <cstring>

namespace voice_board {
static_assert(sizeof(Bus206::Input)==8 && sizeof(Bus206::Output)==4);

bool Audio206::service(vfs::Session& session, uint32_t ms) {
    if (session.state()!=vfs::State::Active) {
        shutdown();
        return true;
    }
    if (!active_ || rx_.enabled()!=session.capturing()) {
        active_=true;
        if (!bus_.capture(session.capturing())) {
            shutdown();
            return false;
        }
        rx_.setEnabled(session.capturing());
    }
    if (tx_.sync(session) && !bus_.flushOutput()) return false;
    if (rx_.enabled()) {
        const int capacity=std::min(Bus206::block,rx_.writableBytes()/sizeof(int16_t));
        const int n=bus_.read(input_,capacity);
        if (n < -1 || n>capacity) return false;
        if (n==-1) {
            rx_.gap(session,ms);
            if (!bus_.capture(false) || !bus_.capture(true)) {
                shutdown();
                return false;
            }
        } else {
            if (n>0 && observer_) observer_(input_,size_t(n),observerContext_);
            // Factory serial order is MIC1, reference, MIC2, unused. No AEC claim.
            auto* dst=rx_.writeData();
            for (int i=0;i<n;i++) {
                const int16_t sample=(int32_t(input_[i].mic1)+input_[i].mic2)/2;
                std::memcpy(dst+i*sizeof(sample),&sample,sizeof(sample));
            }
            rx_.commit(session,n*sizeof(int16_t),ms);
        }
    }
    tx_.drain(session,bus_.completedBlocks(),ms);
    if (!tx_.prepare(session)) return true;
    const int count=std::min(Bus206::block,tx_.readableBytes()/sizeof(int16_t));
    for (int i=0;i<count;i++) {
        int16_t sample;
        std::memcpy(&sample,tx_.readData()+i*sizeof(sample),sizeof(sample));
        output_[i]={sample,sample};
    }
    const int sent=bus_.write(output_,count);
    if (sent<0 || sent>count) return false;
    tx_.consume(sent*sizeof(int16_t),bus_.completedBlocks());
    return true;
}

void Audio206::shutdown() {
    if (!active_) return;
    active_=false;
    bus_.shutdown();
    rx_.setEnabled(false);
    tx_=vfs::PlaybackStream{};
}
} // namespace voice_board
