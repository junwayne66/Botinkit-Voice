// Deterministic IDF boundary only. Execute the production Network transitions,
// persistent field handling and actual USB request decoder on a host.
#include <cassert>
#include <cstdint>
#include <cstdio>
#include <cstring>
#include <map>
#include <string>
#include <vector>
#include <sys/time.h>

using esp_err_t=int;
using esp_event_base_t=int;
using esp_netif_t=int;
using nvs_handle_t=int;
using nvs_open_mode_t=int;
constexpr int ESP_OK=0, ESP_ERR_NVS_NOT_FOUND=-1, NVS_READONLY=1, NVS_READWRITE_PURGE=2;
constexpr int WIFI_EVENT=1, IP_EVENT=2, WIFI_EVENT_STA_STOP=3, WIFI_EVENT_STA_DISCONNECTED=4;
constexpr int IP_EVENT_STA_GOT_IP=5, IP_EVENT_STA_LOST_IP=6, WIFI_AUTH_WPA2_PSK=7;
constexpr int WIFI_STORAGE_RAM=8, WIFI_MODE_STA=9, WIFI_IF_STA=10, ESP_EVENT_ANY_ID=-1;
struct esp_netif_ip_info_t { struct { unsigned addr; } ip; };
struct ip_event_got_ip_t { esp_netif_t* esp_netif; esp_netif_ip_info_t ip_info; };
struct wifi_config_t {
    struct {
        uint8_t ssid[32],password[64];
        struct { int authmode; } threshold;
    } sta;
};
struct wifi_ap_record_t { uint8_t ssid[33]; };
using wifi_init_config_t=int;
#define WIFI_INIT_CONFIG_DEFAULT() 0
using Bytes=std::vector<uint8_t>;
using Handler=void(*)(void*,int,int,void*);
static std::map<std::string,Bytes> records;
static wifi_config_t requested{};
static bool mountOk=true, failSave=false;
static Handler callback;
static unsigned connects=0, saves=0;
static esp_netif_t sim;

static int nvs_flash_init_partition(const char* name) { assert(!std::strcmp(name,"nvs")); return mountOk?0:-2; }
static int nvs_open_from_partition(const char* name,const char* who,int,int* h) {
    assert(!std::strcmp(name,"nvs") && !std::strcmp(who,"btk86"));
    *h=1;
    return 0;
}
static void nvs_close(int) {}
static int nvs_set_blob(int,const char* key,const void* data,size_t size) {
    if (failSave) return -3;
    ++saves;
    const auto* bytes=static_cast<const uint8_t*>(data);
    records[key]=Bytes(bytes,bytes+size);
    return 0;
}
static int nvs_get_blob(int,const char* key,void* data,size_t* n) {
    auto it=records.find(key);
    if (it==records.end()) return ESP_ERR_NVS_NOT_FOUND;
    if (*n<it->second.size()) return -4;
    *n=it->second.size();
    std::memcpy(data,it->second.data(),*n);
    return 0;
}
static int nvs_commit(int) { return 0; }
static int nvs_erase_key(int,const char* name) { return records.erase(name)?0:ESP_ERR_NVS_NOT_FOUND; }
static int esp_netif_init() { return 0; }
static int esp_event_loop_create_default() { return 0; }
static esp_netif_t* esp_netif_create_default_wifi_sta() { return &sim; }
static int esp_wifi_init(int*) { return 0; }
static int esp_wifi_set_storage(int s) { assert(s==WIFI_STORAGE_RAM); return 0; }
static int esp_wifi_set_mode(int) { return 0; }
enum { WIFI_PS_NONE, WIFI_PS_MIN_MODEM };
static int psMode=WIFI_PS_MIN_MODEM;
static int esp_wifi_set_ps(int mode) { psMode=mode; return ESP_OK; }
static int esp_event_handler_register(int,int,Handler f,void*) { callback=f; return 0; }
static int esp_wifi_set_config(int,wifi_config_t* w) { requested=*w; return 0; }
static int esp_wifi_start() { return 0; }
static int esp_wifi_connect() { ++connects; return 0; }
static int esp_wifi_stop() { callback(nullptr,WIFI_EVENT,WIFI_EVENT_STA_STOP,nullptr); return 0; }
static int esp_wifi_sta_get_ap_info(wifi_ap_record_t* ap) { std::memcpy(ap->ssid,requested.sta.ssid,32); return 0; }
static int esp_netif_get_ip_info(int*,esp_netif_ip_info_t* info) { info->ip.addr=1; return 0; }
static int hostTime(const timeval*,void*) { return 0; }
#define settimeofday hostTime
#include "../voice86/main/network.cpp"
#undef settimeofday

using namespace voice86;
static std::string command(Network& n,char op,std::vector<std::string> extra,uint32_t ms) {
    std::string data="nonce";
    data.push_back(0);
    for (const auto& f:extra) { data+=f; data.push_back(0); }
    std::string wire="BV86";
    wire+=op;
    wire+=char(data.size()%256);
    wire+=char(data.size()/256);
    Request req;
    auto rc=Request::Partial;
    for (char b:wire+data) rc=req.push(b);
    assert(rc==Request::Complete);
    return n.command(req,"nonce",ms);
}
static void dhcp() {
    ip_event_got_ip_t lease{&sim,{{1}}};
    callback(nullptr,IP_EVENT,IP_EVENT_STA_GOT_IP,&lease);
}

int main() {
    const std::string psk(64,'a');
    const std::vector<std::string> route={"wss://unit.invalid/vfs","unit",
            "-----BEGIN CERTIFICATE-----\nAA==\n-----END CERTIFICATE-----\n"};
    const std::vector<std::string> ticket={"1800000000","fake-once"};
    records["other"]={2,4,6,8};
    {
        Network n;
        n.begin();
        assert(n.storage() && !n.ip() && !n.hasRoute && !n.saved() && !connects);
        assert(command(n,'P',{},0)=="FAIL peer");
        assert(command(n,'K',{"alpha",psk},0)=="WAIT dhcp");
        assert(!n.ip() && n.pending() && !saves && !n.tick(100));
        assert(!std::memcmp(requested.sta.password,psk.data(),64));
        dhcp();
        assert(!n.ip() && !saves);
        assert(std::string(n.tick(120))=="OK wifi");
        assert(n.ip() && n.saved() && !n.hasRoute && saves==1);
        assert(psMode==WIFI_PS_MIN_MODEM);
        assert(n.callMode(true) && psMode==WIFI_PS_NONE);
        assert(n.callMode(false) && psMode==WIFI_PS_MIN_MODEM && saves==1);
        assert(command(n,'P',{},130)=="peer 01000000");
        assert(command(n,'T',ticket,200)=="FAIL route");
        assert(command(n,'R',route,300)=="OK route" && n.hasRoute);
        assert(command(n,'R',route,320)=="OK route" && saves==2);
        assert(command(n,'T',ticket,340)=="OK ticket" && n.ticket.value[0]);
        const auto saved=records;
        assert(command(n,'K',{"wrong",psk},400)=="WAIT dhcp" && !n.ticket.value[0]);
        dhcp(); // Delayed event across prompt playback must not extend the join deadline.
        assert(std::string(n.tick(18500))=="FAIL join");
        assert(records==saved && !std::memcmp(requested.sta.ssid,"alpha",5));
        dhcp();
        assert(n.ip());
        failSave=true;
        assert(command(n,'K',{"beta",psk},20000)=="WAIT dhcp");
        dhcp();
        assert(std::string(n.tick(21000))=="FAIL store");
        assert(records==saved && !std::memcmp(requested.sta.ssid,"alpha",5));
        failSave=false;
        n.close();
    }
    const auto count=connects;
    {
        Network afterReset;
        afterReset.begin();
        assert(connects==count+1 && afterReset.saved() && !afterReset.ip());
        assert(afterReset.hasRoute && !afterReset.ticket.value[0]);
        dhcp();
        assert(afterReset.ip() && command(afterReset,'T',ticket,1)=="OK ticket");
        callback(nullptr,WIFI_EVENT,WIFI_EVENT_STA_DISCONNECTED,nullptr);
        afterReset.tick(2);
        assert(!afterReset.ticket.value[0] && !afterReset.ip());
        const auto before=connects;
        afterReset.tick(3000);
        assert(connects==before+1);
        callback(nullptr,WIFI_EVENT,WIFI_EVENT_STA_DISCONNECTED,nullptr);
        afterReset.tick(6000);
        assert(connects==before+1);
        afterReset.tick(9000);
        assert(connects==before+2);
        const std::string full(32,'s');
        assert(command(afterReset,'K',{full,psk},10000)=="WAIT dhcp");
        assert(!std::memcmp(requested.sta.ssid,full.data(),32));
        assert(!std::memcmp(requested.sta.password,psk.data(),64));
        dhcp();
        assert(std::string(afterReset.tick(11000))=="OK wifi");
        assert(afterReset.hasRoute && records.count("vfs_v1"));
        assert(command(afterReset,'F',{},12000)=="OK forgotten");
        assert(!afterReset.saved() && !afterReset.ip() && afterReset.hasRoute);
        assert(records.size()==2 && records.at("other")==Bytes({2,4,6,8}));
    }
    records["wpa2_v1"]={0x5a};
    const auto corrupt=records;
    Network n;
    n.begin();
    assert(n.damaged() && !n.saved() && command(n,'K',{"test",psk},11)=="FAIL store");
    mountOk=false;
    Network broken;
    broken.begin();
    assert(!broken.storage() && records==corrupt);
    std::puts("Network host boundary: DHCP before commit, slot rollback, cold load, ticket loss, forget, no format OK");
}
