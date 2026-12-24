#include "duplex.hpp"
#include "control.hpp"
#include "vad_frames.hpp"
#include "prompt.hpp"
#include "local.hpp"
#include <cassert>
#include <cstdio>
#include <cstdlib>
#include <algorithm>

using namespace voice86;

static void switches() {
    Key bootHeld;
    assert(!bootHeld.release(true,0));
    assert(!bootHeld.release(true,100));
    assert(!bootHeld.release(false,102));
    assert(!bootHeld.release(false,117));
    assert(!bootHeld.release(true,119));
    assert(!bootHeld.release(false,125));
    assert(!bootHeld.release(true,127));
    assert(!bootHeld.release(true,142));
    assert(!bootHeld.release(false,202));
    assert(bootHeld.release(false,217));
    assert(!bootHeld.release(false,300));
    assert(cellMv(1200)==3840 && cellMv(1101)==3523);
    assert(safeStart(3550,3670) && safeStart(4130,4250));
    assert(!safeStart(3549,3640) && !safeStart(4132,4251));
    assert(!safeStart(3700,3821) && !safeStart(4000,3800));
    assert(canRun(3450) && canRun(4280) && !canRun(0));
    assert(!canRun(3449) && !canRun(4281));
}

static void callBoundaries() {
    Control c;
    assert(c.press(false,false,1)==Action::Local);
    assert(!c.busy());
    assert(c.press(true,false,50)==Action::LocalUnavailable);
    assert(c.press(true,true,100)==Action::Dial);
    assert(c.connecting() && !c.acceptsAudio());
    assert(c.update(true,false,101)==Action::None);
    assert(c.update(true,false,8200)==Action::Unavailable && !c.busy());
    assert(c.update(true,true,8201)==Action::None && !c.acceptsAudio());
    assert(c.press(true,true,8300)==Action::Dial);
    assert(c.update(true,true,8301)==Action::Ready && c.acceptsAudio());
    assert(c.update(false,true,8302)==Action::Offline && !c.acceptsAudio());
    assert(c.update(true,true,8303)==Action::None && !c.busy());
    assert(c.press(true,false,8304)==Action::LocalUnavailable);
    assert(c.press(true,true,8400)==Action::Dial);
    assert(c.press(true,true,8410)==Action::Hangup && !c.busy());
    assert(c.press(true,true,9000)==Action::Dial);
    assert(c.update(true,true,9010)==Action::Ready);
    assert(c.press(true,true,9020)==Action::Hangup && !c.acceptsAudio());
    assert(c.press(true,true,UINT32_MAX-80)==Action::Dial);
    assert(c.update(true,false,120)==Action::None);
    assert(c.update(true,true,8100)==Action::Unavailable);
}

// Synthetic digital loopback. No room impulse response or speaker is assumed.
static void deliveredPages() {
    Bus bus;
    int32_t dma[2][2*frames]{};
    int16_t pcm[frames]{};
    pcm[0]=7000;
    assert(bus.queue(pcm,3));
    bus.sent(dma[0]);
    assert(bus.queue(pcm,3));
    bus.sent(dma[1]);
    assert(bus.render().pages==0);
    bus.sent(dma[0]);
    assert(bus.render().pages==1 && bus.render().first==2);
    assert(bus.queue(pcm,3));
    bus.sent(dma[1]);
    bus.sent(dma[0]);
    bus.sent(dma[1]);
    auto x=bus.render();
    assert(x.epoch==3 && x.pages==3 && x.empty==1 && x.limited==3 && x.last==5);
    assert(bus.queue(pcm,3));
    bus.flush();
    assert(bus.queue(pcm,4));
    for (int i=0;i<3;i++) bus.sent(dma[i%2]);
    assert(bus.render().epoch==4 && bus.render().pages==1 && !bus.render().empty);
}

static void echoAndCapture() {
    Bus bus{};
    int32_t dma[2][240]{};
    int16_t loud[120]{};
    for (int i=0;i<120;i++) loud[i]=i%2?32767:-32768;
    assert(!bus.ready());
    assert(bus.queue(loud) && bus.queue(loud) && !bus.queue(loud));
    bus.listen(true);
    Pair p{};
    for (int k=0;k<6;k++) {
        int32_t mic[240]{};
        for (int i=0;i<120;i++) {
            mic[2*i]=int32_t(-1234)*65536;
            mic[2*i+1]=int32_t(30987)*65536;
        }
        if (k%2) bus.sent(dma[k%2]);
        bus.received(mic,100000+k*5000);
        if (!(k%2)) bus.sent(dma[k%2]);
        assert(bus.take(p)==1);
        assert(p.m[0]==-1234 && p.m[119]==-1234);
        assert(p.r[0]==(k==2 || k==3 ? -6000 : 0));
        assert(p.r[119]==(k==2 || k==3 ? 6000 : 0));
        assert(dma[k%2][0]==dma[k%2][1]);
        assert(bus.take(p)==0);
    }
    assert(bus.completed()==6);
    bus.listen(false);
    assert(bus.queue(loud));
    bus.flush();
    bus.sent(dma[0]);
    bus.received(dma[0],130000);
    assert(bus.take(p)==0 && dma[0][0]==0);
    bus.listen(true);
    for (int i=0;i<16;i++) { bus.sent(dma[0]); bus.received(dma[0],135000+i*5000); }
    assert(bus.take(p)<0);
    bus.listen(false);
    bus.listen(true);
    bus.received(dma[0],230000);
    bus.sent(dma[0]);
    bus.received(dma[0],240000);
    bus.sent(dma[0]);
    assert(bus.take(p)<0);
    assert(!bus.queue(loud));
    Bus stalled{};
    stalled.listen(true);
    assert(stalled.queue(loud));
    stalled.received(dma[0],260000);
    stalled.received(dma[0],265000);
    stalled.sent(dma[0]);
    assert(stalled.take(p)<0 && !dma[0][0]);
    Bus phase{};
    phase.sent(dma[0]); // callbacks not simultaneous, but same ordinal paired
    phase.listen(true);
    phase.received(dma[0],270000);
    phase.received(dma[0],275000);
    phase.sent(dma[0]);
    assert(phase.take(p)==1 && p.endUs==275000);
}

static int loopback(int d, int d2, int gain) {
    Probe cal;
    int16_t source[Probe::blocks*120]{};
    for (int k=0;k<Probe::blocks;k++) cal.fill(k,source+k*120);
    Pair p{};
    assert(!cal.append(p)); // leading DMA silence
    for (int k=0;k<Probe::blocks;k++) {
        for (int i=0;i<120;i++) {
            int n=k*120+i, delay=k<Probe::blocks/2 ? d : d2;
            p.r[i]=source[n];
            p.m[i]=int16_t((n>=delay ? gain*source[n-delay]/4 : 0)+n%9-4);
        }
        assert(cal.append(p)==(k==Probe::blocks-1));
    }
    Alignment result;
    return cal.delay(result);
}

// The same acoustic path spreads one peak over adjacent samples. A competing
// path tens of samples away must remain ambiguous even when the DC is large.
static int spreadEcho(Probe& cal, bool competing) {
    int16_t source[Probe::blocks*frames]{};
    for (int k=0;k<Probe::blocks;k++) cal.fill(k,source+k*frames);
    for (int k=0;k<Probe::blocks;k++) {
        Pair p{};
        for (int i=0;i<frames;i++) {
            const int n=k*frames+i;
            p.r[i]=source[n];
            int value=1100;
            for (int shift : {38,125}) {
                if (n>=shift+1) value+=(source[n-shift]+source[n-shift-1])/16;
                if (!competing) break;
            }
            p.m[i]=int16_t(value);
        }
        cal.append(p);
    }
    Alignment result;
    const int lag=cal.delay(result);
    assert(result.a.ref>1400 && result.b.ref>1400);
    assert(result.a.dc>950 && result.b.dc>950);
    return lag;
}

// A close reflection can obscure just one of the two coded bursts.
static int reflectedProbe(Probe& cal, int delay, int gain, bool invert=false) {
    int16_t source[Probe::blocks*frames]{};
    for (int k=0;k<Probe::blocks;k++) cal.fill(k,source+k*frames);
    for (int k=0;k<Probe::blocks;k++) {
        Pair p{};
        for (int i=0;i<frames;i++) {
            const int n=k*frames+i;
            auto tap=[&](int d) { return n>=d ? source[n-d] : 0; };
            p.r[i]=source[n];
            p.m[i]=int16_t(-430+(invert ? 1 : -1)*(tap(delay)+gain*tap(delay+8)/100));
        }
        assert(cal.append(p)==(k==Probe::blocks-1));
    }
    Alignment result;
    return cal.delay(result);
}

static void remeasure() {
    struct Trial { int delay,reflection; bool invert; int expected; };
    constexpr Trial trials[]{
        {53,89,false,53}, // same path, two clean measurements with the new code
        {53,100,false,-1}, // competing echo
        {81,0,false,-1},   // moved peak
        {53,0,true,-1}     // reversed polarity
    };
    for (int firstGain:{89,91}) for (auto t:trials) {
        Probe cal;
        assert(reflectedProbe(cal,53,firstGain)==Probe::recheck);
        assert(reflectedProbe(cal,t.delay,t.reflection,t.invert)==t.expected);
    }
}

static void alignment() {
    Probe direct,competing;
    const int peak=spreadEcho(direct,false);
    assert(peak==38 || peak==39);
    assert(spreadEcho(competing,true)==Probe::recheck);
    assert(spreadEcho(competing,true)==-1);
    assert(loopback(47,47,1)==47 && loopback(90,92,-1)==91);
    assert(loopback(55,80,1)==-1 && loopback(20,20,0)==-1);
    assert(loopback(280,280,1)==-1);
    PairedConverter filter;
    assert(!filter.reset(-1) && !filter.reset(240) && filter.reset(37));
    int16_t data[960]{};
    for (int i=0;i<960;i++) data[i]=int16_t((i*323)%9000-4500);
    Pair p{};
    vfs::afe::Block part{};
    for (int i=0;i<8;i++) {
        for (int j=0;j<120;j++) {
            const int k=i*120+j;
            p.r[j]=data[k];
            p.m[j]=k>=37? data[k-37] : 0;
        }
        p.endUs=105000+i*5000;
        assert(filter.append(p)==(i%2==1));
        if (i%2==1) {
            assert(filter.read(part)==160);
            assert(part.micFirst==uint64_t(1584+(i/2)*160));
            assert(part.refFirst==part.micFirst);
            assert(std::equal(part.mic,part.mic+160,part.ref));
            assert(filter.read(part)==0);
        }
    }
    assert(filter.reset(37));
    for (int k=0;k<2;k++) filter.append(Pair{});
    assert(filter.read(part)==160);
    for (int16_t sample:part.ref) assert(!sample);
}

static void localControls() {
    LocalWindow w;
    assert(w.accept(Command::Up,0)==PromptId::None && !w.isolated());
    assert(w.accept(Command::Prefix,10)==PromptId::Ready && w.isolated());
    assert(w.accept(Command::Prefix,20)==PromptId::None);
    assert(w.accept(Command::Battery,30)==PromptId::None); // guard the cue
    w.cueEnded(100);
    assert(w.accept(Command::Up,200)==PromptId::Louder && w.gain()==90);
    assert(w.accept(Command::Up,210)==PromptId::None && w.gain()==90);
    assert(w.isolated());
    w.cueEnded(1100);
    assert(w.isolated() && !w.finished(1150));
    assert(w.finished(1400));
    w.clear();
    assert(!w.isolated() && w.gain()==90);
    assert(w.beginOffline()==PromptId::Local);
    w.cueEnded(5000);
    assert(w.accept(Command::Down,5060)==PromptId::Softer && w.gain()==80);
    w.clear();
    for (int i=0;i<12;i++) {
        w.beginOffline();
        w.cueEnded(200);
        w.accept(Command::Down,300);
        w.clear();
    }
    assert(w.gain()==20);
    w.beginOffline();
    w.cueEnded(0xfffffff0);
    assert(w.accept(Command::None,0x100)==PromptId::None);
    assert(w.accept(Command::Up,6000)==PromptId::Unknown && w.gain()==20);
    w.clear();
    w.beginOffline();
    w.cueEnded(0);
    assert(w.accept(Command::Battery,100)==PromptId::Battery);
    assert(decivolts(0)==0 && decivolts(3924)==39 && decivolts(3970)==40);
    assert(decivolts(3100)==0 && decivolts(4300)==0);
}
// Drive the two real DMA slots, including the reference seen on their next EOF.
static void mediaEdge() {
    Bus bus;
    int32_t dma[hardwarePages][frames*2]{},mic[frames*2]{};
    int16_t page[frames];
    std::fill_n(page,frames,4800);
    unsigned i=0;
    bus.listen(true);
    auto run=[&](int first,int last) {
        auto& out=dma[i%hardwarePages];
        int16_t prior[frames];
        for (int j=0;j<frames;++j) prior[j]=int16_t(out[2*j]>>16);
        const auto tick=100000+i++*5000;
        bus.sent(out,tick);
        bus.received(mic,tick);
        Pair paired;
        assert(bus.take(paired)==1);
        assert(std::equal(prior,prior+frames,paired.r));
        assert(out[0]==first*65536 && out[2*frames-2]==last*65536);
        for (int j=0;j<frames;++j) {
            assert(out[j*2]==out[j*2+1]);
            if (j>0) assert(std::abs((out[2*j]-out[2*j-2])/65536)<=200);
            if (j>=24) assert(out[2*j]==last*65536);
        }
    };
    bus.available(7,frames);
    assert(bus.queue(page,7));
    run(4800,4800);
    run(4600,0);
    run(0,0);
    std::fill_n(page,frames,-4800);
    bus.available(7,frames*2);
    assert(bus.queue(page,7));
    run(-200,-4800);
    bus.flush();
    run(0,0);
    bus.available(8,frames,true);
    assert(bus.queue(page,8));
    run(-4800,-4800);
    assert(bus.render().epoch==7 && bus.render().pages==2 && bus.render().empty==2);
    run(0,0);
    run(0,0);
    assert(bus.render().epoch==8 && bus.render().pages==1 && !bus.render().empty);
    bus.available(9,frames);
    assert(bus.queue(page,9));
    run(-4800,-4800);
    std::fill_n(page,frames,0);
    assert(bus.queue(page));
    run(0,0);
    run(0,0); // never draw the old TTS edge out after a local cue
    std::fill_n(page,frames,4800);
    bus.available(10,frames*2,true);
    assert(bus.queue(page,10));
    run(4800,4800);
    run(4600,0); // final size is known, a queued media page is still missing
    assert(bus.queue(page,10));
    run(200,4800);
    run(0,0);
    bus.available(11,frames);
    assert(bus.queue(page,11));
    run(4800,4800);
    int32_t fault[frames*2]{};
    bus.sent(fault,100000+i*5000+5000);
    assert(!bus.ready());
    assert(std::all_of(fault,fault+frames*2,[](int32_t x){ return x==0; }));
}

static void localPlayback() {
    Bus bus;
    int16_t page[frames];
    int32_t slots[frames*2]{};
    std::fill_n(page,frames,5000);
    bus.available(3,frames*3);
    assert(bus.queue(page,3,80));
    bus.sent(slots);
    assert(slots[0]>4000*65536 && slots[2*frames-2]==4000*65536);
    bus.sent(slots);
    assert(bus.queue(page,3,80));
    bus.sent(slots);
    assert(bus.queue(page,3,60));
    bus.sent(slots);
    assert(slots[2*frames-1]==3000*65536);
    bus.sent(slots); bus.sent(slots);
    assert(bus.render().pages==3 && bus.render().empty==1 && bus.render().late==1);
    bus.sent(slots);
    bus.available(3,frames*4);
    assert(bus.queue(page,3,60));
    bus.sent(slots); bus.sent(slots); bus.sent(slots);
    assert(bus.render().pages==4 && bus.render().late==1 && bus.render().empty==4);

    // The last odd sample of one page interpolates across the next page;
    // at the end of the clip the next announcement must not leak in.
    Prompt a;
    int16_t input[frames]{}, out[frames]{};
    input[59]=600; input[60]=800; input[119]=900;
    a.start(Action::Unavailable,{reinterpret_cast<const uint8_t*>(input),sizeof input,true});
    assert(a.next(16,out) && out[118]==600 && out[119]==700);
    a.accepted(16);
    assert(a.next(17,out) && out[0]==800 && out[119]==450);
    a.accepted(17);
    assert(!a.done(20) && a.done(21));
}

static void prompts() {
    int16_t onePage[frames];
    Prompt p;
    p.start(Action::Ready,{});
    for (int k=0;k<16;k++) {
        assert(p.next(40+k,onePage));
        p.accepted(40+k);
    }
    assert(!p.next(56,onePage) && p.done(59));
    p.start(Action::Offline,{});
    assert(!p.next(15,onePage));
    assert(p.next(16,onePage));
    assert(*std::max_element(onePage,onePage+frames)>1000);
    for (int k=0;k<50;k++) {
        assert(p.next(16+k,onePage));
        p.accepted(16+k);
    }
    assert(!p.next(66,onePage) && !p.done(68) && p.done(69));
    int16_t clip[frames*2]{};
    clip[frames+1]=1920;
    p.start(Action::Unavailable,{reinterpret_cast<const uint8_t*>(clip),sizeof clip});
    assert(p.next(16,onePage) && onePage[1]==0);
    p.accepted(16);
    assert(p.next(17,onePage) && onePage[1]==1920);
    p.accepted(17);
    assert(!p.next(17,onePage) && !p.done(20) && p.done(21));
}

static void detectorFrames() {
    VadFrames frames;
    assert(!frames.reset(0) && !frames.reset(1025));
    for (unsigned hop : {160u, 320u, 480u, 512u}) {
        assert(frames.reset(hop));
        int16_t in[320]{};
        unsigned seen=0;
        for (int packet=0;packet<13;packet++) {
            for (int j=0;j<320;++j) in[j]=int16_t(packet*320+j);
            frames.feed(in,sizeof(in)/sizeof(*in),[&](int16_t* pcm) {
                assert((reinterpret_cast<uintptr_t>(pcm)&15u)==0);
                for (unsigned j=0;j<hop;++j) assert(pcm[j]==int16_t(seen++));
                pcm[0]=-1; // A detector may alter its input. Never give it uplink storage.
            });
            for (int j=0;j<320;++j) assert(in[j]==int16_t(packet*320+j));
        }
        assert(seen==13*320/hop*hop);
        assert(frames.reset(320));
        frames.feed(in,sizeof(in)/sizeof(*in),[&](int16_t* pcm) { assert(pcm[0]==12*320); });
    }
    std::puts("VADNet sample chronology, non-divisor hop, epoch reset and uplink isolation OK");
}

static void detectorBackpressure() {
    VadInbox::Storage storage{};
    VadInbox box;
    box.bind(storage);
    VadInbox::Hop work{};
    alignas(16) int16_t frame[512]{};
    assert(!box.take(work));
    // The measured worst-case observer stall is several 32ms hops.
    for (int i=1;i<=6;++i) {
        std::fill_n(frame,512,int16_t(i));
        assert(box.push(frame,512)==0 && frame[0]==i);
    }
    for (int i=1;i<=6;++i) {
        assert(box.take(work) && work.count==512);
        assert(work.samples[0]==i && work.samples[511]==i);
    }
    assert(!box.take(work));
    for (unsigned i=1;i<=VadInbox::capacity+1;++i) {
        std::fill_n(frame,512,int16_t(i));
        assert(box.push(frame,512)==(i<=VadInbox::capacity?0u:VadInbox::capacity));
    }
    bool stale=false;
    box.commit(work,[&]{ stale=true; });
    assert(!stale);
    assert(box.take(work) && work.clean && work.count==512);
    assert(work.samples[0]==int(VadInbox::capacity+1));
    assert(reinterpret_cast<uintptr_t>(work.samples)%16==0);
    unsigned observed=0;
    box.commit(work,[&]{++observed;});
    assert(observed==1 && !box.take(work));
    assert(!box.push(frame,512) && box.take(work) && !work.clean);
    // An inference finishing after mute must not update the next call.
    box.reset();
    box.commit(work,[&]{++observed;});
    assert(observed==1);
    assert(box.take(work) && work.clean && work.count==0);
    assert(!box.push(frame,512));
    box.reset();
    frame[0]=42;
    assert(!box.push(frame,512) && box.take(work));
    assert(work.clean && work.count==512 && work.samples[0]==42);
    box.commit(work,[&]{++observed;});
    assert(observed==2);
    std::puts("VADNet observer: bounded replacement, reset, late result and fresh generation OK");
}

static void commandActivity() {
    // VAD opens the local recognizer only. It must see the full onset exactly
    // once, even when its 240 ms history cuts across a 32 ms VAD hop.
    CommandAudio window{};
    int16_t src[512];
    int before=0, received=0, stop=0;
    auto feed=[&](bool speak) {
        for (int i=0;i<512;++i) src[i]=int16_t((before+i)%32000);
        const bool ended=window.push(src,512,speak,[&](const int16_t* pcm,unsigned n){
            for (unsigned i=0;i<n;++i) {
                assert(pcm[i]==(1280+received)%32000);
                ++received;
            }
        });
        stop+=ended;
        before+=512;
    };
    for (int i=0;i<10;++i) feed(false);
    assert(!received && !stop);
    feed(true);
    assert(received==3840+512);
    for (int i=0;i<7;++i) feed(false);
    feed(true);
    for (int i=0;i<20;++i) feed(false);
    assert(stop==1 && received==3840+29*512);
    feed(false);
    window.clear();
    int sent=0;
    window.push(src,512,true,[&](const int16_t*,unsigned n){sent+=int(n);});
    assert(sent==512); // no stale samples across epochs
    // Invalidate a window during hangover, as on mute/reconnect.
    window.push(src,512,false,[&](const int16_t*,unsigned n){sent+=int(n);});
    assert(sent==1024);
    window.clear();
    for (int i=0;i<256;++i)
        window.push(src,512,false,[&](const int16_t*,unsigned n){sent+=int(n);});
    assert(sent==1024); // 8.192 seconds of silence cause zero MN submissions
    window.push(src,512,true,[&](const int16_t*,unsigned n){sent+=int(n);});
    assert(sent==1024+3840+512);
}

int main() {
    commandActivity();
    detectorBackpressure();
    detectorFrames();
    int16_t before=-32768;
    for (int x=-32768;x<=32767;x++) {
        const int16_t y=nearSample(int16_t(x));
        assert(y>=before);
        if (std::abs(x)<=4096) assert(y==4*x);
        before=y;
    }
    assert(nearSample(32767)>32000 && nearSample(-32768)<-32000);
    localControls();
    localPlayback();
    mediaEdge();
    std::puts("Device window, timeout, volume, calibrated voltage, prompt edges and gap attribution OK");
    prompts();
    std::puts("Offline local prompt, TX priming, playback fence and retry OK");
    deliveredPages();
    echoAndCapture();
    alignment();
    remeasure();
    std::puts("TX completions, stereo slots, overflow, gap, MLS calibration and 24k/16k MR OK");
    switches();
    callBoundaries();
    std::puts("Voice86 key/power, offline, IP without VFS, fresh call boundary OK");
}
