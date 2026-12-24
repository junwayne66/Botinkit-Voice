#include "setup.hpp"
#include <cstdlib>
#include <cstring>

namespace voice86 {
void eraseMemory(void* p,size_t n) {
    auto* b=static_cast<volatile uint8_t*>(p);
    while (n--) *b++=0;
}

namespace {
template<size_t N> bool copy(char (&dst)[N], const char* src) {
    size_t n=std::strlen(src);
    if (!n || n>=N) return false;
    std::memcpy(dst,src,n+1);
    return true;
}
bool ascii(const char* s) {
    if (!*s) return false;
    for (;*s;s++) if (*s<'!' || *s>'~') return false;
    return true;
}
}

bool Station::valid() const {
    return ssid[0] && !ssid[32] && !psk[64] &&
        std::strspn(psk,"0123456789abcdef")==64;
}

bool Route::valid() const {
    if (uri[256] || device[80] || pem[4096] || !ascii(uri) || !ascii(device)) return false;
    if (std::strncmp(uri,"wss://",6) || std::strpbrk(uri,"@?#\\")) return false;
    const auto* path=std::strchr(uri+6,'/');
    return path && path>uri+6 && !std::strcmp(path,"/vfs") &&
           !std::strncmp(pem,"-----BEGIN CERTIFICATE-----",27) &&
           std::strstr(pem,"-----END CERTIFICATE-----") && !std::strstr(pem,"PRIVATE KEY");
}

void Request::clear() {
    eraseMemory(bytes_,used_);
    count_=used_=expected_=0;
}

Request::Result Request::push(uint8_t b) {
    if (used_==sizeof(bytes_) || (used_<4 && b!=uint8_t("BV86"[used_]))) return Invalid;
    bytes_[used_++]=b;
    if (used_<7) return Partial;
    if (used_==7) {
        expected_=7+bytes_[5]+256u*bytes_[6];
        if (expected_<=7 || expected_>sizeof(bytes_)) return Invalid;
    }
    if (used_<expected_) return Partial;
    if (b || used_!=expected_) return Invalid;
    for (size_t p=7;p<used_;) {
        if (!bytes_[p] || count_==4) return Invalid;
        const auto* f=reinterpret_cast<const char*>(bytes_+p);
        fields_[count_++]=f;
        p+=std::strlen(f)+1;
    }
    return Complete;
}

bool Request::match(char op,const char* nonce,size_t count) const {
    return count_==count && bytes_[4]==uint8_t(op) && *nonce && !std::strcmp(fields_[0],nonce);
}

bool Request::station(const char* nonce, Station& s) const {
    return match('K',nonce,3) && copy(s.ssid,fields_[1]) && copy(s.psk,fields_[2]) && s.valid();
}
bool Request::route(const char* nonce, Route& r) const {
    return match('R',nonce,4) && copy(r.uri,fields_[1]) && copy(r.device,fields_[2]) &&
           copy(r.pem,fields_[3]) && r.valid();
}
bool Request::ticket(const char* nonce,int64_t& utc,Ticket& t) const {
    if (!match('T',nonce,3) || std::strlen(fields_[1])!=10 ||
        std::strspn(fields_[1],"0123456789")!=10) return false;
    utc=std::strtoll(fields_[1],nullptr,10);
    return utc>=1704067200 && utc<4102444800LL && ascii(fields_[2]) && copy(t.value,fields_[2]);
}
} // namespace voice86
