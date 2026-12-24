// Binary stream from the real host encoder. Values are local test data only.
#include "provision.hpp"
#include "ota_slot.hpp"
#include <cassert>
#include <cstdio>
#include <cstring>

int main() {
#if defined(VFS_ES3C28P)
    const watch::Slot a{"ota_0",0,0x10,0x20000,0x200000,false,false};
    const watch::Slot b{"ota_1",0,0x11,0x220000,0x200000,false,false};
    assert(watch::flashId==0x5e4018);
    assert(!watch::matchesSlots({"ota_1",0,0x11,0x410000,0x3f0000,false,false},a));
#else
    assert(watch::flashId==0x204018);
    const watch::Slot a{"ota_0",0,0x10,0x20000,0x3f0000,false,false};
    const watch::Slot b{"ota_1",0,0x11,0x410000,0x3f0000,false,false};
#endif
    const auto& target=WATCH_OTA_INDEX==0 ? a : b;
    const auto& other=WATCH_OTA_INDEX==0 ? b : a;
    assert(watch::matchesSlots(target,other));
    assert(!watch::matchesSlots(other,target));
    assert(!watch::matchesSlots(target,target));
    assert(!watch::matchesSlots({"factory",0,0,0x200000,0x800000,false,false},other));
    for (int i=0;i<2;++i) {
        auto active=target,peer=other;
        auto& bad=i ? active : peer;
        bad.address=0x200000;
        assert(!watch::matchesSlots(active,peer));
        bad=i ? target : other;
        bad.label="other";
        assert(!watch::matchesSlots(active,peer));
        bad=i ? target : other;
        bad.size+=4096;
        assert(!watch::matchesSlots(active,peer));
        bad=i ? target : other;
        bad.subtype^=1;
        assert(!watch::matchesSlots(active,peer));
        bad=i ? target : other;
        bad.encrypted=true;
        assert(!watch::matchesSlots(active,peer));
        bad=i ? target : other;
        bad.readonly=true;
        assert(!watch::matchesSlots(active,peer));
        bad=i ? target : other;
        bad.type=1;
        assert(!watch::matchesSlots(active,peer));
    }
    watch::Request request;
    watch::Profile profile{};
    watch::Token ticket;
#if defined(VFS_ES3C28P)
    watch::Station station;
#endif
    for (int b;(b=std::getchar())!=EOF;) {
        auto result=request.push(uint8_t(b));
        if (result==watch::Request::Partial) continue;
        if (result==watch::Request::Invalid) std::puts("INVALID");
        else if (request.matches('Q',watch::binding)) std::puts("QUERY");
        else if (request.matches('B',watch::binding)) std::puts("BOARD");
#if defined(VFS_ES3C28P)
        else if (request.matches('A',watch::binding)) std::puts("BOARD");
        else if (request.station(station)) {
            assert(!std::strcmp(station.ssid,"demo-network") && station.valid());
            std::puts("SAVE");
            watch::wipe(&station,sizeof station);
        }
        else if (request.wifi(profile)) {
            assert(!std::strcmp(profile.ssid,"demo-network"));
            assert(!std::strcmp(profile.password,"test-only"));
            assert(!profile.uri[0] && !profile.pem[0]);
            std::puts("WIFI");
            watch::wipe(&profile,sizeof profile);
        }
#endif
        else if (request.matches('N',"near")) std::puts("NEAR");
        else if (request.matches('P',"sweep")) std::puts("SWEEP");
        else if (request.profile(profile)) {
            assert(!std::strcmp(profile.uri,"wss://demo.invalid/vfs"));
            if (!profile.ssid[0]) {
                assert(!profile.password[0]);
                assert(!std::strcmp(profile.clock,"clock.invalid"));
                assert(!std::strcmp(profile.device,"demo"));
                std::printf("SAVEDCALL %d\n",profile.refLead24);
            } else {
                assert(!std::strcmp(profile.ssid,u8"测试"));
                std::printf("CALL %d\n",profile.refLead24);
            }
            watch::wipe(&profile,sizeof profile);
        } else if (request.ticket("0123456789abcdef",ticket)) {
            assert(!std::strcmp(ticket.value,"synthetic"));
            std::puts("TICKET");
            watch::wipe(ticket.value,sizeof ticket.value);
        } else {
            assert(!profile.ssid[0] && !profile.password[0] && !ticket.value[0]);
            std::puts("REJECT");
        }
        request.clear();
    }
    return request.partial() ? 1 : 0;
}
