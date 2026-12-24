// Standalone lab application. Use only a dedicated board with its own provisioning.
#include "vfs_device.hpp"
#if VFS_WS206_IDF
#include "ws206_idf.hpp"
#elif VFS_WS206
#include "ws206_audio.hpp"
// Only the verified board integration can supply the power and bus owner.
extern "C" voice_board::Bus206* vfs_board_ws206() __attribute__((weak));
#endif
#if VFS_USE_SCREEN
#include "display_task.hpp"
#endif
#include "driver/gpio.h"
#include "esp_event.h"
#include "esp_log.h"
#include "esp_netif.h"
#include "esp_netif_sntp.h"
#include "esp_timer.h"
#include "esp_wifi.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "nvs_flash.h"
#include <cstdio>
#include <unistd.h>

namespace {
struct Profile {
    char uri[257], device[81], pem[4097], clock[128];
    template<size_t N> static bool readKey(nvs_handle_t h,const char* name,char (&dst)[N]) {
        size_t n=N;
        return nvs_get_str(h,name,dst,&n)==ESP_OK && n>1;
    }
    bool load() {
        nvs_handle_t h;
        if (nvs_open("vfs_test",NVS_READONLY,&h)!=ESP_OK) return false;
        bool ok=readKey(h,"uri",uri) && readKey(h,"device_id",device) &&
                readKey(h,"trust_pem",pem) && readKey(h,"clock",clock);
        nvs_close(h);
        return ok;
    }
};

bool network(const char* lan_clock) {
    if (esp_netif_init()!=ESP_OK || esp_event_loop_create_default()!=ESP_OK ||
        !esp_netif_create_default_wifi_sta()) return false;
    wifi_init_config_t cfg=WIFI_INIT_CONFIG_DEFAULT();
    if (esp_wifi_init(&cfg)!=ESP_OK || esp_wifi_set_mode(WIFI_MODE_STA)!=ESP_OK ||
        esp_wifi_start()!=ESP_OK || esp_wifi_connect()!=ESP_OK) return false;
    esp_sntp_config_t sntp=ESP_NETIF_SNTP_DEFAULT_CONFIG(lan_clock);
    if (esp_netif_sntp_init(&sntp)!=ESP_OK) return false;
    auto result=esp_netif_sntp_sync_wait(pdMS_TO_TICKS(20000));
    esp_netif_sntp_deinit();
    return result==ESP_OK;
}

struct Ticket {
    char bytes[513]{};
    ~Ticket() {
        for (auto& c:bytes) *static_cast<volatile char*>(&c)=0;
    }
};

// A trusted local provisioning host supplies a single short-lived token line.
// It is never stored in sdkconfig, NVS, firmware or logs.
bool ticket(char (&token)[513]) {
    size_t n=0;
    const auto deadline=esp_timer_get_time()+30000000;
    while (esp_timer_get_time()<deadline) {
        char c;
        if (::read(STDIN_FILENO,&c,1)!=1) { vTaskDelay(pdMS_TO_TICKS(10)); continue; }
        if (c=='\n' || c=='\r') return n>0;
        if (c<'!' || c>'~' || n==sizeof(token)-1) return false;
        token[n++]=c;
    }
    return false;
}
} // namespace

extern "C" void app_main() {
#if VFS_WS206
#if VFS_WS206_IDF
    auto* port = voice_board::idfBus206();
#else
    auto* port = vfs_board_ws206 ? vfs_board_ws206() : nullptr;
#endif
    if (!port) {
        std::puts("2.06 BSP unavailable. No call or audio started.");
        return;
    }
#endif
    static Profile profile{};
    if (nvs_flash_init()!=ESP_OK || !profile.load()) {
        std::puts("Provision dedicated vfs_test profile first. No microphone started.");
        return;
    }
#if VFS_WS206
    auto pressed=[port] { return port->callKeyPressed(); };
#else
    constexpr gpio_num_t key=GPIO_NUM_0;
    gpio_set_direction(key,GPIO_MODE_INPUT);
    gpio_pullup_en(key);
    auto pressed=[] { return !gpio_get_level(key); };
#endif
    vfs::Captions* captions=nullptr;
#if VFS_USE_SCREEN
    captions=voice_ui::start();
    struct CloseScreen { ~CloseScreen() { voice_ui::close(); } } closeScreen;
#endif
    std::puts("Accept on screen or use the board call key. Microphone off.");
    while (!pressed()) {
#if VFS_USE_SCREEN
        if (voice_ui::accepted()) break;
#endif
        vTaskDelay(pdMS_TO_TICKS(20));
    }
    while (pressed()) vTaskDelay(pdMS_TO_TICKS(20));
#if VFS_USE_SCREEN
    voice_ui::connecting();
#endif
    if (!network(profile.clock)) { std::puts("Network or clock unavailable"); return; }
    std::puts("Send one short-lived device ticket from the trusted local host.");
    Ticket token;
    if (!ticket(token.bytes)) return;
#if VFS_WS206
    static voice_board::Audio206 audio(*port);
#else
    vfs::Es8311 audio;
#endif
    vfs::Device call;
    if (!call.begin({profile.uri,profile.device,token.bytes,profile.pem},audio,captions)) return;
    std::puts("Call enabled. Call key: short=mute/unmute, hold=hang up.");
    int64_t down=0;
    while (true) {
        int64_t now=esp_timer_get_time();
#if VFS_USE_SCREEN
        if (!voice_ui::update(call,uint32_t(now/1000))) break;
#endif
        if (pressed()) {
            if (!down) down=now;
            if (now-down>=1200000) break;
        } else if (down) {
            if (now-down>=30000 && now-down<500000) call.mute(!call.muted());
            down=0;
        }
        if (!call.poll()) break;
        vTaskDelay(pdMS_TO_TICKS(2));
    }
    call.hangup();
    std::puts("Call ended.");
}
