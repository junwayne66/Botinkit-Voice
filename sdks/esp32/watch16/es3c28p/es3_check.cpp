#include "es3_check.hpp"
#include "es3_audio.hpp"
#include "es3_route.hpp"
#include "display_task.hpp"
#include "esp_sr.hpp"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "provision.hpp"
#include "ws206_mr.hpp"
#include <atomic>
#include <mutex>
#include <cstdio>
#include <memory>
#include <new>

namespace voice_board {
namespace {
using namespace probe;
using Sink=void(*)(const char*);
using vfs::afe::Pipeline;
using vfs::afe::Block;
static_assert(Bus206::rate==24000 && Bus206::block==120 && Block::capacity==160);

template<class... T> void emit(Sink sink,const char* fmt,T... values) {
    char line[188];
    int n=std::snprintf(line,sizeof line,fmt,values...);
    if (n>0 && n<int(sizeof line)) sink(line);
}

struct Calibration {
    static constexpr unsigned start[3]={9600,21600,33600};
    Trial trial[3]{};
    Stats floor;
    unsigned read=0, written=0, reads=0, elapsed=0, dma=0;
    Bus206::Input input[Bus206::block]{};
    Bus206::Output output[Bus206::block]{};
    ~Calibration() { watch::wipe(this,sizeof *this); }
    bool run(Bus206& bus) {
        if (!bus.capture(true)) return false;
        const auto begin=esp_timer_get_time();
        const auto head=bus.completedBlocks();
        while (read<39600) {
            elapsed=unsigned((esp_timer_get_time()-begin)/1000);
            dma=bus.completedBlocks()-head;
            if (voice_ui::cancelled() || elapsed>2300) return false;
            ++reads;
            const int n=bus.read(input,Bus206::block);
            if (n<0) return false;
            for (int i=0;i<n;++i,++read) {
                if (read>=2400 && read<4800) floor.add(input[i].mic1);
                for (int j=0;j<3;++j) {
                    const auto k=read-start[j];
                    if (k<count) {
                        trial[j].m[k]=input[i].mic1;
                        trial[j].r[k]=input[i].reference;
                    }
                }
            }
            for (unsigned i=0;i<Bus206::block;++i) {
                const unsigned pos=written+i;
                const int ramp=std::clamp(std::min(int(pos)-6000,37500-int(pos)),0,480);
                const auto s=int16_t(tone[pos%period]*ramp/480);
                output[i]={s,s};
            }
            const int accepted=bus.write(output,Bus206::block);
            if (accepted<0) return false;
            written+=unsigned(accepted);
            vTaskDelay(1);
        }
        return bus.flushOutput() && bus.capture(false) && written>=37500;
    }
};

bool calibrate(Bus206& bus,Sink sink,int& lead) {
    auto c=std::unique_ptr<Calibration>(new(std::nothrow) Calibration);
    if (!c) return false;
    const bool ok=c->run(bus);
    // A successful run has stopped RX and muted PA. Keep the codec warm for
    // the second phase of this tap. The tap owner always shuts it down.
    if (!ok) bus.shutdown();
    emit(sink,"PROBE samples=%u tx=%u floor=%u clean=%u elapsed_ms=%u dma=%u polls=%u",
         c->read,c->written,c->floor.rms(),unsigned(ok),c->elapsed,c->dma,c->reads);
    if (!ok) return false;
    Result a[3];
    for (int j=0;j<3;++j) {
        a[j]=c->trial[j].measure();
        auto& r=a[j];
        emit(sink,"LAG i=%d m=%u r=%u peak_m=%u peak_r=%u clips=%u tx_corr=%d mr_corr=%d lead=%d valid=%u second=%d alt_corr=%d",
             j,r.mic.rms(),r.ref.rms(),r.mic.peak,r.ref.peak,r.mic.clipped+r.ref.clipped,
             r.txSimilarity,r.similarity,r.lead,unsigned(r.valid),r.second,r.secondScore);
        vTaskDelay(1);
    }
    return selectLead(a[0],a[1],a[2],lead);
}

// Phase labels describe stimulus, not proof of a person speaking.
// Quiet, far warm-up, far steady, near window, overlap window, near tail.
constexpr unsigned endMs=5500;
unsigned phase(unsigned ms) {
    return ms<300 ? 0 : ms<1500 ? 1 : ms<2800 ? 2 : ms<3600 ? 3 : ms<4900 ? 4 : 5;
}
int16_t farSignal(unsigned pos,unsigned rate) {
    const int ms=int(pos*1000u/rate);
    const auto part=phase(ms);
    if (part!=1 && part!=2 && part!=4) return 0;
    const int edge=part==4 ? std::min(ms-3600,4900-ms) : std::min(ms-300,2800-ms);
    // Amplitude-modulated, non-periodic speech-band excitation with soft edges.
    auto x=[](uint32_t i) {
        i*=0x9e3779b9u;
        i=(i^(i>>16))*0x85ebca6bu;
        return int(i>>20)-2048;
    };
    const int level=60+std::abs(40-(ms%160)/2);
    return int16_t((x(pos)+2*x(pos-1)+x(pos-2))*level*std::min(edge,20)/2400);
}

struct Meter {
    Stats mic,ref,echo,ns,frame;
    Marker input,postAec,output,finalTone;
    Stats uplink;
    unsigned uplinkHits=0, uplinkPeak=0;
    unsigned maxIn=0,maxOut=0,hits=0;
    int first=-1,out=-1;
};

// Observe the exact NS input, after the production MR AEC chunk reblocking.
struct Metered final : vfs::afe::Backend {
    vfs::afe::EspSr sr;
    Meter groups[6]{};
    unsigned frames=0;
    bool reset() override { return sr.reset(); }
    void close() override { sr.close(); }
    vfs::afe::Format format() const override { return sr.format(); }
    bool echo(const int16_t* mr,int16_t* mono) override { return sr.echo(mr,mono); }
    void denoise(int16_t* mono,int16_t* out) override {
        auto& g=groups[phase(frames*20)];
        g.echo.add(mono,320);
        g.postAec.add(mono);
        g.postAec.add(mono+160);
        sr.denoise(mono,out);
        g.ns.add(out,320);
        g.output.add(out);
        g.output.add(out+160);
        Stats level;
        level.add(out,320);
        g.maxOut=std::max(g.maxOut,level.rms());
        // Same 20 ms energy check as VFS capture.feed, for observation only.
        if (level.power>=500ULL*500*320) ++g.hits;
        if (g.out<0 && std::any_of(out,out+320,[](int s){return std::abs(s)>=200;})) g.out=int(frames)*20;
        ++frames;
    }
};

struct TrialRun {
    Metered dsp;
    Es3Uplink uplink{dsp};
    Pipeline pipe{uplink};
    Block input{};
    alignas(16) int16_t clean[320]{};
    int16_t speaker[Bus206::block]{};
    unsigned blocks=0,written=0,maxUs=0;
    // 4 × 10 ms as in the call worker. Only the main task touches I2S.
    std::mutex lock;
    vfs::Ring<Block,4> fifo;
    std::atomic<bool> complete{false},joined{false},fault{false};
    unsigned received=0,depth=0,gapUs=0,dma=0;
    enum class Stop { Ok, Start, Cancel, Timeout, RxOverflow, RxError, Queue, Tx, Dsp, Drain };
    ~TrialRun() {
        watch::wipe(&input,sizeof input);
        watch::wipe(clean,sizeof clean);
    }
    void synthetic(Block& src) {
        src.micFirst=src.refFirst=received*160;
        for (unsigned i=0;i<160;++i) {
            const unsigned k=received*160+i;
            const int p=phase(k/16);
            src.ref[i]=farSignal(k,16000);
            const int far=k<32 ? 0 : farSignal(k-32,16000)/2;
            const int near=p>=3 ? (int((k*337u)%8000)-4000)/2 : 0;
            src.mic[i]=int16_t(near+far);
        }
    }
    bool process() {
        auto& g=dsp.groups[phase(10*blocks)];
        g.mic.add(input.mic,160);
        g.input.add(input.mic);
        g.frame.add(input.mic,160);
        if (g.frame.samples==320) {
            g.maxIn=std::max(g.maxIn,g.frame.rms());
            g.frame={};
        }
        g.ref.add(input.ref,160);
        if (g.first<0 && std::any_of(input.mic,input.mic+160,[](int s){return std::abs(s)>=200;}))
            g.first=int(blocks)*10;
        const auto begin=esp_timer_get_time();
        uint64_t first=0;
        if (!pipe.push(1,input.micFirst,input.mic,input.refFirst,input.ref,160)) return false;
        const auto ready=pipe.poll(1,clean,first);
        if (ready<0) return false;
        if (ready) {
            // Match the exact frame counted by Metered before the board gain.
            auto& out=dsp.groups[phase((dsp.frames-1)*20)];
            out.uplink.add(clean,320);
            out.finalTone.add(clean);
            out.finalTone.add(clean+160);
            Stats level;
            level.add(clean,320);
            out.uplinkPeak=std::max(out.uplinkPeak,level.rms());
            if (level.power>=500ULL*500*320) ++out.uplinkHits;
        }
        maxUs=std::max(maxUs,unsigned(esp_timer_get_time()-begin));
        ++blocks;
        return true;
    }
    static void worker(void* ctx) {
        auto& t=*static_cast<TrialRun*>(ctx);
        for (;;) {
            bool available=false;
            {
                std::lock_guard<std::mutex> guard(t.lock);
                if (t.fifo.size()) {
                    auto& slot=t.fifo.pop();
                    t.input=slot;
                    slot={};
                    available=true;
                } else if (t.complete.load()) break;
            }
            if (available && !t.process()) { t.fault=true; break; }
            vTaskDelay(1);
        }
        t.joined=true;
        vTaskDelete(nullptr);
    }
    Stop acquire(Mr206* port,Block& in) {
        if (port && !port->capture(true)) return Stop::Start;
        const auto start=esp_timer_get_time();
        const auto head=port ? port->completedBlocks() : 0;
        auto last=start;
        while (received<endMs/10) {
            const auto now=esp_timer_get_time();
            gapUs=std::max(gapUs,unsigned(now-last));
            last=now;
            if (fault.load()) return Stop::Dsp;
            if (voice_ui::cancelled()) return Stop::Cancel;
            if (now-start>6500000) return Stop::Timeout;
            int n=0;
            if (port) {
                dma=port->completedBlocks()-head;
                n=port->read(in);
                if (n==-1) return Stop::RxOverflow;
                if (n<0 || (n && n!=160)) return Stop::RxError;
            } else if (now-start>=received*10000LL) {
                synthetic(in);
                n=160;
            }
            if (n) {
                std::lock_guard<std::mutex> guard(lock);
                if (fifo.full()) return Stop::Queue;
                fifo.push()=in;
                ++received;
                depth=std::max(depth,unsigned(fifo.size()));
            }
            if (port) {
                for (unsigned i=0;i<Bus206::block;++i) speaker[i]=farSignal(written+i,24000);
                int sent=port->write(reinterpret_cast<const uint8_t*>(speaker),sizeof speaker);
                if (sent<0) return Stop::Tx;
                written+=unsigned(sent)/2;
            }
            vTaskDelay(1);
        }
        if (port && (!port->flushOutput() || !port->capture(false) || written<endMs*24-480))
            return Stop::Drain;
        return Stop::Ok;
    }
    bool run(Mr206* port,Sink sink) {
        if (xTaskCreatePinnedToCore(worker,"check-afe",12288,this,5,nullptr,1)!=pdPASS)
            return false;
        Block in{};
        if (port) sink("SYNC");
        auto stop=acquire(port,in);
        if (port) port->shutdown();
        watch::wipe(&in,sizeof in);
        complete=true;
        while (!joined.load()) vTaskDelay(1);
        while (fifo.size()) fifo.pop()={};
        if (fault.load()) stop=Stop::Dsp;
        emit(sink,"IO rx=%u tx=%u dma=%u peak_queue=%u max_gap_us=%u stop=%u",
             received,written,dma,depth,gapUs,unsigned(stop));
        return stop==Stop::Ok;
    }
    bool finish(Sink sink) {
        for (unsigned i=0;i<6;++i) {
            auto& g=dsp.groups[i];
            emit(sink,"BAND i=%u n=%u out=%u m=%u r=%u aec=%u ns=%u peak=%u clip_m=%u clip_r=%u clip_ns=%u first=%d after=%d in_peak=%u out_peak=%u hits=%u",
                i,g.mic.samples,g.ns.samples,g.mic.rms(),g.ref.rms(),g.echo.rms(),g.ns.rms(),
                g.mic.peak,g.mic.clipped,g.ref.clipped,g.ns.clipped,g.first,g.out,
                g.maxIn,g.maxOut,g.hits);
            emit(sink,"TONE i=%u mic=%u aec=%u ns=%u peak_m=%u peak_a=%u peak_n=%u start_m=%d start_a=%d start_n=%d",
                i,g.input.rms(),g.postAec.rms(),g.output.rms(),g.input.peak,g.postAec.peak,
                g.output.peak,g.input.firstMs,g.postAec.firstMs,g.output.firstMs);
            emit(sink,"LEVEL i=%u samples=%u rms=%u peak=%u clip=%u max_frame=%u hits=%u tone=%u start=%d",
                i,g.uplink.samples,g.uplink.rms(),g.uplink.peak,g.uplink.clipped,g.uplinkPeak,
                g.uplinkHits,g.finalTone.rms(),g.finalTone.firstMs);
            if (g.uplink.samples!=g.ns.samples || !g.uplink.samples) return false;
        }
        const auto expected=blocks*160/pipe.chunk()*pipe.chunk()/320;
        return blocks==endMs/10 && dsp.frames==expected &&
               dsp.groups[2].ref.rms()>=5 && dsp.groups[4].ref.rms()>=5 &&
               dsp.groups[2].mic.rms()>=5 && dsp.groups[4].mic.rms()>=5;
    }
};
} // namespace

bool es3Check(Bus206* bus,Sink sink) {
    int lead=0;
    if (bus && !calibrate(*bus,sink,lead)) {
        sink("FAIL unverified_route");
        return false;
    }
    std::unique_ptr<Mr206> port;
    if (bus) {
        const auto p=es3InputPath();
        emit(sink,"CODEC power=%d mic=%d scale=%d ramp=%d osr=%d reference=%d",
             p.power,p.mic,p.scale,p.ramp,p.osr,p.reference);
        // Only this short, local trial consumes this calibration. No audio uplink.
        port.reset(new(std::nothrow) Mr206(*bus,{[] {return true;},es3FirstFrame,lead}));
        if (!port) return false;
    }
    auto t=std::unique_ptr<TrialRun>(new(std::nothrow) TrialRun);
    if (!t || !t->pipe.begin(1,true)) {
        sink("FAIL dsp_init");
        return false;
    }
    const auto begin=esp_timer_get_time();
    const bool ok=t->run(port.get(),sink);
    emit(sink,"DSP physical=%u chunk=%u lead=%d blocks=%u frames=%u error=%u max_us=%u elapsed_ms=%u",
        unsigned(bus!=nullptr),unsigned(t->pipe.chunk()),lead,t->blocks,t->dsp.frames,
        unsigned(t->pipe.error()),t->maxUs,unsigned((esp_timer_get_time()-begin)/1000));
    return ok && t->finish(sink);
}
} // namespace voice_board
