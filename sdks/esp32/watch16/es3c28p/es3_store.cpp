#include "es3_store.hpp"
#include "esp_partition.h"
#include "nvs_flash.h"
#include "nvs.h"
#include <cstring>

namespace watch {
namespace {
constexpr char partition[]="nvs";
constexpr char owner[]="btk_voice";
constexpr char key[]="wpa2_v1";
static_assert(sizeof(Station)==98);
struct Handle {
    nvs_handle_t id{};
    esp_err_t open(nvs_open_mode_t mode) {
        return nvs_open_from_partition(partition,owner,mode,&id);
    }
    ~Handle() { if (id) nvs_close(id); }
};
} // namespace

bool StationStore::mount() {
    const auto* p=esp_partition_find_first(ESP_PARTITION_TYPE_DATA,ESP_PARTITION_SUBTYPE_DATA_NVS,partition);
    // Never format a shared store on NO_FREE_PAGES, version or CRC errors.
    mounted_=p && p->address==0x420000 && p->size==0x10000 && !p->readonly &&
             nvs_flash_init_partition(partition)==ESP_OK;
    return mounted_;
}

Stored StationStore::load(Station& out) const {
    wipe(&out,sizeof out);
    if (!mounted_) return Stored::Failed;
    Handle file;
    esp_err_t rc=file.open(NVS_READONLY);
    size_t size=sizeof out;
    if (rc==ESP_OK) rc=nvs_get_blob(file.id,key,&out,&size);
    if (rc==ESP_OK && size==sizeof out && out.valid()) return Stored::Present;
    wipe(&out,sizeof out);
    return rc==ESP_ERR_NVS_NOT_FOUND ? Stored::Empty : Stored::Failed;
}

bool StationStore::save(const Station& current) const {
    // The SSID and its derived key share one NVS record and integrity check.
    if (!mounted_) return false;
    {
        Handle file;
        if (file.open(NVS_READWRITE_PURGE)!=ESP_OK ||
            nvs_set_blob(file.id,key,&current,sizeof current)!=ESP_OK ||
            nvs_commit(file.id)!=ESP_OK) return false;
    }
    Station check;
    const bool saved=load(check)==Stored::Present && !std::memcmp(&check,&current,sizeof current);
    wipe(&check,sizeof check);
    return saved;
}

bool StationStore::forget() const {
    if (!mounted_) return false;
    {
        Handle file;
        esp_err_t result=file.open(NVS_READWRITE_PURGE);
        if (result!=ESP_OK) return false;
        result=nvs_erase_key(file.id,key);
        if (result!=ESP_OK && result!=ESP_ERR_NVS_NOT_FOUND) return false;
        if (nvs_commit(file.id)!=ESP_OK) return false;
    }
    Station check;
    const bool empty=load(check)==Stored::Empty;
    wipe(&check,sizeof check);
    return empty;
}
} // namespace watch
