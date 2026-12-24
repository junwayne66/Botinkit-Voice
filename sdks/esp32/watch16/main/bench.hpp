#pragma once

#include "ws206_audio.hpp"
#include <cstdlib>

namespace voice_board {

// One instance per uninterrupted local trial. Discard on any DMA gap.
class Bench {
public:
    static_assert(Bus206::rate==24000);
    static constexpr uint32_t toneFrames=9600;
    struct Slot {
        uint32_t peak=0, clipped=0;
        uint64_t energy=0;
    };
    Slot slots[4]{};
    uint32_t frames=0;

    void push(const Bus206::Input* src,size_t n) {
        for (size_t i=0;i<n;++i) {
            const auto& f=src[i];
            const int samples[]={f.mic1,f.reference,f.mic2,f.unused};
            for (int j=0;j<4;++j) {
                const int s=samples[j];
                slots[j].peak=std::max(slots[j].peak,uint32_t(std::abs(s)));
                slots[j].clipped+=s==-32768 || s==32767;
                slots[j].energy+=uint32_t(s*s);
            }
            sumM_+=f.mic1;
            sumR_+=f.reference;
            if (++frames%3==0) correlate();
        }
    }

    // 400 -> 3200 Hz in 400 ms. Integer parabolic sine with 20 ms smoothstep
    // fades, then silence. Retain any unaccepted output for the next write.
    void render(Bus206::Output* dst,size_t n) {
        constexpr uint32_t ramp=Bus206::rate/50;
        constexpr uint64_t cycle=uint64_t{1}<<32;
        constexpr uint32_t increment=cycle*2800/(Bus206::rate*toneFrames);
        for (size_t i=0;i<n;++i) {
            if (rendered_==toneFrames) {
                dst[i]={};
                continue;
            }
            int x=1024-std::abs(int(phase_>>20)-2048);
            int wave=x*(2048-std::abs(x))/1024;
            const auto edge=std::min(rendered_,toneFrames-1-rendered_);
            int t=int(std::min(edge,ramp)*1024/ramp);
            int gain=t*t*(3072-2*t)/(1024*1024);
            int16_t s=int16_t(wave*gain/1024);
            dst[i]={s,s};
            phase_+=uint32_t(cycle*400/Bus206::rate)+increment*rendered_;
            ++rendered_;
        }
    }

    // Coarse 3-frame bins, positive if slot 1 leads slot 0. A hint for a
    // playback-only trial, never calibration or permission to enable AEC.
    bool estimate(int& refLead24) const {
        if (rendered_!=toneFrames || frames<toneFrames || slots[0].clipped || slots[1].clipped ||
            !excited(energyM_,slots[0]) || !excited(energyR_,slots[1])) return false;
        int best=0;
        for (int i=1;i<=2*radius;++i)
            if (std::abs(cross_[i])>std::abs(cross_[best])) best=i;
        if (!best || best==2*radius) return false;
        const double peak=double(std::abs(cross_[best]));
        if (peak*peak<0.60*double(energyM_)*double(energyR_)) return false;
        for (int i=0;i<=2*radius;++i)
            if (std::abs(i-best)>1 && double(std::abs(cross_[i]))>=0.75*peak) return false;
        refLead24=(best-radius)*3;
        return true;
    }

private:
    // Reject quiet channels, isolated transients and DC-only steps.
    static bool excited(uint64_t energy,const Slot& slot) {
        return energy>=uint64_t(toneFrames/3)*8*8 &&
               energy>=uint64_t(slot.peak)*slot.peak*(toneFrames/3)/100;
    }

    // Remove slowly varying DC from 8 kHz group averages. Retain only 5 ms
    // of filtered samples for the two-sided correlation.
    static constexpr int radius=40;
    void correlate() {
        const int m=(sumM_/3-dcM_)/2, r=(sumR_/3-dcR_)/2;
        dcM_+=m/8;
        dcR_+=r/8;
        sumM_=sumR_=0;
        energyM_+=uint32_t(m*m);
        energyR_+=uint32_t(r*r);
        cross_[radius]+=m*r;
        int p=cursor_;
        for (int d=1;d<=radius;++d) {
            if (!p) p=radius;
            --p;
            cross_[radius+d]+=m*ref_[p];
            cross_[radius-d]+=r*mic_[p];
        }
        mic_[cursor_]=int16_t(m);
        ref_[cursor_]=int16_t(r);
        if (++cursor_==radius) cursor_=0;
    }

    uint32_t phase_=uint32_t{1}<<30, rendered_=0;
    int sumM_=0,sumR_=0,dcM_=0,dcR_=0,cursor_=0;
    uint64_t energyM_=0,energyR_=0;
    int64_t cross_[2*radius+1]{};
    int16_t mic_[radius]{},ref_[radius]{};
};

} // namespace voice_board
