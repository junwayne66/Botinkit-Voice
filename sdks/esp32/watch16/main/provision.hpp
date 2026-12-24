#pragma once
#include <cstddef>
#include <cstdint>

namespace watch {
// Local USB only. The host sends BV16, opcode, little-endian length, then
// NUL-terminated UTF-8 fields. Only the K command can request a persistent WPA2 station.
#if defined(VFS_ES3C28P)
struct Station {
    char ssid[33]{}, psk[65]{};
    bool valid() const;
};
#endif
struct Profile {
    char ssid[33], password[64], uri[257], device[81], clock[128], pem[4097];
    int refLead24;
};

void wipe(void* data,size_t n);
struct Token {
    char value[513]{};
    ~Token() { wipe(value,sizeof value); }
};

class Request {
public:
    static constexpr size_t capacity=5000;
    enum Result { Partial, Complete, Invalid };
    Result push(uint8_t byte);
    void clear();
    bool matches(char op,const char* argument) const;
    bool profile(Profile& dst) const;
#if defined(VFS_ES3C28P)
    bool wifi(Profile& dst) const;
    bool station(Station& dst) const;
#endif
    bool ticket(const char* challenge,Token& dst) const;
    bool partial() const { return used_!=0; }
private:
    size_t used_=0;
    uint8_t frame_[7+capacity]{};
};
} // namespace watch
