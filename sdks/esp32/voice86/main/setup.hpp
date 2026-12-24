#pragma once
#include <cstddef>
#include <cstdint>

namespace voice86 {
void eraseMemory(void* ptr,size_t size);
struct Station {
    char ssid[33]{}, psk[65]{};
    bool valid() const;
    ~Station() { eraseMemory(this,sizeof *this); }
};
struct Route {
    char uri[257]{}, device[81]{}, pem[4097]{};
    bool valid() const;
};
struct Ticket {
    char value[513]{};
    void clear() { eraseMemory(value,sizeof value); }
    ~Ticket() { clear(); }
};

// USB only, length-delimited. No diagnostic ever includes an incoming field.
class Request {
    static constexpr size_t size=4608;
    uint8_t bytes_[7+size]{};
    size_t used_=0, expected_=0;
    const char* fields_[4]{};
    size_t count_=0;
    bool match(char op,const char* challenge,size_t count) const;
public:
    enum Result { Partial, Complete, Invalid };
    void clear();
    char operation() const { return char(bytes_[4]); }
    bool partial() const { return used_!=0; }
    Result push(uint8_t);
    bool is(char op,const char* text) const { return match(op,text,1); }
    bool station(const char* nonce, Station&) const;
    bool route(const char* nonce, Route&) const;
    bool ticket(const char* nonce, int64_t& utc, Ticket&) const;
};
} // namespace voice86
