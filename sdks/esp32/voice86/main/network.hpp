#pragma once
#include "setup.hpp"
#include <cstdint>

namespace voice86 {
enum class Stored { Empty, Present, Error };

// NVS and the station radio are separate from the manual call boundary.
class Network {
    bool storage_=false, radio_=false, pending_=false;
    uint32_t since_=0, retry_=0, delay_=3000;
    Stored wifi_=Stored::Empty;
    Station candidate_;
    bool connect(const Station&);
    void disconnect();
    void restore();
public:
    bool hasRoute=false;
    Route route{};
    Ticket ticket{};
    void begin();
    void close();
    bool callMode(bool active);
    bool ip() const;
    bool damaged() const { return wifi_==Stored::Error; }
    bool saved() const { return wifi_==Stored::Present; }
    bool pending() const { return pending_; }
    bool storage() const { return storage_; }
    const char* tick(uint32_t ms);
    const char* command(const Request&,const char* nonce,uint32_t ms);
};
} // namespace voice86
