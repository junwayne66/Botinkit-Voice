#include "duplex.hpp"
#include <cmath>
#include <algorithm>

namespace voice86 {
static_assert(frames==vfs::audioDmaSamples && vfs::audioDmaDescriptors==hardwarePages+queuedPages);

// Only compensate the B5.7P uplink after AEC/NS. Above the knee leave
// headroom for close speech without wrapping or flattening large samples.
int16_t nearSample(int16_t sample) {
    const int x=std::abs(int(sample));
    const int level=x<=4096 ? x*4 : 16384+(x-4096)*4/7;
    return int16_t(sample<0 ? -level : level);
}

void Bus::listen(bool enable) {
    next_=std::max(tx_,rx_);
    recording_=enable;
    // At most one EOF is pending across the two interrupt callbacks.
    // Pair equal descriptor ordinals and skip the unpaired one at the edge.
    fault_=enable && next_-std::min(tx_,rx_)>1;
    lastUs_=lastTx_=0;
}

void Bus::available(int epoch,unsigned samples,bool complete) {
    complete_=complete;
    if (epoch!=source_) {
        source_=epoch;
        pages_=late_=0;
        edge_=0;
        starved_=false;
    }
    offered_=(samples+frames-1)/frames;
}

bool Bus::queue(const int16_t* pcm,int epoch,int percent) {
    if (fault_ || output_.full()) return false;
    auto& block=output_.push();
    // A hard 6000 ceiling also bounds the 10 ms RMS below the board limit.
    block.tag={epoch,0,0};
    for (int i=0;i<frames;i++) {
        const int scale=percent==gain_ ? percent : gain_+(percent-gain_)*(i+1)/frames;
        const int value=int(pcm[i])*scale/100;
        block.pcm[i]=std::clamp(value,-6000,6000);
        block.tag.limited+=block.pcm[i]!=value;
    }
    gain_=percent;
    return true;
}

void Bus::sent(int32_t* stereo, uint64_t endUs) {
    const auto seq=tx_++;
    const auto delta=endUs-lastTx_;
    if (recording_ && (tx_>rx_+1 || (seq>=next_ && seq-next_>=depth) ||
                      (lastTx_ && (delta<2500 || delta>7500)))) fault_=true;
    lastTx_=endUs;
    auto& completed=sent_[seq%hardwarePages];
    if (completed.epoch>=0) {
        if (completed.epoch!=render_.epoch) render_={completed.epoch,seq};
        else {
            render_.empty+=seq-render_.last-1;
            render_.late+=completed.late;
        }
        render_.last=seq;
        ++render_.pages;
        render_.limited+=completed.limited;
    }
    auto* ref=ready() && seq>=next_ ? history_[seq%depth].r : nullptr;
    const auto* page=!fault_ && output_.size() ? &output_.pop() : nullptr;
    completed=page ? page->tag : Tag{};
    // Count missed refill deadlines only if the owner had decoded more PCM.
    // Leading and trailing idle clocks do not qualify as gaps in a response.
    if (source_>=0 && completed.epoch==source_) {
        completed.late=late_;
        ++pages_;
        late_=0;
    } else if (!page && pages_ && pages_<offered_) ++late_;
    for (int i=0;i<frames;i++) {
        if (ref) ref[i]=int16_t(stereo[2*i]>>16);
        stereo[2*i]=stereo[2*i+1]=page ? int32_t(page->pcm[i])*65536 : 0;
    }
    // Smooth only a starvation boundary. The empty slot still has no media
    // tag and consumes no credit. Its actual output returns as R at EOF.
    constexpr int edgeSamples=24; // 1 ms at 24 kHz
    static_assert(frames>=edgeSamples);
    if (source_>=0 && page && completed.epoch==source_) {
        if (starved_) {
            for (int i=0;i<edgeSamples;++i)
                stereo[2*i]=stereo[2*i+1]=int(page->pcm[i])*(i+1)/edgeSamples*65536;
        }
        edge_=page->pcm[frames-1];
        starved_=false;
    } else if (page) {
        edge_=0;
        starved_=false;
    } else if (source_>=0 && !fault_ && pages_ && (!complete_ || pages_<offered_)) {
        if (!starved_ && edge_) {
            for (int i=0;i<edgeSamples;++i)
                stereo[2*i]=stereo[2*i+1]=int(edge_)*(edgeSamples-1-i)/edgeSamples*65536;
        }
        starved_=true;
    }
}

void Bus::received(const int32_t* stereo, uint64_t endUs) {
    const auto seq=rx_++;
    if (!ready() || seq<next_) return;
    const auto delta=endUs-lastUs_;
    if (rx_>tx_+1 || seq-next_>=depth || (lastUs_ && (delta<2500 || delta>7500))) {
        fault_=true;
        return;
    }
    auto& p=history_[seq%depth];
    p.endUs=lastUs_=endUs;
    for (int i=0;i<frames;i++) p.m[i]=int16_t(stereo[2*i]>>16);
}

int Bus::take(Pair& p) {
    if (fault_) return -1;
    if (!recording_ || next_>=std::min(tx_,rx_)) return 0;
    p=history_[next_++%depth];
    return 1;
}

void Probe::fill(int page, int16_t* pcm) const {
    if (initial_.a.lag>=0) page+=blocks;
    uint32_t code=0x6a09e667u+uint32_t(page)*0x9e3779b9u;
    for (int i=0;i<frames;i+=2) {
        code^=code<<13;
        code^=code>>17;
        code^=code<<5;
        // Hold each chip for two samples to favour the speaker passband.
        pcm[i]=pcm[i+1]=page%8>=4 ? 0 : ((code&1) ? -1500 : 1500);
    }
}

bool Probe::append(const Pair& p) {
    if (!pages_ && std::all_of(p.r,p.r+frames,[](int16_t s){return s==0;})) return false;
    if (pages_>=blocks) return true;
    std::copy_n(p.r,frames,r_+pages_*frames);
    std::copy_n(p.m,frames,m_+pages_*frames);
    return ++pages_==blocks;
}

Probe::Match Probe::match(int start, Peak& result) const {
    constexpr int count=4*frames;
    float scores[240]{}, best=0, second=0;
    result={};
    int64_t rr=0, sumR=0;
    for (int i=start;i<start+count;i++) {
        const int r=r_[i];
        sumR+=r;
        rr+=r*r;
    }
    rr=rr*count-sumR*sumR;
    result.ref=int(std::sqrt(float(rr))/count);
    if (!rr) return Match::Invalid;
    for (int lag=0;lag<240;lag++) {
        int64_t dot=0, mm=0, sumM=0;
        for (int i=start;i<start+count;i++) {
            const int m=m_[i+lag], r=r_[i];
            sumM+=m;
            dot+=m*r;
            mm+=m*m;
        }
        // Centre both windows before normalisation. DC is not echo energy.
        dot=dot*count-sumM*sumR;
        mm=mm*count-sumM*sumM;
        if (!mm) continue;
        const float rho=float(dot)/std::sqrt(float(mm)*float(rr));
        scores[lag]=std::abs(rho);
        if (scores[lag]<=best) continue;
        best=scores[lag];
        result={lag,int(1000*rho),0,int(sumM/count),int(std::sqrt(float(mm))/count),result.ref};
    }
    // A band-limited acoustic impulse can straddle several adjacent taps.
    // A distinct, similarly strong arrival still disqualifies the route.
    for (int lag=0;lag<240;lag++) {
        if (std::abs(lag-result.lag)<=4 || scores[lag]<=second) continue;
        second=scores[lag];
        result.rivalLag=lag;
    }
    result.rival=int(1000*second);
    if (result.rms<16 || best<0.35f) return Match::Invalid;
    return second<0.90f*best ? Match::Clear : Match::Ambiguous;
}

int Probe::delay(Alignment& result) {
    result={};
    if (pages_!=blocks) return -1;
    const auto first=match(0,result.a), second=match(8*frames,result.b);
    const auto consistent=[](const Peak& a,const Peak& b) {
        return (a.correlation<0)==(b.correlation<0) && std::abs(a.lag-b.lag)<=4;
    };
    if (first==Match::Invalid || second==Match::Invalid || !consistent(result.a,result.b)) return -1;
    if (initial_.a.lag>=0) {
        for (const auto& prior:{initial_.a,initial_.b})
            if (!consistent(result.a,prior) || !consistent(result.b,prior)) return -1;
        if (first!=Match::Clear || second!=Match::Clear) return -1;
    } else if (first!=Match::Clear || second!=Match::Clear) {
        // Aligned but ambiguous peaks permit a fresh pair, never capture.
        initial_=result;
        pages_=0;
        return recheck;
    }
    return (result.a.lag+result.b.lag+1)/2;
}

bool PairedConverter::reset(int delay) {
    if (delay<0 || delay>=240) return false;
    delay_=delay;
    offset_=position_=0;
    pending_=false;
    first_=0;
    std::fill_n(line_,240,0);
    mc_=rc_=vfs::Converter{};
    return true;
}

bool PairedConverter::append(const Pair& pair) {
    for (int i=0;i<frames;i++) {
        m_[offset_]=pair.m[i];
        r_[offset_++]=delay_ ? line_[position_] : pair.r[i];
        line_[position_]=pair.r[i];
        if (++position_>=delay_) position_=0;
    }
    if (offset_<240) return false;
    offset_=0;
    pending_=true;
    // The first complete batch fixes a common 16 kHz timebase. Subsequent
    // samples follow the shared I2S clock, never scheduling jitter.
    first_=first_ ? first_+160 : (pair.endUs>=11000 ? (pair.endUs-11000)*16/1000 : 0);
    return true;
}

int PairedConverter::read(vfs::afe::Block& out) {
    if (!pending_) return 0;
    out.micFirst=out.refFirst=first_;
    mc_.convert10ms(m_,out.mic);
    rc_.convert10ms(r_,out.ref);
    pending_=false;
    return 160;
}
} // namespace voice86
