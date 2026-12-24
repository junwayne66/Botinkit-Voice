// Single-owner host for the firmware UI and session. One process per call.
// The parent supplies monotonic milliseconds, WSS messages and audio I/O.
#include "call_screen.hpp"

#include <array>
#include <charconv>
#include <cstring>
#include <iostream>
#include <sstream>
#include <string>

namespace {
constexpr int side=240;
std::array<uint16_t,side*side> pixels{}, presented{};
lv_indev_data_t touch{};

void render(lv_display_t* display,const lv_area_t* area,uint8_t* src) {
    const size_t bytes=sizeof(uint16_t)*lv_area_get_width(area);
    for (int y=area->y1;y<=area->y2;++y) {
        std::memcpy(pixels.data()+y*side+area->x1,src,bytes);
        src+=bytes;
    }
    lv_display_flush_ready(display);
}

void emit(const void* data,size_t length) {
    const auto* bytes=static_cast<const uint8_t*>(data);
    constexpr char digits[]="0123456789abcdef";
    std::string hex(2*length,'0');
    for (size_t i=0;i<length;++i) {
        hex[2*i]=digits[bytes[i]>>4];
        hex[2*i+1]=digits[bytes[i]&15];
    }
    std::cout<<hex<<'\n';
}

bool feed(vfs::Session& session,uint32_t ms,const std::string& op,const std::string& hex) {
    const auto n=hex.size()/2;
    if (!n || n>4096 || hex.size()%2) return false;
    uint8_t bytes[4097];
    for (size_t i=0;i<n;++i) {
        const char* begin=hex.data()+2*i;
        if (std::from_chars(begin,begin+2,bytes[i],16).ptr!=begin+2) return false;
    }
    if (op=="text") {
        bytes[n]=0;
        return !std::memchr(bytes,0,n) && session.text(reinterpret_cast<char*>(bytes),ms);
    }
    if (op=="audio") {
        // A stale output epoch is a dropped frame, not a failed connection.
        session.audio(bytes,n,ms);
        return true;
    }
    int16_t pcm[320];
    if (op!="pcm" || n!=sizeof pcm) return false;
    std::memcpy(pcm,bytes,n);
    session.capture(pcm,ms);
    return true;
}

bool serve(lv_display_t* display,lv_indev_t* pointer,const lv_font_t* font) {
    voice_ui::Link link;
    voice_ui::CallScreen screen(lv_display_get_screen_active(display),link,font);
    vfs::Captions captions;
    vfs::Session session(&captions);
    uint32_t last=0;
    char line[2*4096+32];
    while (std::cin.getline(line,sizeof line)) {
        std::istringstream in(line);
        std::string op,extra;
        uint32_t ms;
        if (!(in>>ms>>op)) return false;
        lv_tick_inc(ms-last);
        last=ms;
        const bool point=op=="down" || op=="up";
        if (point) {
            int x,y;
            if (!(in>>x>>y) || x<0 || x>=side || y<0 || y>=side) return false;
            touch.point={x,y};
            touch.state=op=="down" ? LV_INDEV_STATE_PRESSED : LV_INDEV_STATE_RELEASED;
            touch.timestamp=lv_tick_get();
            lv_indev_read(pointer);
            switch (link.take()) {
            case voice_ui::Accept: std::cout<<"button accept\n"; break;
            case voice_ui::Hangup: std::cout<<"button hangup\n"; break;
            case voice_ui::Mute: session.mute(true,ms); std::cout<<"button mute\n"; break;
            case voice_ui::Open: session.mute(false,ms); std::cout<<"button unmute\n"; break;
            }
        } else if (op=="open") {
            if (!session.connected("vfs.v1","demo",ms)) return false;
        } else if (op=="step") {
            vfs::Speaker frame;
            if (session.speaker(frame)) {
                std::cout<<"play "<<frame.epoch<<' ';
                emit(frame.pcm,frame.n*sizeof(int16_t));
            }
            session.tick(ms);
        } else if (op=="drain") {
            uint16_t epoch,n;
            if (!(in>>epoch>>n)) return false;
            session.drained(epoch,n,ms);
        } else if (op=="lost") session.lost(ms);
        else if (op=="bye") session.hangup(ms);
        else if (op=="gap") session.captureGap(ms);
        else if (op=="tick") session.tick(ms);
        else {
            std::string hex;
            if (!(in>>hex) || !feed(session,ms,op,hex)) return false;
        }
        if (in>>extra) return false;
        vfs::Packet packet;
        while (session.next(packet)) {
            std::cout<<(packet.binary ? "audio " : "text ");
            emit(packet.bytes,packet.size);
        }
        if (op=="step" || point) {
            link.publish(captions,session.state(),session.muted(),session.playing(),ms);
            screen.refresh();
            lv_timer_handler();
            lv_refr_now(display);
            if (pixels!=presented) {
                std::cout<<"screen ";
                emit(pixels.data(),pixels.size()*sizeof(uint16_t));
                presented=pixels;
            }
        }
        std::cout<<"ok "<<session.flushSerial()<<' '<<session.capturing()<<' '<<session.muted()<<std::endl;
    }
    return std::cin.eof();
}
} // namespace

int main() {
    std::ios::sync_with_stdio(false);
    std::cin.tie(nullptr);
    lv_init();
    auto* display=lv_display_create(side,side);
    alignas(16) static uint16_t rows[side*32];
    lv_display_set_color_format(display,LV_COLOR_FORMAT_RGB565);
    lv_display_set_buffers(display,rows,nullptr,sizeof rows,LV_DISPLAY_RENDER_MODE_PARTIAL);
    lv_display_set_flush_cb(display,render);
    auto* pointer=lv_indev_create();
    lv_indev_set_type(pointer,LV_INDEV_TYPE_POINTER);
    lv_indev_set_display(pointer,display);
    lv_indev_set_read_cb(pointer,[](lv_indev_t*,lv_indev_data_t* data){ *data=touch; });
    auto* font=lv_freetype_font_create("/System/Library/Fonts/Hiragino Sans GB.ttc",
        LV_FREETYPE_FONT_RENDER_MODE_BITMAP,16,LV_FREETYPE_FONT_STYLE_NORMAL);
    if (!font) std::cerr<<"Cannot load the local macOS Chinese font\n";
    bool ok=font && serve(display,pointer,font);
    if (font) lv_freetype_font_delete(font);
    lv_indev_delete(pointer);
    lv_display_delete(display);
    lv_deinit();
    if (!ok) std::cout<<"err"<<std::endl;
    return ok ? 0 : 1;
}
