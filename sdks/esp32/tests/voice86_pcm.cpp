// Offline, synthetic mono S16LE/24k -> left slot of the Voice86 digital front
// end -> S16LE/16k. No AFE substitution: this probes the boundary before AEC.
#include "duplex.hpp"
#include <algorithm>
#include <cstdio>

int main() {
    using namespace voice86;
    Bus bus;
    bus.listen(true);
    PairedConverter converter;
    if (!converter.reset(0)) return 1;
    int32_t tx[2][240]{};
    uint64_t us=100000;
    for (;;) {
        int16_t frame[480]{};
        const auto n=std::fread(frame,sizeof(int16_t),480,stdin);
        if (!n) return std::ferror(stdin)?1:0;
        Pair p;
        for (int k=0;k<4;k++) {
            int32_t raw[240]{};
            for (int j=0;j<frames;j++) raw[2*j]=int32_t(frame[k*frames+j])*65536;
            bus.received(raw,us+=5000);
            bus.sent(tx[k%2]);
            if (bus.take(p)!=1 || converter.append(p)!=(k%2==1)) return 1;
            if (k%2==0) continue;
            vfs::afe::Block block{};
            if (converter.read(block)!=160 ||
                std::any_of(block.ref,block.ref+160,[](int16_t x){return x!=0;}) ||
                std::fwrite(block.mic,sizeof(int16_t),160,stdout)!=160) return 1;
        }
    }
}
