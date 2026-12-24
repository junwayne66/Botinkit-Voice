// Only the isolated watch16 project links this application. Only ES3 has an opt-in saved station.
#include "provision.hpp"
#include "ota_slot.hpp"
#include "display_task.hpp"
#if defined(VFS_ES3C28P)
#include "es3_bus.hpp"
#include "es3_audio.hpp"
#include "es3_check.hpp"
#include "es3_store.hpp"
#include "esp_system.h"
#include "es3_panel.hpp"
#else
#include "ws206_mount.hpp"
#endif
#include "ws206_mr.hpp"
#include "esp_sr.hpp"
#include "bench.hpp"
#include "driver/usb_serial_jtag.h"
#include "esp_chip_info.h"
#include "esp_event.h"
#include "esp_flash.h"
#include "esp_heap_caps.h"
#include "esp_netif.h"
#include "esp_netif_sntp.h"
#include "esp_ota_ops.h"
#include "esp_psram.h"
#include "esp_random.h"
#include "esp_timer.h"
#include "esp_wifi.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include <atomic>
#include <cstdio>
#include <cstring>
#include <memory>
#include <new>

namespace {
using namespace watch;
using voice_board::Bus206;
Request request;
Profile profile{};
enum class Mode { Idle, Near, Sweep, Talk, Wifi, Acoustic, Dsp, Save, Forget, Info };
#if defined(VFS_ES3C28P)
Station candidate;
#endif
Mode mode=Mode::Idle;
uint32_t ms() { return uint32_t(esp_timer_get_time()/1000); }

// Only constant status codes, resource counters and a ticket challenge go to USB.
template<class... Args> void status(const char* format,Args... args) {
    char line[192];
    int n=std::snprintf(line,sizeof line,format,args...);
    if (n>0 && n<int(sizeof line)-1) {
        line[n++]='\n';
        usb_serial_jtag_write_bytes(line,n,pdMS_TO_TICKS(10));
    }
}

void status(const char* message) { status("%s",message); }

bool targetMatches() {
    esp_chip_info_t chip{};
    esp_chip_info(&chip);
    uint32_t bytes=0,id=0;
    const auto* slot=esp_ota_get_running_partition();
    const auto* peer=esp_partition_find_first(ESP_PARTITION_TYPE_APP,
        ESP_PARTITION_SUBTYPE_OTA(1-WATCH_OTA_INDEX),nullptr);
    const auto view=[](const esp_partition_t& p) -> Slot {
        return {p.label,unsigned(p.type),unsigned(p.subtype),p.address,p.size,p.encrypted,p.readonly};
    };
    return chip.model==CHIP_ESP32S3 && chip.revision==2 &&
        esp_flash_get_physical_size(nullptr,&bytes)==ESP_OK && bytes==16U*1024*1024 &&
        esp_flash_read_id(nullptr,&id)==ESP_OK && id==flashId &&
        esp_psram_is_initialized() && esp_psram_get_size()==8U*1024*1024 &&
        slot && peer && matchesSlots(view(*slot),view(*peer)) &&
        !esp_partition_find_first(ESP_PARTITION_TYPE_APP,ESP_PARTITION_SUBTYPE_APP_FACTORY,nullptr);
}

bool incoming() {
    static uint32_t last=0;
    if (request.partial() && ms()-last>2000) request.clear();
    uint8_t byte;
    for (unsigned i=0;i<256 && usb_serial_jtag_read_bytes(&byte,1,0)==1;++i) {
        last=ms();
        const auto result=request.push(byte);
        if (result==Request::Complete) return true;
        if (result==Request::Invalid) {
            request.clear();
            status("REJECT frame");
        }
    }
    return false;
}

// The operator may open USB well after boot. A rejected target must remain
// diagnosable without attempting a board mount or an automatic restart.
void rejectTarget(const char* reason="target") {
    for (;;) {
        if (incoming()) {
            request.clear();
            status("FAIL %s",reason);
        }
        vTaskDelay(pdMS_TO_TICKS(20));
    }
}

#if !defined(VFS_ES3C28P)
void waitForMount() {
    // No application GPIO before both the device checks and the operator's board selection.
    for (;;) {
        if (incoming()) {
            const bool bind=request.matches('B',binding);
            const bool query=request.matches('Q',binding);
            request.clear();
            if (bind) return;
            if (query) status("BV16 %s",binding);
            else status("NEED_BOARD");
        }
        vTaskDelay(pdMS_TO_TICKS(10));
    }
}

#endif

std::atomic<bool> offline{false},hasAddress{false};
std::atomic<unsigned> lastReason{0};
void disconnected(void*,esp_event_base_t,int32_t,void* event) {
    lastReason=static_cast<wifi_event_sta_disconnected_t*>(event)->reason;
    hasAddress=false;
    offline=true;
}
void gotAddress(void*,esp_event_base_t,int32_t,void* event) {
    hasAddress=static_cast<ip_event_got_ip_t*>(event)->ip_info.ip.addr!=0;
    offline=false;
    lastReason=0;
}

struct Network {
    bool initialized=false,started=false;
    uint32_t lastTry=0;
    bool begin(const char* name,const char* secret) {
        lastReason=0;
        wifi_init_config_t cfg=WIFI_INIT_CONFIG_DEFAULT();
        if (esp_wifi_init(&cfg)!=ESP_OK) return false;
        initialized=true;
        wifi_config_t sta{};
        std::memcpy(sta.sta.ssid,name,std::strlen(name));
        std::memcpy(sta.sta.password,secret,std::strlen(secret));
        sta.sta.threshold.authmode=WIFI_AUTH_WPA2_PSK;
        const bool ok=esp_wifi_set_storage(WIFI_STORAGE_RAM)==ESP_OK &&
            esp_wifi_set_mode(WIFI_MODE_STA)==ESP_OK &&
            esp_wifi_set_config(WIFI_IF_STA,&sta)==ESP_OK;
        wipe(&sta,sizeof sta);
        if (!ok || esp_wifi_start()!=ESP_OK) return false;
        started=true;
        lastTry=ms();
        offline=false;
        hasAddress=false;
        return esp_wifi_connect()==ESP_OK;
    }
    bool open(bool needClock=true) {
        const bool ok=begin(profile.ssid,profile.password);
        wipe(profile.password,sizeof profile.password);
        return ok && ready(profile.ssid,needClock);
    }
    bool ready(const char* name,bool needClock,bool replace=false) {
        if (!started) return false;
        const auto start=ms();
        // Standalone association has no SNTP, ticket or media path.
        while (!hasAddress) {
            if (ms()-start>=20000 || voice_ui::cancelled()) return false;
            // A transient AP scan miss is recoverable. Do not reattempt an
            // authentication rejection while testing a replacement profile.
            if (replace && offline && lastReason!=WIFI_REASON_NO_AP_FOUND) return false;
            reconnect();
            vTaskDelay(pdMS_TO_TICKS(20));
        }
        wifi_ap_record_t ap{};
        if (esp_wifi_sta_get_ap_info(&ap)!=ESP_OK ||
            std::strcmp(name,reinterpret_cast<const char*>(ap.ssid))!=0) return false;
        if (!needClock) return true;
        esp_sntp_config_t settings=ESP_NETIF_SNTP_DEFAULT_CONFIG(profile.clock);
        if (esp_netif_sntp_init(&settings)!=ESP_OK) return false;
        bool synced=false;
        while (ms()-start<20000 && !voice_ui::cancelled()) {
            reconnect();
            if (esp_netif_sntp_sync_wait(pdMS_TO_TICKS(25))==ESP_OK) {
                synced=true;
                break;
            }
        }
        esp_netif_sntp_deinit();
        return synced;
    }
    void reconnect() {
        if (started && ms()-lastTry>=1000 && offline.exchange(false)) {
            lastTry=ms();
            if (esp_wifi_connect()!=ESP_OK) offline=true;
        }
    }
    void close() {
        if (started) esp_wifi_stop();
        if (initialized) esp_wifi_deinit();
        started=initialized=false;
        hasAddress=false;
    }
    ~Network() { close(); }
};

#if defined(VFS_ES3C28P)
struct HomeNetwork {
    StationStore store;
    Network radio;
    Stored state=Stored::Failed;
    bool restored=false;
    char name[33]{};

    void restore() {
        radio.close();
        restored=false;
        wipe(name,sizeof name);
        Station saved;
        state=store.load(saved);
        if (state==Stored::Present) {
            std::memcpy(name,saved.ssid,sizeof name);
            restored=radio.begin(name,saved.psk); // asynchronous on boot
        }
        wipe(&saved,sizeof saved);
    }
    void replace(const Station& next) {
        if (state==Stored::Failed) { status("FAIL storage"); return; }
        radio.close();
        const bool joined=radio.begin(next.ssid,next.psk) && radio.ready(next.ssid,false,true);
        if (!joined) {
            restore(); // The previous profile has not been touched.
            status("FAIL join_wifi");
            return;
        }
        if (!store.save(next)) {
            storageFault();
            return;
        }
        std::memcpy(name,next.ssid,sizeof name);
        restored=false;
        state=Stored::Present;
        status("SAVED linked=1 dhcp=1");
    }
    void storageFault() {
        // A failed readback cannot establish which record survived a commit.
        radio.close();
        restored=false;
        wipe(name,sizeof name);
        state=Stored::Failed;
        status("FAIL storage_uncertain");
    }
    void forget() {
        if (state==Stored::Failed) { status("FAIL storage"); return; }
        radio.close();
        if (state==Stored::Present && !store.forget()) {
            storageFault();
            return;
        }
        state=Stored::Empty;
        restored=false;
        wipe(name,sizeof name);
        status("FORGOT");
    }
    void info() const {
        wifi_ap_record_t ap{};
        const bool linked=radio.started && esp_wifi_sta_get_ap_info(&ap)==ESP_OK &&
            !std::strcmp(name,reinterpret_cast<const char*>(ap.ssid));
        status("NET store=%u saved=%u auto=%u linked=%u dhcp=%u reason=%u reset=%u up_ms=%u",
               unsigned(state!=Stored::Failed),unsigned(state==Stored::Present),
               unsigned(restored),unsigned(linked),unsigned(linked && hasAddress.load()),
               lastReason.load(),unsigned(esp_reset_reason()),unsigned(ms()));
    }
};
#endif

bool waitTicket(Token& token) {
    char challenge[17];
    std::snprintf(challenge,sizeof challenge,"%08lx%08lx",
                  (unsigned long)esp_random(),(unsigned long)esp_random());
    status("TICKET %s",challenge);
    const auto start=ms();
    while (ms()-start<30000 && !voice_ui::cancelled()) {
        if (incoming()) {
            const bool valid=request.ticket(challenge,token);
            request.clear();
            if (valid) return true;
            status("REJECT ticket");
        }
        vTaskDelay(pdMS_TO_TICKS(5));
    }
    return false;
}

// The operator attests the physical route for this call. The capture owner
// checks it before handing a generation to DSP. It is not automatic calibration.
bool operatorConfirmed() { return mode==Mode::Talk; }

struct Call {
    voice_board::Mr206 port;
    vfs::afe::EspSr sr;
#if defined(VFS_ES3C28P)
    voice_board::Es3Uplink uplink{sr};
#endif
    vfs::afe::Audio audio;
    std::atomic<bool> running{true},joined{false};
    unsigned workerFree=0;
    explicit Call(Bus206& bus) :
#if defined(VFS_ES3C28P)
        port(bus,{operatorConfirmed,voice_board::es3FirstFrame,profile.refLead24}),audio(port,uplink) {}
#else
        port(bus,{operatorConfirmed,voice_board::firstFrame206,profile.refLead24}),audio(port,sr) {}
#endif
    static void work(void* context) {
        auto& c=*static_cast<Call*>(context);
        while (c.running.load()) {
            c.audio.process();
            vTaskDelay(pdMS_TO_TICKS(1));
        }
        c.audio.process(); // shutdown has already invalidated the generation
        c.workerFree=uxTaskGetStackHighWaterMark(nullptr);
        c.joined=true;
        vTaskDelete(nullptr);
    }
    void run(vfs::Captions& text,const Token& token,Network& network) {
        if (xTaskCreatePinnedToCore(work,"voice-afe",12288,this,5,nullptr,1)!=pdPASS) {
            status("FAIL dsp_task");
            return;
        }
        vfs::Device device;
        bool active=false;
        const auto start=ms();
        uint32_t heartbeat=start;
        if (device.begin({profile.uri,profile.device,token.value,profile.pem},audio,&text)) {
            while (voice_ui::update(device,ms())) {
                network.reconnect();
                if (!device.poll()) break;
                if (!active && device.state()==vfs::State::Active) {
                    active=true;
                    heartbeat=ms();
                    status("ACTIVE");
                }
                if (active && ms()-heartbeat>=10000) {
                    heartbeat=ms();
                    usb_serial_jtag_write_bytes("LIVE\n",5,0);
                }
                if (!active && ms()-start>30000) break;
                vTaskDelay(pdMS_TO_TICKS(2));
            }
        }
        device.hangup(); // Tears down capture and the socket on the owning task.
        running=false;
        // The owner retains a saved WLAN after this call.
        // The DSP task still owns this object until joined. Diagnose a stalled
        // join without freeing its memory or allowing another capture owner.
        const auto stopped=ms();
        while (!joined.load() && ms()-stopped<1000) vTaskDelay(1);
        if (!joined.load()) {
            status("FAIL dsp_join");
            while (!joined.load()) vTaskDelay(1);
        }
        const auto m=audio.metrics();
        static_assert(unsigned(vfs::afe::Error::Inactive)==1);
        status("AUDIO active=%u error=%u gaps=%u age_ms=%u chunk=%u worker_fail=%u dsp_stack_min=%u",
            unsigned(active),unsigned(audio.error()),unsigned(m.gaps),unsigned(m.maxAgeMs),
            unsigned(m.chunk),unsigned(m.workerFailures),workerFree);
    }
};

void talk(Bus206& bus,vfs::Captions& captions,Network& network,const char* saved=nullptr) {
    const bool ready=saved ? network.ready(saved,true) : network.open();
    if (!ready) { status("FAIL network_or_clock"); return; }
    Token token;
    if (!waitTicket(token) || voice_ui::cancelled()) { status("FAIL ticket_or_cancel"); return; }
    std::unique_ptr<Call> call(new(std::nothrow) Call(bus));
    if (call) call->run(captions,token,network);
    else status("FAIL call_memory");
}

void resetPlan() {
    mode=Mode::Idle;
#if defined(VFS_ES3C28P)
    wipe(&candidate,sizeof candidate);
#endif
    wipe(&profile,sizeof profile);
    request.clear();
}

void plan() {
#if defined(VFS_ES3C28P)
    // A display handshake never authorizes setup. Consume the board-specific
    // arm on the next request only. Capture always needs a fresh tap.
    static bool armed=false,storage=false;
    const bool wasArmed=armed,wasStorage=storage;
    armed=request.matches('A',binding);
    storage=request.matches('U',binding);
#endif
    mode=Mode::Idle;
    wipe(&profile,sizeof profile);
    if (request.matches('Q',binding)) status("BV16 %s",binding);
    else if (request.matches('B',binding)) status("DISPLAY");
#if defined(VFS_ES3C28P)
    else if (armed) status("DISPLAY");
    else if (storage) status("WLAN1");
    else if (wasStorage && request.matches('G',binding)) mode=Mode::Info;
    else if (wasStorage && request.matches('F',binding)) mode=Mode::Forget;
    else if (wasStorage && request.station(candidate)) mode=Mode::Save;
    else if (wasStorage && request.profile(profile) && !profile.ssid[0]) mode=Mode::Talk;
    else if (!wasArmed) status("REJECT board");
    else if (request.wifi(profile)) mode=Mode::Wifi;
    else if (request.matches('E',"acoustic")) mode=Mode::Acoustic;
    else if (request.matches('D',"dsp")) mode=Mode::Dsp;
#endif
    else if (request.matches('N',"near")) mode=Mode::Near;
    else if (request.matches('P',"sweep")) mode=Mode::Sweep;
    else if (request.profile(profile) && profile.ssid[0]) mode=Mode::Talk;
    else status("REJECT plan");
    request.clear();
    if (mode==Mode::Idle) wipe(&profile,sizeof profile);
    if (mode==Mode::Talk || mode==Mode::Near || mode==Mode::Sweep || mode==Mode::Acoustic)
        status("TAP");
}

void resources() {
    const auto caps=MALLOC_CAP_INTERNAL|MALLOC_CAP_DMA;
    status("MEM heap_min=%u dma_min=%u dma_largest=%u psram_min=%u owner_stack_min=%u",
        unsigned(heap_caps_get_minimum_free_size(MALLOC_CAP_INTERNAL|MALLOC_CAP_8BIT)),
        unsigned(heap_caps_get_minimum_free_size(caps)),unsigned(heap_caps_get_largest_free_block(caps)),
        unsigned(heap_caps_get_minimum_free_size(MALLOC_CAP_SPIRAM)),
        unsigned(uxTaskGetStackHighWaterMark(nullptr)));
}

// Local, explicitly selected 2 s QA. No audio uplink or recording.
// Partial TX and RX are independent; missing DMA invalidates the entire sample.
void bench(Bus206& bus) {
    voice_board::Bench sample;
    Bus206::Input raw[Bus206::block];
    struct Stop {
        Bus206& bus;
        voice_board::Bench& sample;
        Bus206::Input* raw;
        ~Stop() {
            bus.shutdown();
            wipe(&sample,sizeof sample);
            wipe(raw,sizeof(*raw)*Bus206::block);
        }
    } stop{bus,sample,raw};
    if (!bus.capture(true)) { status("FAIL codec"); return; }
    const uint32_t head=bus.completedBlocks();
    size_t queued=0;
    Bus206::Output speaker[Bus206::block]{};
    size_t offset=Bus206::block;
    const auto first=ms();
    while (sample.frames<2*Bus206::rate) {
        if (voice_ui::cancelled()) { status("FAIL bench_cancelled"); return; }
        if (ms()-first>3000) {
            bus.shutdown();
            status("BENCH rx=%u tx=%u dma=%u elapsed_ms=%u",unsigned(sample.frames),
                   unsigned(queued),unsigned(bus.completedBlocks()-head),unsigned(ms()-first));
            status("FAIL bench_timeout");
            return;
        }
        const auto remaining=2*Bus206::rate-sample.frames;
        const int n=bus.read(raw,std::min<size_t>(Bus206::block,remaining));
        if (n<0) { status("FAIL bench_rx"); return; }
        if (n) sample.push(raw,size_t(n));
        if (mode==Mode::Near) { vTaskDelay(1); continue; }
        if (offset==Bus206::block) {
            sample.render(speaker,Bus206::block);
            offset=0;
        }
        int sent=bus.write(speaker+offset,Bus206::block-offset);
        if (sent<0) { status("FAIL bench_tx"); return; }
        offset+=size_t(sent);
        queued+=size_t(sent);
        vTaskDelay(1);
    }
    const auto completed=bus.completedBlocks()-head;
    bus.shutdown();
    if (mode==Mode::Sweep && (queued<sample.toneFrames ||
        completed < sample.toneFrames/Bus206::block+Bus206::descriptors)) {
        status("FAIL bench_short_tx");
        return;
    }
    status("FRAMES %u elapsed_ms=%u",unsigned(sample.frames),unsigned(ms()-first));
#if defined(VFS_ES3C28P)
    constexpr unsigned channels=2;
#else
    constexpr unsigned channels=4;
#endif
    for (unsigned i=0;i<channels;++i) {
        const auto& slot=sample.slots[i];
        status("SLOT %u peak=%u clips=%u power_sum=%llu",i,unsigned(slot.peak),
               unsigned(slot.clipped),(unsigned long long)slot.energy);
    }
    int hint;
    if (mode==Mode::Sweep && sample.estimate(hint)) status("LAG_HINT %d",hint);
    else status("LAG_UNKNOWN");
}

void serve(Bus206& bus,vfs::Captions& captions) {
    status("DISPLAY");
    uint32_t armed=0;
#if defined(VFS_ES3C28P)
    HomeNetwork wifi;
    if (wifi.store.mount()) wifi.restore();
#endif
    while (voice_ui::available()) {
        if (incoming()) {
#if defined(VFS_ES3C28P)
            if (request.matches('I',binding)) {
                request.clear();
                wifi_ap_record_t ap{};
                const bool linked=wifi.radio.started && esp_wifi_sta_get_ap_info(&ap)==ESP_OK;
                status("NET linked=%u dhcp=%u reason=%u",unsigned(linked),
                       unsigned(linked && hasAddress.load()),lastReason.load());
                continue;
            }
            if (request.matches('S',binding)) {
                request.clear();
                status("READY %s frame=%u touch_ready=%u codec_boot_ack=%u taps=%u plan=%u",
                       binding,unsigned(es3_display_ready()),unsigned(es3_touch_ready()),
                       unsigned(voice_board::es3CodecSeen()),unsigned(es3_touch_count()),unsigned(mode));
                resources();
                continue;
            }
#endif
            if (!voice_ui::idle()) break; // A preceding tap cannot authorize the new plan.
            plan();
#if defined(VFS_ES3C28P)
            if (mode==Mode::Dsp) {
                const bool ok=voice_board::es3Check(nullptr,status);
                resetPlan();
                resources();
                status(ok ? "ENDED" : "FAIL dsp");
                continue;
            }
            if (mode==Mode::Info || mode==Mode::Save || mode==Mode::Forget || mode==Mode::Wifi) {
                if (mode==Mode::Info) wifi.info();
                else if (mode==Mode::Forget) wifi.forget();
                else if (mode==Mode::Save) wifi.replace(candidate);
                else if (wifi.state!=Stored::Empty) status("REJECT configured");
                else {
                    wifi.radio.close();
                    if (wifi.radio.open(false)) status("WIFI linked=1 dhcp=1");
                    else {
                        status("FAIL wifi");
                        wifi.radio.close();
                    }
                }
                resetPlan();
                if (!voice_ui::idle()) break;
                continue;
            }
#endif
            armed=ms();
        }
#if defined(VFS_ES3C28P)
        wifi.radio.reconnect();
#endif
        if (mode!=Mode::Idle && ms()-armed>120000) {
            resetPlan();
            status("EXPIRED");
        }
        if (voice_ui::accepted()) {
            if (mode==Mode::Idle) {
                status("NEED_PLAN");
                if (!voice_ui::idle()) break;
                continue;
            }
            voice_ui::connecting();
#if defined(VFS_ES3C28P)
            // First power-up produced a transient in the first 300 ms. Settle
            // the shared codec before listening, with PA off and RX disabled.
            const bool ready=!voice_ui::cancelled() && bus.capture(false);
            if (!ready && !voice_ui::cancelled()) status("FAIL codec");
            const auto start=ms();
            while (ready && ms()-start<300 && !voice_ui::cancelled())
                vTaskDelay(pdMS_TO_TICKS(5));
#else
            constexpr bool ready=true;
#endif
            if (ready && !voice_ui::cancelled()) {
                if (mode==Mode::Talk) {
#if defined(VFS_ES3C28P)
                    if (!profile.ssid[0]) {
                        if (wifi.state==Stored::Present) talk(bus,captions,wifi.radio,wifi.name);
                        else status("FAIL no_saved_wifi");
                    } else {
                        wifi.radio.close();
                        {
                            Network once;
                            talk(bus,captions,once);
                        }
                        wifi.restore();
                    }
#else
                    Network once;
                    talk(bus,captions,once);
#endif
                }
#if defined(VFS_ES3C28P)
                else if (mode==Mode::Acoustic) {
                    if (!voice_board::es3Check(&bus,status)) status("FAIL acoustic");
                }
#endif
                else bench(bus);
            }
#if defined(VFS_ES3C28P)
            bus.shutdown(); // Also covers cancellation or failure before RX starts.
#endif
            resetPlan();
            resources();
            if (!voice_ui::idle()) break;
            status("ENDED");
        }
        vTaskDelay(pdMS_TO_TICKS(10));
    }
    resetPlan();
    status("FAIL display");
}
} // namespace

extern "C" void app_main() {
    usb_serial_jtag_driver_config_t usb{1024,Request::capacity+256};
    if (usb_serial_jtag_driver_install(&usb)!=ESP_OK) return;
    if (!targetMatches()) return rejectTarget();
#if defined(VFS_ES3C28P)
    if (!voice_board::es3Mount()) return rejectTarget("codec_or_bus");
    auto* bus=voice_board::es3AudioBus();
#else
    waitForMount();
    auto* owner=voice_board::mountWatch16();
    if (!owner) return rejectTarget("board");
    auto* bus=voice_board::watch16Bus(*owner);
#endif
    if (!bus) return rejectTarget("audio_bus");
    if (esp_netif_init()!=ESP_OK || esp_event_loop_create_default()!=ESP_OK ||
        !esp_netif_create_default_wifi_sta() ||
        esp_event_handler_register(IP_EVENT,IP_EVENT_STA_GOT_IP,gotAddress,nullptr)!=ESP_OK ||
        esp_event_handler_register(WIFI_EVENT,WIFI_EVENT_STA_DISCONNECTED,disconnected,nullptr)!=ESP_OK) {
        return rejectTarget("stack");
    }
    auto* captions=voice_ui::start();
    if (!captions) return rejectTarget("screen");
    vTaskPrioritySet(nullptr,4);
    serve(*bus,*captions);
    voice_ui::close();
    rejectTarget("display");
}
