#include "ws206_mr.hpp"
#include <array>
#include <cassert>
#include <cstdio>
#include <cstdlib>

namespace {
using namespace voice_board;
using vfs::afe::Block;
bool verified=true, timestampValid=true;
uint64_t dmaFirstUs=1234567;
bool route() { return verified; }
bool first(uint64_t& us) { us=dmaFirstUs; return timestampValid; }

struct Bus final : Bus206 {
    std::array<Input,4*480> frames{};
    Output stereo[block]{};
    size_t position=0, available=0, limit=block, accepted=block;
    bool opened=false, enabled=false;
    int error=0;
    unsigned flushes=0;
    bool callKeyPressed() const override { return false; }
    bool capture(bool enable) override {
        opened=true;
        enabled=enable;
        if (!enable) position=available=0;
        return true;
    }
    int read(Input* dst,size_t capacity) override {
        assert(enabled && capacity<=block);
        if (error) return error;
        size_t n=std::min({capacity,limit,available-position});
        std::copy_n(frames.data()+position,n,dst);
        position+=n;
        return int(n);
    }
    int write(const Output* src,size_t count) override {
        assert(opened && count<=block);
        size_t n=std::min(accepted,count);
        std::copy_n(src,n,stereo);
        return int(n);
    }
    uint32_t completedBlocks() const override { return 47; }
    bool flushOutput() override { assert(opened); ++flushes; return true; }
    void shutdown() override { enabled=opened=false; }
};

void gated() {
    Bus bus;
    Mr206 disabled(bus);
    Block b{};
    assert(!disabled.referenceVerified() && !disabled.capture(true) && !bus.opened);
    Mr206 excessive(bus,{route,first,481});
    assert(!excessive.capture(true) && !bus.opened);
    Mr206 port(bus,{route,first,0});
    assert(port.capture(false) && !bus.opened && port.read(b)==0);
    assert(port.flushOutput() && bus.opened && !bus.enabled);
    int16_t pcm[3]={-32000,1234,32000};
    bus.accepted=2;
    auto bytes=reinterpret_cast<const uint8_t*>(pcm);
    assert(port.write(bytes,5)<0 && port.write(bytes,sizeof(pcm))==4);
    assert(bus.stereo[0].left==-32000 && bus.stereo[0].right==-32000);
    assert(bus.stereo[1].left==1234 && bus.stereo[1].right==1234 && port.completedBlocks()==47);
    assert(port.capture(true));
    bus.available=120;
    timestampValid=false;
    assert(port.read(b)<-1 && !bus.enabled);
    timestampValid=true;
    assert(port.capture(true));
    verified=false;
    assert(port.read(b)<-1 && !bus.enabled && !port.capture(true));
    verified=true;
    port.shutdown();
    assert(!bus.opened);
}

void stream(int lead,uint64_t expectedFirst) {
    Bus bus;
    Mr206 port(bus,{route,first,lead});
    assert(port.capture(true));
    std::array<int16_t,1440> source{};
    std::array<int16_t,960> expected{};
    for (size_t i=0;i<source.size();++i) source[i]=int16_t(int(i%97)*101-4500);
    for (auto& f:bus.frames) f={-999,888,31337,-31111};
    for (size_t i=0;i<source.size();++i) {
        bus.frames[i+std::max(0,lead)].mic1=source[i];
        bus.frames[i+std::max(0,-lead)].reference=-source[i];
    }
    bus.available=source.size()+size_t(std::abs(lead));
    vfs::Converter filter;
    for (size_t i=0;i<3;++i) filter.convert(source.data()+480*i,expected.data()+320*i);
    size_t got=0;
    for (unsigned step=0;step<60 && got<expected.size();++step) {
        bus.limit=step%3 ? 120 : 47;
        if (step==4) assert(port.flushOutput() && bus.enabled);
        Block b{};
        int n=port.read(b);
        assert(n>=0 && n<=int(Block::capacity));
        if (!n) continue;
        assert(b.micFirst==expectedFirst+got && b.refFirst==b.micFirst);
        for (int i=0;i<n;i++,got++) {
            assert(got<expected.size() && b.mic[i]==expected[got] && b.ref[i]==-expected[got]);
        }
    }
    assert(got==expected.size() && bus.flushes==1);
}

void discontinuity() {
    for (bool gap:{false,true}) {
        Bus bus;
        Mr206 port(bus,{route,first,19});
        assert(port.capture(true));
        for (auto& f:bus.frames) f={1024,-512,0,0};
        bus.available=600;
        Block b{};
        for (int i=0;i<4;i++) assert(port.read(b)==0);
        assert(port.read(b)==160 && b.mic[100]!=0 && b.ref[100]!=0);
        if (gap) {
            bus.error=-1;
            assert(port.read(b)==-1);
            bus.error=0;
        } else assert(port.capture(false));
        assert(!bus.enabled && port.read(b)==0);
        dmaFirstUs+=1000000;
        assert(port.capture(true));
        bus.frames={};
        bus.available=499;
        for (int i=0;i<4;i++) assert(port.read(b)==0);
        for (int i=0;i<2;i++) {
            assert(port.read(b)==160 && b.micFirst==(dmaFirstUs/1000000-1)*16000+19755+160*i);
            for (int j=0;j<160;j++) assert(!b.mic[j] && !b.ref[j]);
        }
        port.shutdown();
        assert(!bus.opened);
    }
}
// Synthetic DSP tag exercises real Audio mailboxes and Session packetization.
// Its output is distinguishable from either raw input. No acoustic claim.
struct Marker final : vfs::afe::Backend {
    int16_t tag=42;
    bool reset() override { return true; }
    void close() override {}
    vfs::afe::Format format() const override { return {160,2,16000}; }
    bool echo(const int16_t* mr,int16_t* mono) override {
        for (int i=0;i<160;i++) assert(mr[2*i]==-mr[2*i+1]);
        assert(mr[200]!=0);
        std::fill_n(mono,160,tag);
        return true;
    }
    void denoise(int16_t* mono,int16_t* out) override { std::copy_n(mono,320,out); }
};

void uplink() {
    Bus bus;
    Mr206 port(bus,{route,first,0});
    Marker dsp;
    vfs::afe::Audio audio(port,dsp);
    vfs::Session session;
    assert(session.connected("vfs.v1","A",0));
    assert(session.text(R"({"type":"session.created","session_id":"s","capabilities":{"input_audio":{"codecs":["pcm16"],"sample_rates":[16000],"chunk_period_ms":20},"output_audio":{"codecs":["pcm16"],"sample_rate":24000},"interaction_modes":["call"]}})",1));
    assert(session.text(R"({"type":"conversation.started","session_id":"s","conversation_id":"A"})",2));
    dmaFirstUs=1234567;
    for (int epoch=0;epoch<2;++epoch) {
        const auto t=uint32_t(dmaFirstUs/1000);
        if (epoch) session.mute(false,t);
        assert(audio.service(session,t) && !bus.enabled);
        audio.process();
        for (auto& f:bus.frames) f={1024,-1024,30900,-21900};
        bus.available=960;
        for (unsigned i=1;i<=9;++i) {
            assert(audio.service(session,t+5*i));
            audio.process();
        }
        int count=0;
        vfs::Packet pkt{};
        while (session.next(pkt)) {
            if (!pkt.binary) continue;
            assert(pkt.size==656 && pkt.bytes[4]==epoch && pkt.bytes[5]==0);
            assert(pkt.bytes[12]==uint8_t(t-1) && pkt.bytes[13]==uint8_t((t-1)>>8));
            for (unsigned i=16;i<pkt.size;i+=2) assert(pkt.bytes[i]==dsp.tag && !pkt.bytes[i+1]);
            ++count;
        }
        assert(count==1 && bus.enabled && audio.metrics().gaps==0);
        if (!epoch) {
            session.mute(true,t+46);
            assert(audio.service(session,t+46) && !bus.enabled);
            audio.process();
            ++dsp.tag;
            dmaFirstUs+=1000000;
        } else {
            verified=false;
            assert(!audio.service(session,t+46) && audio.error()==vfs::afe::Error::Unverified);
            audio.process();
            assert(!bus.opened && !session.next(pkt));
        }
    }
}
} // namespace

int main() {
    gated();
    stream(0,19742);
    stream(19,19755);
    stream(-31,19742);
    stream(480,20062);
    stream(-480,19742);
    discontinuity();
    uplink();
    std::printf("MR206 synthetic PASS, object %zu B, DMA input 24 kHz / MR 16 kHz / TX 24 kHz\n",sizeof(Mr206));
}
