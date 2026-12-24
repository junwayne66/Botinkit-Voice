#include "provision.hpp"
#include <cstdlib>
#include <cstring>

namespace watch {
namespace {
struct Fields {
    const uint8_t* pos;
    size_t remaining;
    const char* next() {
        const auto* end=static_cast<const uint8_t*>(std::memchr(pos,0,remaining));
        if (!end || pos==end) return nullptr;
        const auto* value=reinterpret_cast<const char*>(pos);
        remaining-=size_t(end-pos)+1;
        pos=end+1;
        return value;
    }
    template<size_t N> bool copy(char (&dest)[N]) {
        const auto* value=next();
        if (!value || std::strlen(value)>=N) return false;
        std::strcpy(dest,value);
        return true;
    }
};
}

void wipe(void* data,size_t n) {
    auto* out=static_cast<volatile uint8_t*>(data);
    while (n--) *out++=0;
}

Request::Result Request::push(uint8_t byte) {
    constexpr char magic[]="BV16";
    if (used_<4 && byte!=magic[used_]) {
        used_=byte=='B' ? 1 : 0;
        if (used_) frame_[0]='B';
        return Partial;
    }
    frame_[used_++]=byte;
    if (used_<7) return Partial;
    const size_t length=frame_[5]+256u*frame_[6];
    if (!length || length>capacity) return Invalid;
    return used_==length+7 ? Complete : Partial;
}

void Request::clear() {
    wipe(frame_,used_);
    used_=0;
}

bool Request::matches(char op,const char* argument) const {
    const auto size=std::strlen(argument)+1;
    return frame_[4]==op && used_==7+size && !std::memcmp(frame_+7,argument,size);
}

#if defined(VFS_ES3C28P)
bool Station::valid() const {
    return ssid[0] && !ssid[32] && !psk[64] && std::strspn(psk,"0123456789abcdef")==64;
}

bool Request::station(Station& dst) const {
    if (frame_[4]!='K') return false;
    wipe(&dst,sizeof dst);
    Fields f{frame_+7,used_-7};
    if (f.copy(dst.ssid) && f.copy(dst.psk) && !f.remaining && dst.valid()) return true;
    wipe(&dst,sizeof dst);
    return false;
}

bool Request::wifi(Profile& dst) const {
    if (frame_[4]!='W') return false;
    wipe(&dst,sizeof dst);
    Fields f{frame_+7,used_-7};
    if (f.copy(dst.ssid) && f.copy(dst.password) && std::strlen(dst.password)>=8 && !f.remaining)
        return true;
    wipe(&dst,sizeof dst);
    return false;
}
#endif

bool Request::profile(Profile& dst) const {
    bool saved=false;
#if defined(VFS_ES3C28P)
    saved=frame_[4]=='L';
#endif
    if (!saved && frame_[4]!='C') return false;
    wipe(&dst,sizeof dst);
    Fields f{frame_+7,used_-7};
    // An accepted configuration is single-use; failure leaves no partial credentials.
    const auto* route=f.next();
    const auto* lead=f.next();
#if defined(VFS_ES3C28P)
    constexpr int limit=119; // Interior of the ±120 sample calibration window.
    constexpr auto expected="measured:es3c28p:adc-dac:24k";
#else
    constexpr int limit=480;
    constexpr auto expected="measured:ws206-v1:slots01:24k";
#endif
    if (!route || std::strcmp(route,expected) || !lead) return false;
    char* end=nullptr;
    long offset=std::strtol(lead,&end,10);
    if (*end || offset < -limit || offset > limit) return false;
    if ((!saved && (!f.copy(dst.ssid) || !f.copy(dst.password) || std::strlen(dst.password)<8)) ||
        !f.copy(dst.uri) || !f.copy(dst.device) || !f.copy(dst.clock) || !f.copy(dst.pem) ||
        f.remaining || std::strncmp(dst.pem,"-----BEGIN CERTIFICATE-----",27) ||
        !std::strstr(dst.pem,"-----END CERTIFICATE-----") || std::strstr(dst.pem,"PRIVATE KEY")) {
        wipe(&dst,sizeof dst);
        return false;
    }
    dst.refLead24=int(offset);
    return true;
}

bool Request::ticket(const char* challenge,Token& dst) const {
    if (frame_[4]!='T') return false;
    Fields f{frame_+7,used_-7};
    const char* echo=f.next();
    if (!echo || std::strcmp(challenge,echo)) return false;
    if (f.copy(dst.value) && !f.remaining) return true;
    wipe(dst.value,sizeof dst.value);
    return false;
}
} // namespace watch
