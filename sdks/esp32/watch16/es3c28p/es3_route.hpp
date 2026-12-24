#pragma once
#include <algorithm>
#include <array>
#include <cmath>
#include <cstdint>

namespace voice_board::probe {
// 42.7 ms period, longer than twice the measured search window. The TX phase
// identifies the DAC channel; only the microphone-to-reference lag sets alignment.
constexpr unsigned period=1024, count=1024;
constexpr int radius=120;
constexpr auto tone=[] {
    std::array<int16_t,period> data{};
    uint32_t seed=13;
    int state=0;
    for (auto& sample:data) {
        seed=1664525u*seed+1013904223u;
        state=(state+int(seed>>20)-2048)/2;
        sample=int16_t(3*state);
    }
    return data;
}();

struct Stats {
    uint64_t power=0;
    unsigned peak=0, clipped=0, samples=0;
    void add(int s) {
        power+=uint32_t(s*s);
        peak=std::max(peak,unsigned(std::abs(s)));
        clipped+=s==-32768 || s==32767;
        ++samples;
    }
    void add(const int16_t* src,unsigned n) { for (unsigned i=0;i<n;++i) add(src[i]); }
    unsigned rms() const { return samples ? unsigned(std::sqrt(double(power)/samples)+0.5) : 0; }
};
// 1 kHz RMS in independent 10 ms windows. For bench timing only; this is
// never used for VAD. Keep totals, not the microphone samples.
struct Marker {
    unsigned peak=0,windows=0;
    uint64_t energy=0;
    int firstMs=-1;
    void add(const int16_t* input) {
        static constexpr int sine[]={0,49,91,118,128,118,91,49,0,-49,-91,-118,-128,-118,-91,-49};
        int i=0,q=0;
        for (int k=0;k<160;++k) {
            i+=input[k]*sine[k%16];
            q+=input[k]*sine[(k+4)%16];
        }
        const auto power=uint64_t(2*(int64_t(i)*i+int64_t(q)*q))/(160*128*160*128);
        const auto rms=unsigned(std::sqrt(double(power))+0.5);
        if (firstMs<0 && rms>=60) firstMs=int(windows)*10;
        peak=std::max(peak,rms);
        energy+=power;
        ++windows;
    }
    unsigned rms() const { return windows ? unsigned(std::sqrt(double(energy)/windows)+0.5) : 0; }
};
struct Result {
    Stats mic, ref;
    int lead=0, similarity=0, txSimilarity=0;
    int second=0,secondScore=0;
    bool valid=false,positive=false,secondPositive=false;
};
struct Trial {
    int16_t m[count]{},r[count]{};
    Result measure() const {
        Result out{};
        out.mic.add(m,count);
        out.ref.add(r,count);
        if (out.mic.clipped || out.ref.clipped || out.mic.rms()<5 || out.ref.rms()<5) return out;
        int64_t sumM=0,sumR=0,sumTx=0;
        Stats source;
        for (unsigned i=0;i<count;++i) {
            sumM+=m[i]; sumR+=r[i]; sumTx+=tone[i]; source.add(tone[i]);
        }
        const auto ac=[](const Stats& x,int64_t sum) {
            return double(x.power)-double(sum)*sum/count;
        };
        const double mr=std::sqrt(ac(out.mic,sumM)*ac(out.ref,sumR));
        const double tr=std::sqrt(ac(source,sumTx)*ac(out.ref,sumR));
        if (!(mr>0 && tr>0)) return out;
        int64_t tx=0;
        for (unsigned phase=0;phase<period;++phase) {
            int64_t dot=0;
            for (unsigned i=0;i<count;++i) dot+=tone[(i+phase)%period]*r[i];
            tx=std::max(tx,std::abs(dot-sumTx*sumR/int(count)));
        }
        out.txSimilarity=int(1000*tx/tr);
        std::array<int16_t,2*radius+1> score{};
        int64_t peak=0;
        for (int d=-radius;d<=radius;++d) {
            int64_t dot=0;
            for (unsigned i=0;i<count;++i) dot+=m[(i+period+d)%period]*r[i];
            dot-=sumM*sumR/int(count);
            score[d+radius]=int16_t(1000*dot/mr);
            dot=std::abs(dot);
            if (dot>peak) {
                peak=dot;
                out.lead=d;
            }
        }
        out.similarity=int(1000*peak/mr);
        out.positive=score[out.lead+radius]>0;
        for (int d=1-radius;d<radius;++d) {
            const int i=d+radius;
            const int s=std::abs(score[i]);
            if (std::abs(d-out.lead)<=3 || s<=out.secondScore ||
                s<=std::abs(score[i-1]) || s<=std::abs(score[i+1])) continue;
            out.second=d;
            out.secondScore=s;
            out.secondPositive=score[i]>0;
        }
        // Screening for this controlled, low-level bench signal only. Not an
        // AEC acceptance threshold or a persistent authorization for calls.
        out.valid=out.txSimilarity>=800 && out.similarity>=180 && std::abs(out.lead)<radius;
        return out;
    }
};
inline bool stable(Result a,Result b,Result c) {
    return a.valid && b.valid && c.valid &&
        std::max({a.lead,b.lead,c.lead})-std::min({a.lead,b.lead,c.lead})<=3;
}
// Require the same two distinct, strong, signed peaks in every window if
// the dominant arrival changes. A drifting single peak must still fail.
inline bool selectLead(const Result& a,const Result& b,const Result& c,int& lead) {
    if (stable(a,b,c)) {
        lead=a.lead+b.lead+c.lead-std::min({a.lead,b.lead,c.lead})-std::max({a.lead,b.lead,c.lead});
        return true;
    }
    for (const Result* r:{&a,&b,&c}) {
        if (!r->valid || r->secondScore<180 || 10*r->secondScore<9*r->similarity) return false;
        const bool forward=r->lead==a.lead && r->second==a.second &&
                           r->positive==a.positive && r->secondPositive==a.secondPositive;
        const bool swapped=r->lead==a.second && r->second==a.lead &&
                           r->positive==a.secondPositive && r->secondPositive==a.positive;
        if (!forward && !swapped) return false;
    }
    lead=std::min(a.lead,a.second);
    return true;
}
} // namespace voice_board::probe
