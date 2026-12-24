#include "setup.hpp"
#include <cassert>
#include <cstdio>
#include <cstring>
#include <string>

using namespace voice86;
static Request::Result send(Request& req,char op,std::initializer_list<std::string> fields) {
    std::string data;
    for (auto& s:fields) { data+=s; data.push_back(0); }
    std::string wire="BV86";
    wire.push_back(op);
    wire.push_back(char(data.size()%256));
    wire.push_back(char(data.size()/256));
    auto result=Request::Partial;
    for (auto b:wire+data) result=req.push(uint8_t(b));
    return result;
}
int main() {
    Request req{};
    Station wifi{};
    Route service{};
    Ticket t{};
    assert(send(req,'Q',{"voice86-b57p"})==Request::Complete);
    assert(req.is('Q',"voice86-b57p"));
    req.clear();
    assert(send(req,'K',{"test","fake",std::string(64,'a')})==Request::Complete);
    assert(!req.station("wrong",wifi) && req.station("test",wifi));
    assert(wifi.valid() && std::strlen(wifi.psk)==64);
    req.clear();
    assert(send(req,'K',{"test","fake","password"})==Request::Complete);
    assert(!req.station("test",wifi));
    req.clear();
    const char* pem="-----BEGIN CERTIFICATE-----\nAA==\n-----END CERTIFICATE-----\n";
    assert(send(req,'R',{"test","ws://test.invalid/vfs","fake",pem})==Request::Complete);
    assert(!req.route("test",service));
    req.clear();
    assert(send(req,'R',{"test","wss://test.invalid/vfs","fake",pem})==Request::Complete);
    assert(req.route("test",service));
    assert(service.valid() && !std::strcmp(service.device,"fake"));
    req.clear();
    assert(send(req,'T',{"test","1800000000","synthetic"})==Request::Complete);
    int64_t utc=0;
    assert(!req.ticket("old",utc,t) && req.ticket("test",utc,t));
    assert(utc==1800000000 && !std::strcmp(t.value,"synthetic"));
    t.clear();
    assert(!t.value[0]);
    req.clear();
    assert(send(req,'T',{"test","1800000000","synthetic","extra"})==Request::Complete);
    assert(!req.ticket("test",utc,t));
    req.clear();
    assert(send(req,'F',{"test"})==Request::Complete && req.is('F',"test"));
    req.clear();
    assert(!req.is('F',"test"));
    assert(req.push('X')==Request::Invalid);
    std::puts("BV86 framing, local binding, WiFi and route separation, one-time ticket clearing OK");
}
