#include "es3_route.hpp"
#include "es3_audio.hpp"
#include <algorithm>
#include <cassert>
#include <cstdio>
using namespace voice_board::probe;
// Inject a known post-NS signal into the same adapter used by the call and bench.
struct Frames final : vfs::afe::Backend {
    bool reset() override { return true; }
    void close() override {}
    vfs::afe::Format format() const override {return {256,2,16000};}
    bool echo(const int16_t*,int16_t*) override {return false;}
    void denoise(int16_t* src,int16_t* out) override {
        std::copy_n(src,320,out);
    }
};
int main() {
    Frames frames;
    voice_board::Es3Uplink uplink{frames};
    int16_t src[320]{},out[320]{};
    int prior=-32768;
    for (int start=-32768;start<32768;start+=320) {
        for (int i=0;i<320;++i) src[i]=int16_t(std::min(32767,start+i));
        uplink.denoise(src,out);
        for (int i=0;i<320;++i) {
            assert(out[i]>=prior && std::abs(int(out[i]))<30000);
            if (std::abs(int(src[i]))<=6000) assert(std::abs(2*int(out[i])-5*int(src[i]))<=1);
            prior=out[i];
        }
    }
    // Same input from the first sample, no trailing response to a loud frame.
    std::fill_n(src,320,0);
    src[0]=214; src[1]=-214; src[2]=74; src[3]=-74;
    uplink.denoise(src,out);
    assert(out[0]==535 && out[1]==-535 && out[2]==185 && out[3]==-185);
    assert(std::all_of(out+4,out+320,[](int v){return !v;}));
    std::puts("PASS ES3 post-NS monotone full int16 range, headroom, first sample and silence");
    // Residual hum is amplified too. Bound the case observed in the lab
    // and exercise a louder counterexample instead of assuming a noise gate.
    for (int amplitude:{180,380}) {
        for (int i=0;i<320;++i)
            src[i]=int16_t(std::lround(amplitude*std::sin(i*2*3.141592653589793*60/16000)));
        uplink.denoise(src,out);
        Stats before,after;
        before.add(src,320);
        after.add(out,320);
        assert(before.rms()<500 && (after.rms()>=500)==(amplitude==380));
    }
    // A 1 kHz marker from an independent loudspeaker, sampled at 16 kHz.
    int16_t fixture[160]{};
    Marker tag;
    tag.add(fixture);
    for (int i=0;i<160;++i) fixture[i]=int16_t(std::lround(1000*std::cos(i*3.141592653589793/8)));
    tag.add(fixture);
    assert(tag.peak>=704 && tag.peak<=710 && tag.firstMs==10);
    for (int amplitude:{400,12000}) {
        for (int i=0;i<320;++i)
            src[i]=int16_t(std::lround(amplitude*std::cos(i*3.141592653589793/8)));
        uplink.denoise(src,out);
        Marker pre,post;
        pre.add(src);
        post.add(out);
        assert(pre.firstMs==0 && post.firstMs==0);
        if (amplitude==400) assert(std::abs(2*int(post.rms())-5*int(pre.rms()))<6);
        else assert(post.rms()>pre.rms() && 2*post.rms()<5*pre.rms());
    }
    Marker other;
    for (int i=0;i<160;++i) fixture[i]=int16_t(std::lround(1200*std::cos(i*3.141592653589793/4)));
    other.add(fixture);
    assert(other.peak<=1 && other.firstMs==-1);
    for (auto& x:fixture) x=-32768;
    other.add(fixture);
    assert(other.peak==0);
    std::puts("PASS ES3 1 kHz marker, empty/adjacent/DC and 10 ms onset");
    Trial t{};
    assert(!t.measure().valid);
    for (int lag : {-12,0,33,74}) {
        for (unsigned i=0; i<count; ++i) {
            t.r[i]=tone[(i+777)%period]/4;
            t.m[i]=tone[(i+777-lag)%period]/13+41;
        }
        auto r=t.measure();
        assert(r.valid && r.lead==lag && r.txSimilarity>990 && r.similarity>990);
        auto weak=r;
        weak.lead+=6;
        assert(stable(r,r,r) && !stable(r,weak,r));
    }
    t.m[11]=32767;
    assert(!t.measure().valid);
    for (unsigned i=0;i<count;++i) t.r[i]=t.m[i]=int16_t(i%17*101);
    assert(!t.measure().valid);
    for (unsigned i=0;i<count;++i) {
        t.r[i]=tone[i%period];
        t.m[i]=tone[(i+period-radius)%period];
    }
    assert(!t.measure().valid);
    // Two persistent arrivals can exchange amplitude rank; a moving single
    // arrival, a changed second path or a polarity reversal is not equivalent.
    auto window=[&](int a,int b,int k,int j) {
        for (unsigned i=0;i<count;++i) {
            t.r[i]=tone[i];
            t.m[i]=int16_t((k*tone[(i+period-a)%period]+j*tone[(i+period-b)%period])/1000);
        }
        return t.measure();
    };
    int lead=0;
    auto early=window(44,51,104,100);
    auto late=window(44,51,100,104);
    assert(early.lead==44 && late.lead==51);
    assert(selectLead(early,late,late,lead) && lead==44);
    assert(selectLead(late,early,early,lead) && lead==44);
    assert(!selectLead(early,late,window(44,52,100,104),lead));
    assert(!selectLead(early,late,window(44,51,-100,-104),lead));
    assert(!selectLead(early,late,window(44,51,30,100),lead));
    assert(!selectLead(early,late,window(44,51,0,104),lead));
    assert(!selectLead(window(44,0,100,0),window(51,0,100,0),window(51,0,100,0),lead));
    assert(selectLead(window(44,0,100,0),window(45,0,100,0),window(43,0,100,0),lead) && lead==44);
    std::puts("PASS ES3 stable pair rank swap, inconsistent paths, sign and drift");
    std::puts("PASS ES3 measured digital reference, both lag signs, clipping, silent/foreign input, drift and boundary");
}
