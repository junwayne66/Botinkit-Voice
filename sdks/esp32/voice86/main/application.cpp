#include "audio.hpp"
#include "network.hpp"
#include "driver/usb_serial_jtag.h"
#include "esp_chip_info.h"
#include "esp_flash.h"
#include "esp_ota_ops.h"
#include "esp_psram.h"
#include "esp_random.h"
#include "esp_system.h"
#include "esp_timer.h"
#include "esp_heap_caps.h"
#include <atomic>
#include <cstdio>
#include <cstring>

namespace voice86 {
namespace {
Power power;
Control control;
Network network;
AudioPort port{power};
CallAudio audio{control,port};
vfs::Device device;
Request request;
char nonce[17]{};
bool usb=false;
TaskHandle_t dsp=nullptr, observer=nullptr;
std::atomic<int> vadReady{-1};
DRAM_ATTR std::atomic<unsigned> allocFailures{0}, dmaFailures{0};

// The heap callback must not allocate, log, or wait on the media thread.
void IRAM_ATTR failedAllocation(size_t, uint32_t caps, const char*) {
    allocFailures.fetch_add(1, std::memory_order_relaxed);
    if (caps & MALLOC_CAP_DMA) dmaFailures.fetch_add(1, std::memory_order_relaxed);
}

int calibrated=-1;
unsigned slot=0, presses=0;
Ticket inUse;
const char* last="idle";

uint32_t now() { return uint32_t(esp_timer_get_time()/1000); }

bool targetMatches() {
    esp_chip_info_t chip{};
    esp_chip_info(&chip);
    uint32_t bytes=0;
    if (chip.model!=CHIP_ESP32S3 || esp_flash_get_physical_size(nullptr,&bytes)!=ESP_OK ||
        bytes!=8*1024*1024 || !esp_psram_is_initialized() || esp_psram_get_size()!=8*1024*1024)
        return false;
    struct Entry { const char* label; uint8_t type,sub; uint32_t address,size; };
    constexpr Entry entries[]={
        {"nvs",1,2,0x9000,0x5000},{"otadata",1,0,0xe000,0x2000},
        {"app0",0,16,0x10000,0x330000},{"app1",0,17,0x340000,0x330000},
        {"spiffs",1,0x82,0x670000,0x180000},{"coredump",1,3,0x7f0000,0x10000}
    };
    for (const auto& e:entries) {
        const auto* p=esp_partition_find_first(esp_partition_type_t(e.type),esp_partition_subtype_t(e.sub),e.label);
        if (!p || p->address!=e.address || p->size!=e.size || (e.sub==2 && p->readonly)) return false;
    }
    const auto* boot=esp_ota_get_running_partition();
    if (!boot || (boot->address!=0x10000 && boot->address!=0x340000)) return false;
    slot=boot->address==0x340000;
#ifdef VOICE86_V8_OTA1
    return slot==1;
#else
    return true;
#endif
}

void reply(const char* text) {
    if (!usb) return;
    char line[1200];
    const int len=std::snprintf(line,sizeof line,"BV86 %s\n",text);
    if (len>0 && size_t(len)<sizeof line) usb_serial_jtag_write_bytes(line,len,0);
}

void setupRequest(uint32_t ms) {
    if (request.is('Q',"voice86-b57p")) {
        std::snprintf(nonce,sizeof nonce,"%08lx%08lx",(unsigned long)esp_random(),(unsigned long)esp_random());
        char info[1184];
        multi_heap_info_t dma{};
        heap_caps_get_info(&dma,MALLOC_CAP_INTERNAL|MALLOC_CAP_DMA);
        const auto m=audio.metrics();
        const auto vad=audio.activity();
        const auto writes=device.writeStats();
        const auto tx=port.rendered();
        const auto& rx=port.receivedAudio();
        const auto& [a,b]=port.peaks();
        const int len=std::snprintf(info,sizeof info,
            "voice86-b57p %s store=%u damaged=%u saved=%u ip=%u route=%u ticket=%u call=%u state=%s lag24=%d gaps=%lu age=%lu lis=%d heap=%u dma=%u dmafree=%u dmamax=%u oom=%u oomdma=%u dsp=%u"
            " slot=%u up=%lu key=%u cue=%u mic=%u tx=%lu probe=%d afe=%u"
            " la=%d ca=%d sa=%d da=%d ma=%d ra=%d lb=%d cb=%d sb=%d db=%d mb=%d rb=%d xa=%d xb=%d"
            " mpp=%d rpp=%d io=%u sent=%lu wait=%lu fail=%u chunk=%u full=%lu stall=%lu vd=%d vh=%u vn=%u vs=%u ve=%u vu=%u vskip=%u emax=%u nmax=%u vstack=%u"
            " re=%u rf=%u rl=%u rn=%u rs=%u rmax=%u rq=%u te=%d tf=%u tl=%u tp=%u tz=%u tc=%u late=%u poll=%u"
            " mn=%d mnu=%u mnn=%u local=%u isolate=%u level=%d mv=%d wake=%u hits=%u cmd=%u",
            nonce,network.storage(),network.damaged(),network.saved(),network.ip(),network.hasRoute,!!network.ticket.value[0],
            control.busy(),last,calibrated,(unsigned long)m.gaps,(unsigned long)m.maxAgeMs,power.standby(),
            unsigned(heap_caps_get_minimum_free_size(MALLOC_CAP_INTERNAL|MALLOC_CAP_8BIT)),
            unsigned(dma.minimum_free_bytes),unsigned(dma.total_free_bytes),unsigned(dma.largest_free_block),
            allocFailures.load(std::memory_order_relaxed),dmaFailures.load(std::memory_order_relaxed),
            unsigned(uxTaskGetStackHighWaterMark(dsp)),
            slot,(unsigned long)ms,presses,port.promptStatus(),port.capturing(),
            (unsigned long)port.renderedBlocks(),port.probeStatus(),unsigned(m.lastWorkerFault),
            a.lag,a.correlation,a.rival,a.dc,a.rms,a.ref,b.lag,b.correlation,b.rival,b.dc,b.rms,b.ref,
            a.rivalLag,b.rivalLag,
            port.micSwing(),port.refSwing(),unsigned(audio.error()),
            (unsigned long)writes.audioFrames,(unsigned long)writes.maxWriteMs,unsigned(writes.failed),
            unsigned(m.chunk),(unsigned long)m.inputOverruns,(unsigned long)m.stalls,
            vadReady.load(),vad.hop,vad.total,vad.speech,vad.starts,vad.peakUs,
            vad.skipped,vad.aecUs,vad.nsUs,unsigned(uxTaskGetStackHighWaterMark(observer)),
            unsigned(rx.epoch),unsigned(rx.firstMs),unsigned(rx.lastMs),unsigned(rx.packets),unsigned(rx.samples),
            unsigned(rx.longestMs),unsigned(rx.highWater),tx.epoch,unsigned(tx.first),unsigned(tx.last),
            unsigned(tx.pages),unsigned(tx.empty),unsigned(tx.limited),unsigned(tx.late),port.maxPoll(),
            audio.commandStatus(),audio.commandTime(),audio.commandFrames(),audio.local(),
            audio.isolated(),audio.level(),power.measuredMv(),audio.prefixes(),audio.hits(),audio.lastCommand());
        reply(len>0 && size_t(len)<sizeof info ? info : "FAIL status");
    } else {
        reply((control.busy() || audio.local() || port.prompting()) ? "FAIL busy" : network.command(request,nonce,ms));
        nonce[0]=0;
    }
}

void receiveUsb(uint32_t ms) {
    static uint32_t previous=0;
    if (request.partial() && ms-previous>2000) request.clear();
    uint8_t bytes[256];
    const auto n=usb_serial_jtag_read_bytes(bytes,sizeof bytes,0);
    if (n<=0) return;
    previous=ms;
    for (int i=0;i<n;i++) {
        const auto rc=request.push(bytes[i]);
        if (rc==Request::Partial) continue;
        if (rc==Request::Complete) setupRequest(ms);
        request.clear();
        if (rc==Request::Invalid) break;
    }
    eraseMemory(bytes,sizeof bytes);
}

void end(Action why) {
    control.finish(why);
    device.hangup();
    network.callMode(false);
    network.ticket.clear();
    inUse.clear();
    if (why==Action::Offline) last="offline";
    else if (why==Action::Unavailable) last="unavailable";
    else if (why==Action::AudioError) last="audio_fault";
    else last="ended";
    if (power.enabled() && !sleepRequested()) port.prompt(why);
}

void pressed() {
    ++presses;
    if (audio.local()) {
        audio.shutdown();
        last="ended";
        return;
    }
    if (port.prompting()) port.shutdown();
    if (!control.busy() && !power.arm()) { last="power_blocked"; return; }
    const auto a=control.press(network.ip(),network.hasRoute && network.ticket.value[0],now());
    if (a==Action::Local || a==Action::LocalUnavailable) {
        if (vadReady!=1 || audio.commandStatus()!=1) { end(Action::AudioError); return; }
        last="local";
        audio.startLocal(now(),a==Action::LocalUnavailable);
        return;
    }
    if (a!=Action::Dial) { end(a); return; }
    if (vadReady!=1 || audio.commandStatus()!=1) { end(Action::AudioError); return; }
    last="dialing";
    calibrated=-1;
    audio.clearError();
    const auto& r=network.route;
    inUse=network.ticket;
    network.ticket.clear();
    if (!network.callMode(true) || !device.begin({r.uri,r.device,inUse.value,r.pem},audio))
        end(Action::Unavailable);
}

void advance() {
    if (!power.enabled()) { end(Action::AudioError); return; }
    if (!network.ip()) { end(Action::Offline); return; }
    if (!device.poll() || device.state()==vfs::State::Offline) {
        end(audio.failed()?Action::AudioError:Action::Unavailable);
        return;
    }
    const auto a=control.update(network.ip(),device.state()==vfs::State::Active,now());
    if (a==Action::Ready) last="aligning";
    else if (a!=Action::None) { end(a); return; }
    if (port.capturing()) {
        calibrated=port.lag();
        last=device.playing() ? "playing" : "active";
    }
}

void run() {
    usb_serial_jtag_driver_config_t cfg=USB_SERIAL_JTAG_DRIVER_CONFIG_DEFAULT();
    cfg.rx_buffer_size=8192;
    cfg.tx_buffer_size=1536;
    usb=usb_serial_jtag_driver_install(&cfg)==ESP_OK;
    if (!targetMatches()) { reply("FAIL target"); return; }
    if (!power.begin()) { reply("FAIL power"); return; }
    if (sleepRequested()) { power.sleep(); esp_restart(); }
    if (heap_caps_register_failed_alloc_callback(failedAllocation)!=ESP_OK) {
        reply("FAIL counters");
        return;
    }
    if (xTaskCreatePinnedToCore([](void*) {
            vadReady=audio.prepare()?1:0;
            for (;;) {
                ulTaskNotifyTake(pdFALSE,portMAX_DELAY);
                audio.observe();
            }
        },"voice86-vad",10240,nullptr,1,&observer,tskNO_AFFINITY)!=pdPASS ||
        xTaskCreatePinnedToCore([](void*) {
            unsigned busy=0;
            for (;;) {
                const auto tick=xTaskGetTickCount();
                if (audio.process()) xTaskNotifyGive(observer);
                // Drain a short burst, then give CPU1 idle time even under overload.
                if (xTaskGetTickCount()==tick || ++busy==4) {
                    busy=0;
                    vTaskDelay(1);
                }
            }
        },"voice86-afe",10240,nullptr,10,&dsp,1)!=pdPASS) {
        reply("FAIL worker");
        return;
    }
    // Refill before the spare page drains. Reserve CPU1 for the 16 ms AEC hop
    // even when both TLS workers and the radio are active.
    vTaskPrioritySet(nullptr,8);
    network.begin();
    Key key;
    for (;;) {
        if (sleepRequested()) {
            power.off();
            control.finish(Action::Hangup);
            if (audio.local()) audio.shutdown();
            device.hangup();
            inUse.clear();
            if (port.prompting()) port.shutdown();
            network.close();
            request.clear();
            power.sleep();
            esp_restart();
        }
        if (key.release(!gpio_get_level(keyPin),now())) pressed();
        if (!port.prompting()) {
            if (const auto* status=network.tick(now())) reply(status);
        }
        if (audio.local()) {
            if (!power.enabled() || !audio.stepLocal(now())) {
                audio.shutdown();
                last="audio_fault";
                if (power.enabled()) port.prompt(Action::AudioError);
            } else if (!audio.local()) last="ended";
        } else if (control.busy()) advance();
        else if (port.prompting()) port.pumpPrompt();
        if (usb) receiveUsb(now());
        vTaskDelay(pdMS_TO_TICKS(1));
    }
}
} // namespace
} // namespace voice86
extern "C" void app_main() { voice86::run(); }
