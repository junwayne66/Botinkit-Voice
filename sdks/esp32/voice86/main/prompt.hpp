#pragma once
#include "local.hpp"
#include <algorithm>
#include "duplex.hpp"
#include <cmath>
#include <cstring>

namespace voice86 {
struct Clip { const uint8_t* pcm=nullptr; size_t bytes=0; bool halfRate=false; };

class Prompt {
    Clip parts_[5]{};
    unsigned count_=0;
    void append(Clip value) {
        parts_[count_++]=value;
        pages_+=int(value.bytes/(value.halfRate ? frames : frames*2));
    }
    int pages_=0, index_=0, hz_=0;
    uint32_t fence_=0;
public:
    void start(Action a, Clip clip) {
        count_=pages_=fence_=0;
        const int notes=a==Action::Hangup ? 1 : (a==Action::Offline ? 2 : 3);
        hz_=a==Action::Ready ? 1100 : (a==Action::AudioError ? 300 : (a==Action::Unavailable ? 880 : 500));
        if (clip.bytes) append(clip);
        else pages_=notes*25;
        if (a==Action::Ready) pages_=16;
        index_=0;
    }
    void speak(PromptId id, int mv, const uint8_t* bank) {
        if (id==PromptId::Ready || !bank) {
            start(Action::Ready,{});
            return;
        }
        // Offsets follow bundle.py CUES. Bank bytes have already been checked
        // against the built-in, page-aligned phrase set by the packaging step.
        enum Word { Maximum=3, Minimum, Louder, Softer, Cell, Point, Volt, Unknown, Local, Zero };
        count_=pages_=index_=fence_=0;
        auto add=[&](int k) {
            uint32_t bounds[2];
            std::memcpy(bounds,bank+4*k,sizeof bounds);
            append({bank+bounds[0],bounds[1]-bounds[0],true});
        };
        switch (id) {
        case PromptId::Local: add(Local); break;
        case PromptId::LocalUnavailable: add(1); add(Local); break;
        case PromptId::Louder: add(Louder); break;
        case PromptId::Softer: add(Softer); break;
        case PromptId::Minimum: add(Minimum); break;
        case PromptId::Maximum: add(Maximum); break;
        case PromptId::Battery:
            if (const int tenths=decivolts(mv)) {
                add(Cell); add(Zero+tenths/10); add(Point); add(Zero+tenths%10); add(Volt);
            } else add(Unknown);
            break;
        default: add(Unknown); break;
        }
    }
    bool next(uint32_t completed,int16_t* pcm) const {
        if (completed<16 || index_==pages_) return false; // 80 ms zero clocks
        if (count_) {
            int page=index_;
            for (unsigned k=0;k<count_;k++) {
                const auto& part=parts_[k];
                const int step=part.halfRate ? frames : frames*2;
                if (page>=int(part.bytes)/step) { page-=int(part.bytes)/step; continue; }
                const auto* data=part.pcm+page*step;
                if (!part.halfRate) std::memcpy(pcm,data,frames*2);
                else {
                    for (int i=0;i<frames;i+=2) {
                        int16_t a,b=0;
                        std::memcpy(&a,data+i,2);
                        if (data+i+2<part.pcm+part.bytes) std::memcpy(&b,data+i+2,2);
                        pcm[i]=a;
                        pcm[i+1]=int16_t((int(a)+b)/2);
                    }
                }
                return true;
            }
            return false;
        }
        for (int i=0;i<frames;i++) {
            const int n=index_%25*frames+i;
            const float env=std::clamp(std::min(n,frames*16-n)/120.f,0.f,1.f);
            pcm[i]=int16_t(1800*env*std::sin(6.2831853f*hz_*n/24000));
        }
        return true;
    }
    void accepted(uint32_t completed) {
        ++index_;
        fence_=completed+vfs::audioDmaDescriptors;
    }
    bool done(uint32_t completed) const { return index_==pages_ && completed>=fence_; }
};
} // namespace voice86
