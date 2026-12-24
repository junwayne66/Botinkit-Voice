#include "network.hpp"
#include "esp_wifi.h"
#include "esp_event.h"
#include "esp_netif.h"
#include "nvs_flash.h"
#include "nvs.h"
#include <atomic>
#include <algorithm>
#include <memory>
#include <new>
#include <cstring>
#include <cstdio>
#include <sys/time.h>

namespace voice86 {
namespace {
constexpr char owner[]="btk86";
constexpr char stationKey[]="wpa2_v1";
constexpr char routeKey[]="vfs_v1";
std::atomic<bool> address{false};
std::atomic<bool> lost{false};
esp_netif_t* interface=nullptr;

void link(void*, esp_event_base_t base, int32_t id, void* arg) {
    if (base==WIFI_EVENT && (id==WIFI_EVENT_STA_STOP || id==WIFI_EVENT_STA_DISCONNECTED)) {
        address=false;
        lost=true;
    } else if (base==IP_EVENT && id==IP_EVENT_STA_GOT_IP) {
        const auto* e=static_cast<ip_event_got_ip_t*>(arg);
        if (e->esp_netif==interface && e->ip_info.ip.addr) address=true;
    } else if (base==IP_EVENT && id==IP_EVENT_STA_LOST_IP) address=false;
}

struct Handle {
    nvs_handle_t id{};
    esp_err_t open(nvs_open_mode_t mode) { return nvs_open_from_partition("nvs",owner,mode,&id); }
    ~Handle() { if (id) nvs_close(id); }
};
template<class T> Stored load(const char* name,T& out) {
    Handle h;
    size_t n=sizeof(out);
    auto rc=h.open(NVS_READONLY);
    if (rc==ESP_OK) rc=nvs_get_blob(h.id,name,&out,&n);
    if (rc==ESP_OK && n==sizeof(out) && out.valid()) return Stored::Present;
    eraseMemory(&out,sizeof(out));
    return rc==ESP_ERR_NVS_NOT_FOUND ? Stored::Empty : Stored::Error;
}

template<class T> bool save(const char* name,const T& value) {
    std::unique_ptr<T> check(new(std::nothrow) T{});
    if (!check) return false;
    {
        Handle h;
        if (h.open(NVS_READWRITE_PURGE)!=ESP_OK ||
            nvs_set_blob(h.id,name,&value,sizeof value)!=ESP_OK || nvs_commit(h.id)!=ESP_OK) return false;
    }
    return load(name,*check)==Stored::Present && !std::memcmp(check.get(),&value,sizeof value);
}

bool forget() {
    Handle h;
    if (h.open(NVS_READWRITE_PURGE)!=ESP_OK) return false;
    const auto result=nvs_erase_key(h.id,stationKey);
    return (result==ESP_OK || result==ESP_ERR_NVS_NOT_FOUND) && nvs_commit(h.id)==ESP_OK;
}
} // namespace

void Network::begin() {
    // In particular, never erase the shared NVS partition on mount failure.
    storage_=nvs_flash_init_partition("nvs")==ESP_OK;
    if (!storage_) return;
    hasRoute=load(routeKey,route)==Stored::Present;
    if (esp_netif_init()!=ESP_OK || esp_event_loop_create_default()!=ESP_OK) return;
    interface=esp_netif_create_default_wifi_sta();
    wifi_init_config_t cfg=WIFI_INIT_CONFIG_DEFAULT();
    if (!interface || esp_wifi_init(&cfg)!=ESP_OK ||
        esp_wifi_set_storage(WIFI_STORAGE_RAM)!=ESP_OK ||
        esp_wifi_set_mode(WIFI_MODE_STA)!=ESP_OK ||
        esp_event_handler_register(WIFI_EVENT,ESP_EVENT_ANY_ID,link,nullptr)!=ESP_OK ||
        esp_event_handler_register(IP_EVENT,ESP_EVENT_ANY_ID,link,nullptr)!=ESP_OK) return;
    radio_=true;
    restore();
}

bool Network::connect(const Station& station) {
    wifi_config_t config{};
    // IDF station uses full-width arrays. A host-derived hex PSK needs all 64 bytes.
    static_assert(sizeof(config.sta.ssid)==32 && sizeof(config.sta.password)==64);
    std::memcpy(config.sta.ssid,station.ssid,32);
    std::memcpy(config.sta.password,station.psk,64);
    config.sta.threshold.authmode=WIFI_AUTH_WPA2_PSK;
    const auto rc=esp_wifi_set_config(WIFI_IF_STA,&config);
    eraseMemory(&config,sizeof config);
    lost=false;
    return rc==ESP_OK && esp_wifi_start()==ESP_OK && esp_wifi_connect()==ESP_OK;
}

void Network::disconnect() {
    ticket.clear();
    address=false;
    if (radio_) esp_wifi_stop();
}

void Network::restore() {
    Station current;
    wifi_=load(stationKey,current);
    if (wifi_==Stored::Present && !connect(current)) lost=true;
}

void Network::close() {
    disconnect();
    eraseMemory(&candidate_,sizeof candidate_);
    pending_=false;
}

bool Network::ip() const { return radio_ && !pending_ && address.load(); }

bool Network::callMode(bool active) {
    // DTIM sleep can delay the ACKs needed to keep the audio socket writable.
    return radio_ && esp_wifi_set_ps(active ? WIFI_PS_NONE : WIFI_PS_MIN_MODEM)==ESP_OK;
}

const char* Network::tick(uint32_t ms) {
    if (!radio_) return nullptr;
    if (pending_) {
        if (ms-since_>=18000) {
            close();
            restore();
            return "FAIL join";
        }
        wifi_ap_record_t ap{};
        esp_netif_ip_info_t info{};
        if (address && esp_wifi_sta_get_ap_info(&ap)==ESP_OK &&
            !std::strncmp(reinterpret_cast<const char*>(ap.ssid),candidate_.ssid,32) &&
            esp_netif_get_ip_info(interface,&info)==ESP_OK && info.ip.addr) {
            const bool ok=save(stationKey,candidate_);
            eraseMemory(&candidate_,sizeof candidate_);
            pending_=false;
            if (!ok) { disconnect(); restore(); return "FAIL store"; }
            wifi_=Stored::Present;
            return "OK wifi";
        }
    }
    if (lost) ticket.clear();
    if (address) {
        delay_=3000;
        lost=false;
        return nullptr;
    }
    if (lost && (pending_ || saved()) && ms-retry_>=delay_) {
        retry_=ms;
        delay_=std::min<uint32_t>(delay_*2,30000);
        lost=false;
        if (esp_wifi_connect()!=ESP_OK) lost=true;
    }
    return nullptr;
}

const char* Network::command(const Request& req,const char* nonce,uint32_t ms) {
    if (!radio_ || !storage_) return "FAIL init";
    if (pending_) return "FAIL pending";
    if (req.is('P',nonce)) {
        esp_netif_ip_info_t info{};
        if (!ip() || esp_netif_get_ip_info(interface,&info)!=ESP_OK || !info.ip.addr) return "FAIL peer";
        const auto* p=reinterpret_cast<const uint8_t*>(&info.ip.addr);
        static char peer[16];
        std::snprintf(peer,sizeof peer,"peer %02x%02x%02x%02x",p[0],p[1],p[2],p[3]);
        return peer;
    }
    Station next;
    if (req.station(nonce,next)) {
        if (wifi_==Stored::Error) return "FAIL store";
        disconnect();
        if (!connect(next)) { disconnect(); restore(); return "FAIL connect"; }
        candidate_=next;
        pending_=true;
        since_=retry_=ms;
        delay_=3000;
        return "WAIT dhcp";
    }
    if (req.is('F',nonce)) {
        close();
        const bool ok=forget();
        restore();
        return ok && wifi_==Stored::Empty ? "OK forgotten" : "FAIL store";
    }
    if (req.operation()=='R') {
        std::unique_ptr<Route> dest(new(std::nothrow) Route{});
        if (!dest || !req.route(nonce,*dest)) return "FAIL route";
        ticket.clear();
        if (hasRoute && !std::memcmp(dest.get(),&route,sizeof route)) return "OK route";
        if (!save(routeKey,*dest)) return "FAIL store";
        route=*dest;
        hasRoute=true;
        return "OK route";
    }
    Ticket nextTicket{};
    int64_t utc=0;
    if (req.ticket(nonce,utc,nextTicket)) {
        if (!ip() || !hasRoute) return "FAIL route";
        const timeval now{time_t(utc),0};
        if (settimeofday(&now,nullptr)) return "FAIL time";
        ticket=nextTicket;
        return "OK ticket";
    }
    return "FAIL request";
}
} // namespace voice86
