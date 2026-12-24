#include "call_screen.hpp"
#include <algorithm>
#include <cassert>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <string>
#include <vector>

using namespace voice_ui;
namespace {
int width,height;
std::vector<uint16_t> pixels;
lv_indev_data_t touch{};
unsigned flushes=0;

void render(lv_display_t* display,const lv_area_t* area,uint8_t* src) {
    assert(area->x1>=0 && area->x2<width && area->y1>=0 && area->y2<height);
    const size_t bytes=sizeof(uint16_t)*lv_area_get_width(area);
    for (int y=area->y1;y<=area->y2;++y) {
        std::memcpy(pixels.data()+y*width+area->x1,src,bytes);
        src+=bytes;
    }
    ++flushes;
    lv_display_flush_ready(display);
}

lv_obj_t* find(lv_obj_t* node,const lv_obj_class_t* type,const char* text=nullptr) {
    if (lv_obj_check_type(node,type) && (!text || !std::strcmp(lv_label_get_text(node),text))) return node;
    for (uint32_t i=0;i<lv_obj_get_child_count(node);++i)
        if (auto* found=find(lv_obj_get_child(node,i),type,text)) return found;
    return nullptr;
}

void send(vfs::Session& session,const std::string& body) {
    const auto json=R"({"session_id":"s","conversation_id":"a",)"+body+"}";
    assert(session.text(json.c_str(),100));
}

lv_area_t bounds(lv_obj_t* object) {
    assert(object);
    lv_area_t area;
    lv_obj_get_coords(object,&area);
    assert(area.x1>=0 && area.y1>=0 && area.x2<width && area.y2<height);
    return area;
}

int dimension(const char* arg) {
    char* end=nullptr;
    const long value=std::strtol(arg,&end,10);
    return *arg && !*end && value>=240 && value<=640 ? static_cast<int>(value) : 0;
}
} // namespace

int main(int argc,char** argv) {
    width=argc>2 ? dimension(argv[2]) : 410;
    height=argc>3 ? dimension(argv[3]) : argc>2 ? width : 502;
    if (argc>4 || !width || !height) {
        std::fputs("Usage: screen-test [board.raw [width [height]]], dimensions 240-640\n",stderr);
        return 2;
    }
    pixels.resize(width*height);
    lv_init();
    auto* display=lv_display_create(width,height);
    alignas(16) static uint16_t rows[640*32]{};
    lv_display_set_color_format(display,LV_COLOR_FORMAT_RGB565);
    lv_display_set_buffers(display,rows,nullptr,width*32*sizeof(*rows),LV_DISPLAY_RENDER_MODE_PARTIAL);
    lv_display_set_flush_cb(display,render);
    auto* pointer=lv_indev_create();
    lv_indev_set_type(pointer,LV_INDEV_TYPE_POINTER);
    lv_indev_set_display(pointer,display);
    lv_indev_set_read_cb(pointer,[](lv_indev_t*,lv_indev_data_t* data) { *data=touch; });

    auto* parent=lv_display_get_screen_active(display);
    Link link;
    vfs::Captions text;
    vfs::Session session(&text);
    {
        CallScreen screen(parent,link,&lv_font_source_han_sans_sc_16_cjk);
        auto renderNow=[&]() {
            screen.refresh();
            lv_tick_inc(100);
            lv_refr_now(display);
        };
        auto update=[&](uint32_t ms=120) {
            assert(link.publish(text,session.state(),session.muted(),session.playing(),ms));
            renderNow();
        };
        auto save=[&](const char* suffix) {
            if (argc<2 || !*argv[1]) return;
            const auto path=std::string(argv[1])+suffix;
            auto* out=std::fopen(path.c_str(),"wb");
            assert(out && std::fwrite(pixels.data(),sizeof(uint16_t),pixels.size(),out)==pixels.size());
            assert(std::fclose(out)==0);
        };
        auto point=[&](int x,int y,lv_indev_state_t state) {
            touch.point={x,y};
            touch.state=state;
            lv_tick_inc(20);
            touch.timestamp=lv_tick_get();
            lv_indev_read(pointer);
        };
        auto tap=[&](int x,int y) {
            point(x,y,LV_INDEV_STATE_PRESSED);
            point(x,y,LV_INDEV_STATE_RELEASED);
            return link.take();
        };
        auto visible=[&](Command command) { return lv_obj_is_visible(screen.button(command)); };
        auto blocked=[&](Command command) { return lv_obj_has_state(screen.button(command),LV_STATE_DISABLED); };
        auto caption=[&](const char* value) { return find(parent,&lv_label_class,value); };
        const auto iconColor=lv_color_to_u16(lv_color_hex(0xf0f6ff));
        auto iconPixels=[&](const lv_area_t& area) {
            int count=0;
            for (int row=area.y1;row<=area.y2;++row) {
                const auto start=pixels.begin()+row*width;
                count+=std::count(start+area.x1,start+area.x2+1,iconColor);
            }
            return count;
        };

        update();
        auto* root=lv_obj_get_child(parent,0);
        const auto full=bounds(root);
        assert(lv_area_get_width(&full)==width && lv_area_get_height(&full)==height);
        for (uint32_t i=0;i<lv_obj_get_child_count(root);++i)
            assert(!lv_obj_check_type(lv_obj_get_child(root,i),&lv_label_class));
        auto* level=find(parent,&lv_bar_class);
        assert(level && !lv_bar_get_value(level));
        const auto accept=bounds(screen.button(Accept));
        const int x=(accept.x1+accept.x2)/2, y=(accept.y1+accept.y2)/2;
        assert(visible(Accept) && !visible(Mute) && !visible(Hangup));
        assert(lv_area_get_width(&accept)>=44 && lv_area_get_height(&accept)>=44);
        assert(lv_obj_get_child_count(screen.button(Accept))==0);
        assert(pixels[y*width+x-18]!=pixels[0] && iconPixels(accept)>0);
        const auto logo=lv_color_to_u16(lv_color_hex(0x74cdff));
        assert(pixels[(width/24+4)*width+width/24+8]==logo);
        save(".idle.raw");
        assert(tap(x,y)==Accept);
        update(); // An Idle snapshot can arrive before the owner processes Accept.
        assert(blocked(Accept) && !tap(x,y));

        assert(session.connected("vfs.v1","a",0));
        update(); // The same state also covers a call accepted through BOOT.
        assert(!visible(Accept) && blocked(Accept) && blocked(Mute) && blocked(Hangup));
        assert(!tap(x,y));
        save(".connecting.raw");
        assert(session.text(R"({"type":"session.created","session_id":"s","capabilities":{"input_audio":{"codecs":["pcm16"],"sample_rates":[16000],"chunk_period_ms":20},"output_audio":{"codecs":["pcm16"],"sample_rate":24000},"interaction_modes":["call"],"supports":{"input_snapshots_v1":true,"board_markdown":true}}})",1));
        update();
        assert(!tap(x,y) && !visible(Mute) && !visible(Hangup));
        send(session,R"("type":"conversation.started")");
        update();
        const auto mic=bounds(screen.button(Mute)), end=bounds(screen.button(Hangup));
        assert(screen.button(Open)==screen.button(Mute));
        assert(visible(Mute) && visible(Hangup) && !visible(Accept));
        for (auto command:{Mute,Hangup}) {
            const auto area=bounds(screen.button(command));
            assert(lv_area_get_width(&area)>=44 && lv_area_get_height(&area)>=44);
            assert(lv_obj_get_child_count(screen.button(command))==0);
            assert(iconPixels(area)>0);
        }
        assert(mic.x2<x && x<end.x1 && !tap(x,y));
        save(".silent.raw");

        int16_t pcm[320]{};
        pcm[12]=5400;
        session.capture(pcm,100);
        const std::string first=R"("type":"conversation.item.input_audio_transcription.delta","turn_id":"t1","segment_id":"a","input_epoch":0,"stable_chars":0,)";
        send(session,first+R"("revision":1,"text":"明天")");
        update();
        assert(lv_bar_get_value(level)>0 && caption("明天"));
        save(".partial.raw");
        update(260);
        assert(!lv_bar_get_value(level));
        send(session,first+R"("revision":2,"text":"明天有哪些安排?")");
        send(session,first+R"("revision":1,"text":"明天")");
        send(session,first+R"("revision":2,"text":"冲突")");
        update();
        assert(text.revision_conflict && caption("明天有哪些安排?") && !caption("明天") && !caption("冲突"));
        send(session,R"("type":"conversation.item.input_audio_transcription.completed","turn_id":"t1","segment_id":"a","revision":3,"input_epoch":0,"text":"明天有哪些安排?")");
        send(session,R"("type":"turn.committed","turn_id":"t1","revision":3,"input_epoch":0)");
        const std::string ids=R"("turn_id":"t1","revision":3,"response_id":"r","item_id":"i","epoch":6,)";
        send(session,ids+R"("type":"response.created")");
        send(session,ids+R"("type":"response.output_audio_transcript.delta","delta":"明天上午十点有会。")");
        send(session,ids+R"("type":"barge_in.decision","action":"backchannel")");
        update();
        assert(text.final && !text.revision_conflict && caption(text.input) && caption(text.answer));
        assert(!*text.board && !link.take());
        save(".voice.raw");

        send(session,R"("type":"response.board.display","turn_id":"t1","revision":2,"response_id":"r","item_id":"i","epoch":6,"format":"markdown","markdown":"stale")");
        update();
        assert(!*text.board && !caption("stale"));
        send(session,ids+R"("type":"response.board.display","format":"markdown","markdown":"10:00  查看方案\n14:00  提交方案")");
        update();
        auto* board=caption(text.board);
        assert(board && lv_obj_is_visible(board) && flushes);
        const auto panel=bounds(lv_obj_get_parent(board));
        const auto user=bounds(lv_obj_get_parent(caption(text.input)));
        const auto answer=bounds(lv_obj_get_parent(caption(text.answer)));
        assert(panel.y2<user.y1 && user.y2<answer.y1 && answer.y2<mic.y1);
        assert(bounds(board).y2<=panel.y2 && !lv_label_get_recolor(board));
        save("");

        const std::string next=R"("type":"conversation.item.input_audio_transcription.delta","turn_id":"t2","segment_id":"b","input_epoch":0,"stable_chars":0,)";
        std::string longTurn;
        for (int i=0;i<80;++i) longTurn+="先看明天上午十点的安排，";
        longTurn+="中火，不，大火";
        send(session,next+R"("revision":1,"text":")"+longTurn+R"(")");
        update();
        auto* longCaption=caption(longTurn.c_str());
        assert(longCaption && lv_obj_get_width(longCaption)==lv_area_get_width(&user));
        auto* view=lv_obj_get_parent(longCaption);
        const int tail=lv_obj_get_scroll_y(view);
        assert(tail>0 && lv_obj_get_scroll_bottom(view)==0);
        assert(lv_obj_get_height(longCaption)>lv_obj_get_height(view));
        save(".tail.raw");
        for (int dy:{0,8,16,24,32}) point(width/2,user.y1+3+dy,LV_INDEV_STATE_PRESSED);
        point(width/2,user.y1+35,LV_INDEV_STATE_RELEASED);
        assert(lv_obj_get_scroll_y(view)<tail && !link.take());
        send(session,next+R"("revision":2,"text":")"+std::string(3650,'A')+"小🦔，你好！"+R"(")");
        update();
        assert(caption((std::string(3650,'A')+"小?，你好!").c_str()));
        assert(lv_obj_get_scroll_y(view)>0 && lv_obj_get_scroll_bottom(view)==0);
        send(session,R"("type":"conversation.item.input_audio_transcription.completed","turn_id":"t2","segment_id":"b","revision":3,"input_epoch":0,"text":"小🦔，你好！")");
        update();
        assert(!std::strcmp(text.input,"小🦔，你好！") && caption("小?，你好!"));
        assert(!lv_obj_get_scroll_y(view) && caption(text.board)==board);
        save(".fallback.raw");

        send(session,ids+R"("type":"barge_in.decision","action":"stop")");
        update();
        assert(!caption("明天上午十点有会。") && !*text.board && session.capturing());
        assert(!lv_obj_is_visible(board));
        save(".stopped.raw");
        const std::string newest=R"("turn_id":"t2","revision":3,"response_id":"s","item_id":"k","epoch":7,)";
        send(session,R"("type":"turn.committed","turn_id":"t2","revision":3,"input_epoch":0)");
        send(session,newest+R"("type":"response.created")");
        send(session,newest+R"txt("type":"response.board.display","format":"markdown","markdown":"<img> #ff0000 red# [x](javascript:noop)")txt");
        update();
        auto* literal=caption("<img> #ff0000 red# [x](javascript:noop)");
        assert(literal && !lv_label_get_recolor(literal));

        const int openIconPixels=iconPixels(mic);
        assert(tap(mic.x1+3,y)==Mute);
        session.mute(true,125);
        update();
        assert(!lv_bar_get_value(level) && !caption("小?，你好!"));
        assert(iconPixels(mic)>0 && iconPixels(mic)!=openIconPixels);
        save(".muted.raw");
        assert(tap(mic.x2-3,y)==Open);
        session.mute(false,130);
        update();
        for (const auto state:{vfs::State::Offline,vfs::State::Resuming,vfs::State::Sync,vfs::State::Closed}) {
            assert(link.publish(text,state,false,false,130));
            renderNow();
            assert(blocked(Accept) && blocked(Mute) && blocked(Hangup));
            assert(!tap(mic.x1+3,y) && !tap(end.x2-3,y) && !tap(x,y));
        }
        update();
        assert(tap(end.x2-3,y)==Hangup);
        assert(!tap(mic.x1+3,y) && !tap(end.x2-3,y));
        session.hangup(160);
        update();
        assert(!session.capturing() && !visible(Accept) && !visible(Hangup));
        link.close();
        renderNow();
        assert(!tap(mic.x1+3,y) && !tap(end.x2-3,y) && !tap(x,y));
        assert(std::all_of(pixels.begin(),pixels.end(),[](uint16_t p) { return p==pixels[0]; }));
        save(".ended.raw");
    }
    assert(!lv_obj_get_child_count(parent));
    lv_mem_monitor_t memory{};
    lv_mem_monitor(&memory);
    std::printf("LVGL host pool=%zu peak=%zu, draw buffer=%zu, Link=%zu CallScreen=%zu bytes\n",
        memory.total_size,memory.max_used,width*32*sizeof(*rows),sizeof(Link),sizeof(CallScreen));
    lv_indev_delete(pointer);
    lv_display_delete(display);
    lv_deinit();
    std::printf("PASS %dx%d RGB565 (%u flushes): touch controls and gating, revisions, board, wrapping, fallback, signal, release\n",
                width,height,flushes);
}
