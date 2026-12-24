#include "bench.hpp"
#include <array>
#include <cassert>
#include <cstdio>
#include <cstdlib>

namespace {
using namespace voice_board;

void counters() {
    Bench b;
    Bus206::Input in[]={{-32768,10,32767,0},{32767,-20,-10,-32768},{1,100,0,-32768}};
    b.push(in,1);
    b.push(in+1,2);
    assert(b.frames==3 && b.slots[0].peak==32768 && b.slots[0].clipped==2);
    assert(b.slots[0].energy==uint64_t{32768}*32768+uint64_t{32767}*32767+1);
    assert(b.slots[1].peak==100 && b.slots[1].energy==10500 && !b.slots[1].clipped);
    assert(b.slots[2].peak==32767 && b.slots[2].clipped==1);
    assert(b.slots[3].peak==32768 && b.slots[3].clipped==2 && b.slots[3].energy==(uint64_t{1}<<31));
    Bus206::Input rails[Bus206::block];
    std::fill_n(rails,Bus206::block,Bus206::Input{-32768,32767,1,-1});
    for (unsigned i=0;i<400;++i) b.push(rails,Bus206::block);
    assert(b.slots[0].energy>uint64_t{48000}*32768*32768 && b.slots[0].clipped==48002);
    int lag=111;
    assert(!b.estimate(lag) && lag==111);
}

constexpr size_t frames=Bench::toneFrames+1200;
using Signal=std::array<Bus206::Output,frames>;

void sweep() {
    Bench whole, split;
    Signal a{}, b{};
    whole.render(a.data(),frames);
    for (size_t i=0;i<frames;) {
        size_t n=std::min(size_t(79),frames-i);
        split.render(b.data()+i,n);
        i+=n;
    }
    int peak=0, early=0, late=0;
    for (size_t i=0;i<frames;++i) {
        const int s=a[i].left;
        assert(s==a[i].right && s==b[i].left && s==b[i].right);
        peak=std::max(peak,std::abs(s));
        if (i<30 || i+30>=Bench::toneFrames) assert(std::abs(s)<13);
        if (i>=Bench::toneFrames) assert(s==0);
        if (i && a[i-1].left<=0 && s>0) {
            if (i<2400) ++early;
            if (i>7200) ++late;
        }
    }
    assert(peak>=950 && peak<=1024 && late>early*2);
    std::printf("Sweep: %zu frames, peak=%d, rising crossings first/last 100 ms=%d/%d\n",
                size_t(Bench::toneFrames),peak,early,late);
}

enum class Case { Echo, Boundary, NoRender, Silent, Weak, Clipped, Noise, Periodic, DC, Impulse, Ambiguous };

void response(int lead, Case kind) {
    Bench b;
    Signal signal{};
    if (kind==Case::NoRender) Bench{}.render(signal.data(),frames);
    else b.render(signal.data(),frames);
    std::array<Bus206::Input,frames> in{};
    uint32_t noise=17;
    for (size_t i=0;i<frames;++i) {
        auto at=[&](int delta) { return signal[size_t(int(i)-delta)].left; };
        if (i<300 || i+300>=frames) continue;
        int m=at(150+lead)/2, r=at(150);
        switch (kind) {
        case Case::Echo: case Case::Boundary: case Case::NoRender: break;
        case Case::Silent: r=0; break;
        case Case::Weak: m/=512; break;
        case Case::Clipped: if (i==500) m=32767; break;
        case Case::Noise: noise=noise*1664525u+1013904223u; m+=int(noise>>20)-2048; break;
        case Case::Periodic: m=r=i%24<12 ? 512 : -512; break;
        case Case::DC: m=r=12000; break;
        case Case::Impulse: m=r=i==1000 ? 30000 : 0; break;
        case Case::Ambiguous: m+=at(210)/2; break;
        }
        in[i]={int16_t(m),int16_t(r),101,1};
    }
    for (size_t i=0;i<frames;) {
        const size_t n=std::min(size_t(113),frames-i);
        b.push(in.data()+i,n);
        i+=n;
    }
    const Bus206::Input silence[Bus206::block]{};
    while (b.frames<2*Bus206::rate) b.push(silence,Bus206::block);
    assert(b.frames==48000);
    int estimate=-999;
    const bool ok=b.estimate(estimate);
    if (kind==Case::Echo) {
        assert(ok && std::abs(estimate-lead)<=1);
        std::printf("Synthetic lead %d -> %d frames\n",lead,estimate);
    } else assert(!ok && estimate==-999);
}
} // namespace

int main() {
    counters();
    sweep();
    for (int lag:{-60,-17,0,19,36,84}) response(lag,Case::Echo);
    response(120,Case::Boundary);
    response(-120,Case::Boundary);
    for (Case kind:{Case::NoRender,Case::Silent,Case::Weak,Case::Clipped,Case::Noise,Case::Periodic,Case::DC,Case::Impulse,Case::Ambiguous})
        response(6,kind);
    std::printf("11 negative cases rejected. watch16 bench synthetic PASS, object %zu B\n",sizeof(voice_board::Bench));
}
