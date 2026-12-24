#pragma once
#include "afe_audio.hpp"

namespace voice86 {
constexpr int frames=120;
constexpr unsigned hardwarePages=2, queuedPages=2;
int16_t nearSample(int16_t sample);
struct Pair {
    int16_t m[frames]{}, r[frames]{};
    uint64_t endUs=0;
};

// Count valid render pages at EOF. A queued page of digital silence is
// media; incidental zero-fill between two pages of the same track is not.
struct Render {
    int epoch=-1;
    uint32_t first=0, last=0, pages=0, empty=0, limited=0, late=0;
};

// Called under the same short critical section from both I2S callbacks
// and the owner. Two DMA pages plus two queued pages bound the drain fence.
class Bus {
    struct Tag { int epoch=-1; unsigned limited=0, late=0; };
    int source_=-1, gain_=100;
    unsigned pages_=0, offered_=0, late_=0;
    int16_t edge_=0;
    bool complete_=false, starved_=false;
    struct Page { int16_t pcm[frames]; Tag tag; };
    Tag sent_[hardwarePages]{};
    Render render_;
    vfs::Ring<Page,queuedPages> output_;
    static constexpr uint32_t depth=8;
    Pair history_[depth]{};
    uint32_t tx_=0, rx_=0, next_=0;
    uint64_t lastUs_=0, lastTx_=0;
    bool recording_=false, fault_=false;
public:
    void listen(bool);
    bool ready() const { return recording_ && !fault_; }
    uint32_t completed() const { return tx_; }
    const Render& render() const { return render_; }
    void available(int epoch,unsigned samples,bool complete=false);
    bool queue(const int16_t*,int epoch=-1,int percent=100);
    void flush() { output_.clear(); edge_=0; starved_=false; pages_=0; }
    void sent(int32_t* stereo, uint64_t endUs=0);
    void received(const int32_t* stereo, uint64_t endUs);
    int take(Pair&);
};

struct Peak {
    int lag=-1, correlation=0, rival=0, dc=0, rms=0, ref=0, rivalLag=-1;
};
struct Alignment { Peak a, b; };

// Two short coded bursts. Only the echo of what left DMA may qualify a route.
class Probe {
public:
    static constexpr int blocks=16, recheck=-2;
    void fill(int page, int16_t*) const;
    bool append(const Pair&);
    int delay(Alignment& result);
private:
    int16_t m_[blocks*frames]{}, r_[blocks*frames]{};
    int pages_=0;
    Alignment initial_{};
    enum class Match { Invalid, Ambiguous, Clear };
    Match match(int start, Peak& result) const;
};

class PairedConverter {
    int delay_=0, position_=0, offset_=0;
    bool pending_=false;
    int16_t line_[240]{}, m_[240]{}, r_[240]{};
    vfs::Converter mc_, rc_;
    uint64_t first_=0;
public:
    bool reset(int delay);
    bool append(const Pair&);
    int read(vfs::afe::Block&);
};
} // namespace voice86
