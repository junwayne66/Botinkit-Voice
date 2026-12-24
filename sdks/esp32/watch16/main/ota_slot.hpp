#pragma once
#include <cstdint>
#include <cstring>

namespace watch {
#ifndef WATCH_OTA_INDEX
#error "Select one watch OTA slot explicitly"
#endif
static_assert(WATCH_OTA_INDEX==0 || WATCH_OTA_INDEX==1);
#if defined(VFS_ES3C28P)
#if WATCH_OTA_INDEX == 0
inline constexpr char binding[]="es3c28p-16-ota_0";
#else
inline constexpr char binding[]="es3c28p-16-ota_1";
#endif
inline constexpr uint32_t flashId=0x5e4018, slotBytes=0x200000;
#else
inline constexpr uint32_t flashId=0x204018, slotBytes=0x3f0000;
#if WATCH_OTA_INDEX == 0
inline constexpr char binding[]="ws206-v1-16-ota_0";
#else
inline constexpr char binding[]="ws206-v1-16-ota_1";
#endif
#endif

struct Slot {
    const char* label;
    unsigned type,subtype;
    uint32_t address,size;
    bool encrypted,readonly;
};

// The bootloader's preferred slot may be different after a failed boot.
// The caller must pass the actual running partition as the first argument.
inline bool matchesSlots(const Slot& running,const Slot& peer) {
    const auto matches=[](const Slot& s,unsigned i) {
        return s.type==0 && s.subtype==0x10+i && !s.encrypted && !s.readonly &&
               s.address==0x20000u+i*slotBytes && s.size==slotBytes &&
               std::strcmp(s.label,i==0 ? "ota_0" : "ota_1")==0;
    };
    return matches(running,WATCH_OTA_INDEX) && matches(peer,1-WATCH_OTA_INDEX);
}
} // namespace watch
