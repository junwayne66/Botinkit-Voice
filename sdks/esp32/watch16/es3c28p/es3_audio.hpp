#pragma once
#include "ws206_audio.hpp"
#include "afe_pipeline.hpp"

namespace voice_board {
// Keep the raw microphone and aligned reference unchanged. The S3 board's
// weak near end needs level *after* NS. A smooth knee preserves loud peaks
// without an AGC start-up window, lookahead, or state crossing mute.
class Es3Uplink final : public vfs::afe::Backend {
public:
    explicit Es3Uplink(vfs::afe::Backend& sr):sr_(sr) {}
    bool reset() override { return sr_.reset(); }
    void close() override { sr_.close(); }
    vfs::afe::Format format() const override { return sr_.format(); }
    bool echo(const int16_t* mr,int16_t* out) override { return sr_.echo(mr,out); }
    void denoise(int16_t* mono,int16_t* out) override {
        sr_.denoise(mono,out);
        constexpr int knee=16384;
        for (size_t i=0;i<vfs::afe::Pipeline::frame;++i) {
            const int x=out[i];
            int level=(5*(x<0 ? -x : x)+1)/2;
            if (level>knee) level=knee+knee*(level-knee)/level;
            out[i]=int16_t(x<0 ? -level : level);
        }
    }
private:
    vfs::afe::Backend& sr_;
};

struct Es3InputPath {
    int power,mic,scale,ramp,osr,reference;
};
Es3InputPath es3InputPath();
Bus206* es3AudioBus();
bool es3FirstFrame(uint64_t& us);
}
