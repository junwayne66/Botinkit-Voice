#include "afe_audio.hpp"
#include <functional>
#include <fstream>

#include <algorithm>
#include <array>
#include <cassert>
#include <cstdio>

using namespace vfs::afe;

namespace {
// A reversible tag for each aligned pair. This exercises the pipeline without
// substituting a voice detector, an acoustic model or real microphone input.
struct Probe final : Backend {
    Format fmt{256,2,16000};
    size_t starts=0, closes=0, feeds=0, reads=0;
    bool canStart=true, canEcho=true;
    bool open=false;
    std::function<void()> onRead;
    bool reset() override {
        assert(!open);
        ++starts;
        open=true;
        return canStart;
    }
    void close() override {
        assert(open);
        open=false;
        ++closes;
    }
    Format format() const override { assert(open); return fmt; }
    bool echo(const int16_t* pairs,int16_t* mono) override {
        assert(open && !(uintptr_t(pairs)%16) && !(uintptr_t(mono)%16));
        ++feeds;
        if (!canEcho) return false;
        for (size_t i=0;i<fmt.chunk;++i) mono[i]=pairs[2*i]-pairs[2*i+1];
        return true;
    }
    void denoise(int16_t* mono,int16_t* dst) override {
        assert(open && !(uintptr_t(mono)%16) && !(uintptr_t(dst)%16));
        ++reads;
        if (onRead) onRead();
        std::copy_n(mono,320,dst);
    }
};

void continuous(Format format) {
    Probe dsp;
    dsp.fmt=format;
    Pipeline pipe(dsp);
    assert(pipe.begin(0,true));
    constexpr uint64_t base=(uint64_t{1}<<32)-300;
    std::array<int16_t,160> mic{}, ref{};
    size_t input=0, received=0;
    alignas(16) int16_t out[320];
    uint64_t first=0;
    auto drain=[&] {
        for (;;) {
            int result=pipe.poll(0,out,first);
            assert(result>=0);
            if (!result) break;
            assert(first==base+received);
            for (int16_t s:out) {
                assert(s==(received<1600 ? 0 : int(received)-1500));
                ++received;
            }
        }
    };
    for (size_t turn=0;input<5120;++turn) {
        constexpr size_t sizes[]={1,49,159,160,67,111,3,104};
        const size_t block=std::min(sizes[turn%8],5120-input);
        for (size_t i=0;i<block;++i) {
            ref[i]=int16_t((input+i)%103);
            mic[i]=ref[i]+(input+i<1600 ? 0 : int(input+i)-1500);
        }
        assert(pipe.push(0,base+input,mic.data(),base+input,ref.data(),block));
        input+=block;
        drain();
    }
    assert(dsp.feeds==input/format.chunk);
    assert(received==5120);
    pipe.stop();
    assert(!pipe.active() && !dsp.open);
}

void muteAndEpoch() {
    Probe dsp;
    dsp.fmt={256,2,16000};
    Pipeline pipe(dsp);
    int16_t old[512], zero[512]{};
    alignas(16) int16_t out[320]{};
    std::fill_n(old,512,42);
    uint64_t first=0;
    assert(!pipe.begin(1,false) && pipe.error()==Error::Unverified);
    assert(!pipe.active() && !dsp.starts);
    assert(pipe.begin(2,true));
    assert(pipe.push(2,0,old,0,zero,511));
    assert(pipe.poll(2,out,first)==0);
    pipe.stop(); // partial input, pending DSP result and partial output
    assert(!pipe.push(2,511,old,511,zero,1));
    assert(pipe.poll(2,out,first)<0 && !dsp.open);
    assert(pipe.begin(3,true));
    assert(pipe.push(3,123,old,123,zero,511));
    assert(pipe.poll(3,out,first)==0);
    assert(pipe.begin(4,true));
    assert(!pipe.begin(3,true) && pipe.error()==Error::StaleEpoch);
    assert(pipe.push(4,111,zero,111,zero,512));
    assert(!pipe.push(3,634,old,634,zero,1));
    assert(pipe.poll(3,out,first)<0 && pipe.error()==Error::StaleEpoch);
    assert(pipe.poll(4,out,first)==1 && first==111);
    for (auto sample:out) assert(sample==0);
    assert(!pipe.begin(5,false) && !dsp.open && !pipe.active());
    assert(dsp.starts==3 && dsp.closes==3);
    Pipeline wrap(dsp);
    assert(wrap.begin(UINT32_MAX,true) && wrap.begin(1,true));
    assert(!wrap.push(UINT32_MAX,0,old,0,zero,1));
    assert(wrap.active() && wrap.error()==Error::StaleEpoch);
}

void failClosed() {
    Probe dsp;
    Pipeline pipe(dsp);
    uint32_t generation=0;
    for (Format wrong: {Format{0,2,16000}, Format{255,2,16000},
            Format{320,1,16000}, Format{320,2,24000}, Format{520,2,16000}}) {
        dsp.fmt=wrong;
        assert(!pipe.begin(++generation,true) && pipe.error()==Error::FormatMismatch && !dsp.open);
    }
    dsp.fmt={320,2,16000};
    dsp.canStart=false;
    assert(!pipe.begin(++generation,true) && pipe.error()==Error::BackendReset && !dsp.open);
    dsp.canStart=true;
    int16_t samples[320]{};
    assert(pipe.begin(++generation,true));
    assert(!pipe.push(generation,1,samples,2,samples,320));
    assert(pipe.error()==Error::Alignment && !pipe.active());
    for (uint64_t next:{9,11}) {
        assert(pipe.begin(++generation,true));
        assert(pipe.push(generation,0,samples,0,samples,10));
        assert(!pipe.push(generation,next,samples,next,samples,310));
        assert(pipe.error()==Error::Alignment && !pipe.active());
    }
    assert(pipe.begin(++generation,true));
    assert(!pipe.push(generation,0,samples,0,nullptr,1));
    assert(pipe.error()==Error::InvalidBlock && !pipe.active() && !dsp.feeds);
    dsp.canEcho=false;
    assert(pipe.begin(++generation,true));
    assert(!pipe.push(generation,0,samples,0,samples,320));
    assert(pipe.error()==Error::Echo && !pipe.active());
    dsp.canEcho=true;
    assert(pipe.begin(++generation,true));
    assert(pipe.push(generation,0,samples,0,samples,320));
    assert(pipe.push(generation,320,samples,320,samples,320));
    assert(!pipe.push(generation,640,samples,640,samples,320));
    assert(pipe.error()==Error::Backlog && !pipe.active());
    assert(dsp.starts==dsp.closes);
}
struct Board : Port {
    bool verified=true, enabled=false, gap=false, pending=false;
    uint64_t tick=0;
    unsigned reads=0, played=0, flushes=0;
    int16_t signal=19;
    bool referenceVerified() const override { return verified; }
    bool capture(bool value) override { enabled=value; return true; }
    int read(Block& block) override {
        assert(enabled);
        if (gap) { gap=false; return -1; }
        if (pending) return 0;
        ++reads;
        block.micFirst=block.refFirst=tick;
        tick+=Block::capacity;
        std::fill_n(block.mic,Block::capacity,signal);
        std::fill_n(block.ref,Block::capacity,7);
        return Block::capacity;
    }
    int write(const uint8_t* pcm,size_t bytes) override {
        assert(bytes==240);
        if (!played) assert(pcm[0]==0x10 && pcm[1]==0xff);
        ++played;
        return int(bytes);
    }
    uint32_t completedBlocks() const override { return played; }
    bool flushOutput() override { ++flushes; return true; }
    void shutdown() override { enabled=false; }
};

void connect(vfs::Session& s) {
    assert(s.connected("vfs.v1","A",0));
    assert(s.text(R"({"type":"session.created","session_id":"s","capabilities":{"input_audio":{"codecs":["pcm16"],"sample_rates":[16000],"chunk_period_ms":20},"output_audio":{"codecs":["pcm16"],"sample_rate":24000},"interaction_modes":["call"]}})",1));
    assert(s.text(R"({"type":"conversation.started","session_id":"s","conversation_id":"A"})",2));
    assert(s.capturing());
}

// Inspect only emitted vfs.v1 frames. Unprocessed mic is 19 or 7, never 12 or 0.
int inspect(vfs::Session& s,int epoch,int value) {
    vfs::Packet p;
    int count=0;
    while (s.next(p)) {
        if (!p.binary) continue;
        assert(epoch>=0 && p.size==656 && p.bytes[0]==0x11);
        assert(p.bytes[4]==epoch && p.bytes[5]==0);
        for (size_t i=16;i<p.size;i+=2) assert(p.bytes[i]==value && !p.bytes[i+1]);
        ++count;
    }
    return count;
}

// A 5 ms DMA clock keeps running while the owner is scheduled every 7 ms.
// A full output slot must not cause a skipped or repeated chunk.
void ownerCadence() {
    struct Dma final : Board {
        unsigned completed=0;
        unsigned refillPages() const override { return 2; }
        uint32_t completedBlocks() const override { return completed; }
        int write(const uint8_t* p,size_t n) override {
            if (played==completed+2) return 0;
            assert(n==240 && p[0]==played+1);
            ++played;
            return int(n);
        }
    } board;
    vfs::Session s;
    Probe dsp;
    Audio audio(board,dsp);
    connect(s);
    s.mute(true,3);
    assert(s.text(R"({"type":"response.created","session_id":"s","conversation_id":"A","response_id":"r","item_id":"i","epoch":1})",4));
    for (int seq=0;seq<10;++seq) {
        uint8_t packet[976]={0x12,0,uint8_t(seq==0),0,1,0,uint8_t(seq)};
        packet[8]=uint8_t(seq*480);
        packet[9]=uint8_t((seq*480)>>8);
        for (int j=0;j<4;j++) packet[16+j*240]=uint8_t(seq*4+j+1);
        assert(s.audio(packet,sizeof packet,4));
    }
    assert(s.text(R"({"type":"response.output_audio.done","status":"completed","session_id":"s","conversation_id":"A","response_id":"r","item_id":"i","epoch":1})",4));
    for (unsigned ms=0;ms<=224;ms++) {
        if (ms && ms%5==0) {
            ++board.completed;
            if (board.completed<=40) assert(board.played>=board.completed);
        }
        if (!(ms%7)) assert(audio.service(s,ms+4));
        // The last page has two descriptors in front of it after dequeue.
        if (board.completed<42) assert(s.playing());
    }
    assert(!s.playing() && board.played==40);
    audio.shutdown();
}

void localCapture() {
    for (bool online : {false,true}) {
        vfs::Session session;
        Board board;
        Probe probe;
        probe.fmt={160,2,16000};
        Audio audio(board,probe);
        connect(session);
        if (online) {
            assert(!audio.local(&session,2)); // never open a parallel, unmuted window
            assert(audio.service(session,3));
            audio.process();
            board.tick=4*16;
            for (unsigned t:{14,24,34}) {
                assert(audio.service(session,t));
                audio.process();
            }
            session.mute(true,35);
            assert(!session.capturing());
        }
        board.signal=25;
        if (!online) board.tick=35*16;
        for (unsigned t=45;t<285;t+=10) {
            assert(audio.local(online ? &session : nullptr,t));
            audio.process();
            assert(!inspect(session,-1,0));
        }
        assert(board.enabled && board.reads>20 && !audio.metrics().gaps);
        if (online) {
            session.mute(false,285);
            assert(audio.service(session,285) && !board.enabled);
            audio.process();
            board.signal=7;
            board.tick=285*16;
            for (unsigned t:{295,305,315}) {
                assert(audio.service(session,t));
                audio.process();
            }
            assert(inspect(session,1,0)==1);
        }
        audio.shutdown();
        audio.process();
        assert(!board.enabled && !probe.open);
    }
}

void call() {
    vfs::Session session;
    Board board;
    Probe probe;
    probe.fmt={160,2,16000};
    Audio audio(board,probe);
    assert(audio.service(session,0) && !board.enabled && !probe.starts);
    connect(session);
    assert(audio.service(session,2) && !board.enabled);
    audio.process();
    for (unsigned t:{10,20,30}) {
        assert(audio.service(session,t));
        audio.process();
    }
    assert(inspect(session,0,12)==1 && board.reads==3);

    // A real VFS playback epoch travels independently of capture.
    assert(session.text(R"({"type":"response.created","session_id":"s","conversation_id":"A","response_id":"r","item_id":"i","epoch":1})",30));
    std::ifstream file("../protocol/downlink.bin",std::ios::binary);
    std::array<uint8_t,976> down;
    assert(file.read(reinterpret_cast<char*>(down.data()),down.size()));
    down[2]=3;
    assert(session.audio(down.data(),down.size(),30));
    assert(audio.service(session,40) && board.played==1);

    // The owner closes RX while the worker is physically inside a DSP operation.
    probe.onRead=[&] {
        session.mute(true,41);
        assert(audio.service(session,41) && !board.enabled && board.played==2);
    };
    audio.process();
    probe.onRead={};
    const auto before=board.reads;
    assert(audio.service(session,45) && board.reads==before && board.played==3);
    assert(inspect(session,-1,0)==0);
    session.mute(false,50);
    assert(audio.service(session,50));
    audio.process();
    assert(probe.closes==1 && probe.starts==2);
    board.signal=7;
    board.tick=50*16;
    for (unsigned t:{60,70,80}) {
        assert(audio.service(session,t));
        audio.process();
    }
    assert(inspect(session,1,0)==1);
    assert(board.played==4);
    board.gap=true;
    assert(audio.service(session,90) && !board.enabled);
    assert(session.inputEpoch()==2);
    audio.process();
    assert(!probe.open && !inspect(session,-1,0));
    assert(audio.service(session,91));
    audio.process();
    board.tick=91*16;
    for (unsigned t:{101,111,121}) {
        assert(audio.service(session,t));
        audio.process();
    }
    assert(inspect(session,2,0)==1);
    board.verified=false;
    assert(!audio.service(session,131) && audio.error()==Error::Unverified);
    audio.process();
    assert(!probe.open && !board.enabled && !inspect(session,-1,0));
}

void reject() {
    for (int kind=0;kind<4;++kind) {
        Board board;
        Probe probe;
        Audio audio(board,probe);
        vfs::Session session;
        connect(session);
        board.verified=kind!=0;
        probe.canStart=kind!=1;
        if (kind==0) {
            assert(!audio.service(session,2) && audio.error()==Error::Unverified);
        } else {
            assert(audio.service(session,2));
            if (kind!=2) audio.process();
            if (kind==1) assert(!audio.service(session,3) && audio.error()==Error::BackendReset);
            if (kind==1) assert(audio.metrics().workerFailures==1 &&
                                audio.metrics().lastWorkerFault==Error::BackendReset);
            if (kind==2) assert(!audio.service(session,1003) && audio.error()==Error::Stalled);
            if (kind==3) {
                for (unsigned i=1;i<=4;++i) assert(audio.service(session,10*i));
                assert(audio.service(session,50) && audio.error()==Error::Backlog);
                assert(audio.metrics().gaps==1 && session.inputEpoch()==1);
                assert(audio.metrics().inputOverruns==1 && !audio.metrics().stalls);
                assert(audio.service(session,51));
                audio.process();
                for (unsigned i=6;i<=9;++i) assert(audio.service(session,10*i));
                assert(!audio.service(session,100) && audio.error()==Error::Backlog);
            }
        }
        audio.process();
        assert(!probe.open && !board.enabled && !inspect(session,-1,0));
    }
}
void timing() {
    for (size_t chunk:{128,256,512}) {
        Board board;
        Probe probe;
        probe.fmt.chunk=chunk;
        Audio audio(board,probe);
        vfs::Session session;
        connect(session);
        const uint32_t base=UINT32_MAX-15;
        board.tick=uint64_t(base)*16;
        assert(audio.service(session,base));
        audio.process();
        unsigned frames=0;
        for (unsigned i=1;i<=322;++i) {
            board.pending=i>320; // drain the last block without synthesizing silence
            assert(audio.service(session,base+i*10));
            audio.process();
            frames+=inspect(session,0,12);
        }
        const auto stats=audio.metrics();
        assert(frames==160 && stats.chunk==chunk && !stats.gaps && !stats.workerFailures);
        std::printf("Synthetic MR chunk=%zu frames=%u max_age=%u ms (logical clock)\n",
                    chunk,frames,unsigned(stats.maxAgeMs));
        session.lost(base+3221);
        assert(audio.service(session,base+3221));
        audio.process();
        assert(!probe.open && !board.enabled && !inspect(session,-1,0));
    }
}

void stale() {
    Board board;
    Probe probe;
    probe.fmt.chunk=160;
    vfs::Session session;
    Audio audio(board,probe);
    connect(session);
    assert(audio.service(session,2));
    audio.process();
    for (unsigned t:{10,20}) {
        assert(audio.service(session,t));
        audio.process();
    }
    assert(!inspect(session,-1,0));
    assert(audio.service(session,101) && !board.enabled);
    assert(audio.error()==Error::Stalled && session.inputEpoch()==1);
    vfs::Packet event;
    assert(session.next(event) && !event.binary);
    auto body=std::string(reinterpret_cast<char*>(event.bytes),event.size);
    assert(body.find("input_audio.gap")!=std::string::npos && body.find("congestion")!=std::string::npos);
    assert(!inspect(session,-1,0));
    assert(audio.service(session,102));
    audio.process();
    board.tick=102*16;
    board.signal=7;
    for (unsigned t:{112,122,132}) {
        assert(audio.service(session,t));
        audio.process();
    }
    assert(inspect(session,1,0)==1 && audio.metrics().gaps==1);
    assert(audio.metrics().maxAgeMs==101);
    assert(audio.metrics().stalls==1 && !audio.metrics().inputOverruns);

    // The server can request a new input epoch while the mic stays enabled.
    assert(audio.service(session,142));
    audio.process();
    session.captureGap(143);
    assert(audio.service(session,143));
    audio.process();
    assert(!inspect(session,-1,0) && !board.enabled);
    board.tick=200*16;
    for (unsigned t:{153,163}) {
        assert(audio.service(session,t));
        audio.process();
    }
    assert(!audio.service(session,173) && audio.error()==Error::Alignment);
    assert(!inspect(session,-1,0));
    audio.process();
}
} // namespace

int main() {
    continuous({128,2,16000});
    continuous({256,2,16000});
    continuous({512,2,16000});
    muteAndEpoch();
    ownerCadence();
    localCapture();
    std::puts("Local-only AFE: null sink, muted call, clean unmute epoch OK");
    failClosed();
    call();
    reject();
    timing();
    stale();
    std::printf("AFE Session PASS: admission, 656B processed, 24k playback, in-flight mute, gap, reference loss, pressure, sizeof(Audio)=%zu B\n",sizeof(Audio));
    std::printf("AFE host PASS: MR / 320 mono / epoch / fail closed, sizeof(Pipeline)=%zu B\n",
                sizeof(Pipeline));
}
