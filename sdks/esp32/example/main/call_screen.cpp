#include "call_screen.hpp"
#include <algorithm>
#include <cstring>

namespace voice_ui {
namespace {
constexpr uint32_t ink=0xf0f6ff, dim=0x95abc3, sky=0x74cdff, green=0x40db9a, amber=0xf2bc68;
constexpr uint32_t surface=0x091425, card=0x162740, mic_color=0x234664;

// Session supplies valid UTF-8. Replace missing glyphs in the UI's copy only.
void displayText(char* text,const lv_font_t* font) {
    char* out=text;
    while (*text) {
        const char* start=text;
        uint32_t cp=static_cast<unsigned char>(*text++);
        if (cp<128) {
            *out++=static_cast<char>(cp);
            continue;
        }
        int rest=cp<0xe0 ? 1 : cp<0xf0 ? 2 : 3;
        cp&=rest==1 ? 31 : rest==2 ? 15 : 7;
        while (rest--) cp=(cp<<6)|(static_cast<unsigned char>(*text++)&63);

        lv_font_glyph_dsc_t glyph{};
        if (!lv_font_get_glyph_dsc(font,&glyph,cp,0) || glyph.is_placeholder)
            *out++=cp==0xff01 ? '!' : '?';
        else
            while (start!=text) *out++=*start++;
    }
    *out=0;
}

lv_obj_t* box(lv_obj_t* parent,int x,int y,int w,int h) {
    auto* obj=lv_obj_create(parent);
    lv_obj_remove_style_all(obj);
    lv_obj_set_pos(obj,x,y);
    lv_obj_set_size(obj,w,h);
    lv_obj_remove_flag(obj,LV_OBJ_FLAG_SCROLLABLE);
    lv_obj_remove_flag(obj,LV_OBJ_FLAG_CLICKABLE);
    return obj;
}

void fill(lv_obj_t* obj,uint32_t color,int radius) {
    lv_obj_set_style_bg_color(obj,lv_color_hex(color),0);
    lv_obj_set_style_bg_opa(obj,LV_OPA_COVER,0);
    lv_obj_set_style_radius(obj,radius,0);
}

lv_obj_t* label(lv_obj_t* parent,int x,int y,int w,uint32_t color,const char* text) {
    auto* obj=lv_label_create(parent);
    lv_label_set_recolor(obj,false);
    lv_label_set_text(obj,text);
    lv_obj_set_pos(obj,x,y);
    lv_obj_set_width(obj,w);
    lv_obj_set_style_text_color(obj,lv_color_hex(color),0);
    return obj;
}

lv_obj_t* textView(lv_obj_t* parent,int x,int y,int w,int h,int pad,uint32_t color) {
    auto* view=box(parent,x,y,w,h);
    lv_obj_add_flag(view,LV_OBJ_FLAG_SCROLLABLE);
    lv_obj_add_flag(view,LV_OBJ_FLAG_CLICKABLE);
    lv_obj_remove_flag(view,LV_OBJ_FLAG_SCROLL_CHAIN);
    lv_obj_remove_flag(view,LV_OBJ_FLAG_SCROLL_ELASTIC);
    // Momentum would move the text again after a live revision resets the scroll.
    lv_obj_remove_flag(view,LV_OBJ_FLAG_SCROLL_MOMENTUM);
    lv_obj_set_scroll_dir(view,LV_DIR_VER);
    lv_obj_set_scrollbar_mode(view,LV_SCROLLBAR_MODE_OFF);
    lv_obj_set_style_pad_all(view,pad,0);
    return label(view,0,0,w-2*pad,color,"");
}

void updateText(lv_obj_t* obj,const char* text,bool tail) {
    if (!std::strcmp(lv_label_get_text(obj),text)) return;
    lv_label_set_text(obj,text);
    lv_obj_update_layout(obj);
    auto* view=lv_obj_get_parent(obj);
    lv_obj_scroll_to_y(view,tail ? lv_obj_get_scroll_y(view)+lv_obj_get_scroll_bottom(view) : 0,LV_ANIM_OFF);
}

void control(lv_obj_t* button,bool show,bool enabled) {
    lv_obj_set_flag(button,LV_OBJ_FLAG_HIDDEN,!show);
    if (enabled) lv_obj_remove_state(button,LV_STATE_DISABLED);
    else lv_obj_add_state(button,LV_STATE_DISABLED);
}

template<size_t N>
void stroke(lv_layer_t* layer,lv_point_t origin,const lv_point_t (&path)[N],int width,uint32_t color) {
    lv_draw_line_dsc_t line;
    lv_draw_line_dsc_init(&line);
    line.color=lv_color_hex(color);
    line.width=width;
    line.round_start=line.round_end=true;
    for (size_t i=1;i<N;++i) {
        line.p1.x=origin.x+path[i-1].x;
        line.p1.y=origin.y+path[i-1].y;
        line.p2.x=origin.x+path[i].x;
        line.p2.y=origin.y+path[i].y;
        lv_draw_line(layer,&line);
    }
}
} // namespace

CallScreen::CallScreen(lv_obj_t* parent,Link& link,const lv_font_t* font):link_(link) {
    lv_obj_update_layout(parent);
    const int w=lv_obj_get_content_width(parent), h=lv_obj_get_content_height(parent);
    const int edge=w/24, gap=std::max(6,w/36), line=font->line_height;
    const int buttonH=std::clamp(h/6,44,58), buttonW=std::clamp(w/4,54,88);
    const int buttonY=h-edge-buttonH, captionH=2*line+2;
    const int captionY=buttonY-gap-2*captionH-gap;
    const int panelY=edge+17, panelH=captionY-gap-panelY;
    const int pad=std::min(edge,10);

    root_=box(parent,0,0,w,h);
    fill(root_,surface,0);
    lv_obj_set_style_text_font(root_,font,0);
    lv_obj_set_style_text_line_space(root_,2,0);

    constexpr int heights[]={3,9,13,7,4};
    for (int i=0;i<5;++i)
        fill(box(root_,edge+4*i,edge+4-heights[i]/2,2,heights[i]),sky,LV_RADIUS_CIRCLE);
    status_=box(root_,w-edge-44,edge,8,8);
    fill(status_,dim,LV_RADIUS_CIRCLE);
    level_=lv_bar_create(root_);
    lv_obj_remove_style_all(level_);
    lv_obj_set_pos(level_,w-edge-30,edge+2);
    lv_obj_set_size(level_,30,4);
    fill(level_,0x273850,LV_RADIUS_CIRCLE);
    lv_obj_set_style_bg_color(level_,lv_color_hex(green),LV_PART_INDICATOR);
    lv_obj_set_style_bg_opa(level_,LV_OPA_COVER,LV_PART_INDICATOR);
    lv_obj_set_style_radius(level_,LV_RADIUS_CIRCLE,LV_PART_INDICATOR);

    const int diameter=std::min(w/3,panelH);
    activeY_=panelY+(panelH-diameter)/2;
    idleY_=(panelY+buttonY-diameter)/2;
    orb_=box(root_,(w-diameter)/2,idleY_,diameter,diameter);
    fill(orb_,0x204678,LV_RADIUS_CIRCLE);
    lv_obj_set_style_bg_grad_color(orb_,lv_color_hex(0x162c52),0);
    lv_obj_set_style_bg_grad_dir(orb_,LV_GRAD_DIR_VER,0);
    for (int i=0;i<5;++i) {
        bars_[i]=box(orb_,0,0,std::max(3,diameter/16),4);
        fill(bars_[i],sky,LV_RADIUS_CIRCLE);
        lv_obj_align(bars_[i],LV_ALIGN_CENTER,(i-2)*diameter/8,0);
    }

    board_=textView(root_,edge,panelY,w-2*edge,panelH,pad,ink);
    fill(lv_obj_get_parent(board_),card,edge);
    lv_obj_add_flag(lv_obj_get_parent(board_),LV_OBJ_FLAG_HIDDEN);

    captions_=box(root_,edge,captionY,w-2*edge,2*captionH+gap);
    const int indent=line+gap;
    const int textWidth=w-2*edge-indent;
    label(captions_,0,0,indent,dim,"你");
    label(captions_,0,captionH+gap,indent,dim,"AI");
    user_=textView(captions_,indent,0,textWidth,captionH,0,ink);
    answer_=textView(captions_,indent,captionH+gap,textWidth,captionH,0,sky);
    lv_obj_add_flag(captions_,LV_OBJ_FLAG_HIDDEN);

    accept_=makeButton((w-buttonW)/2,buttonY,buttonW,buttonH,0x16834f);
    mic_=makeButton(w/2-gap-buttonW,buttonY,buttonW,buttonH,mic_color);
    end_=makeButton(w/2+gap,buttonY,buttonW,buttonH,0xbe354e);
    updateControls();
}

CallScreen::~CallScreen() { lv_obj_delete(root_); }

lv_obj_t* CallScreen::makeButton(int x,int y,int w,int h,uint32_t color) {
    auto* button=lv_button_create(root_);
    lv_obj_remove_style_all(button);
    lv_obj_set_pos(button,x,y);
    lv_obj_set_size(button,w,h);
    fill(button,color,LV_RADIUS_CIRCLE);
    lv_obj_set_style_bg_opa(button,LV_OPA_70,LV_STATE_PRESSED);
    lv_obj_add_event_cb(button,clicked,LV_EVENT_CLICKED,this);
    lv_obj_add_event_cb(button,drawIcon,LV_EVENT_DRAW_MAIN,this);
    return button;
}

lv_obj_t* CallScreen::button(Command action) const {
    switch (action) {
    case Accept: return accept_;
    case Hangup: return end_;
    case Mute:
    case Open: return mic_;
    }
    return nullptr;
}

void CallScreen::clicked(lv_event_t* event) {
    auto& ui=*static_cast<CallScreen*>(lv_event_get_user_data(event));
    auto* target=lv_event_get_current_target_obj(event);
    if (ui.link_.closed() || lv_obj_has_state(target,LV_STATE_DISABLED)) return;
    if (target==ui.accept_) {
        ui.accepting_=true;
        ui.updateControls();
        ui.link_.post(Accept);
    } else if (target==ui.end_) {
        ui.hanging_up_=true;
        ui.updateControls();
        ui.link_.post(Hangup);
    } else {
        ui.link_.post(ui.frame_.muted ? Open : Mute);
    }
}

void CallScreen::drawIcon(lv_event_t* event) {
    const auto& ui=*static_cast<CallScreen*>(lv_event_get_user_data(event));
    auto* button=lv_event_get_current_target_obj(event);
    auto* layer=lv_event_get_layer(event);
    lv_area_t area;
    lv_obj_get_coords(button,&area);
    const lv_point_t origin{(area.x1+area.x2)/2-11,(area.y1+area.y2)/2-11};
    if (button==ui.accept_) {
        stroke(layer,origin,{{5,5},{5,9},{8,14},{13,17},{17,18}},3,ink);
        stroke(layer,origin,{{5,5},{7,4},{9,7}},4,ink);
        stroke(layer,origin,{{15,15},{18,16},{17,18}},4,ink);
    } else if (button==ui.end_) {
        stroke(layer,origin,{{2,14},{4,10},{8,8},{14,8},{18,10},{20,14}},3,ink);
        stroke(layer,origin,{{2,14},{5,14},{6,11}},4,ink);
        stroke(layer,origin,{{16,11},{17,14},{20,14}},4,ink);
    } else {
        stroke(layer,origin,{{11,4},{11,11}},6,ink);
        stroke(layer,origin,{{4,10},{4,13},{6,16},{9,17},{13,17},{16,16},{18,13},{18,10}},2,ink);
        stroke(layer,origin,{{11,17},{11,21}},2,ink);
        stroke(layer,origin,{{7,21},{15,21}},2,ink);
        if (ui.frame_.muted) {
            stroke(layer,origin,{{3,3},{19,19}},5,mic_color);
            stroke(layer,origin,{{3,3},{19,19}},2,ink);
        }
    }
}

void CallScreen::updateControls() {
    const bool idle=frame_.state==vfs::State::Idle && !accepting_;
    const bool active=frame_.state==vfs::State::Active;
    lv_obj_set_y(orb_,active ? activeY_ : idleY_);
    control(accept_,idle,idle);
    control(mic_,active,active && !hanging_up_);
#if VFS_WS206_V1 || defined(VFS_ES3C28P)
    const bool canEnd=frame_.state!=vfs::State::Idle && frame_.state!=vfs::State::Closed;
    control(end_,canEnd,canEnd && !hanging_up_);
#else
    control(end_,active,active && !hanging_up_);
#endif
    uint32_t status=dim;
    if (active) {
        status=frame_.replying || frame_.text.listen_only ? sky : green;
        if (frame_.muted || frame_.text.revision_conflict || hanging_up_) status=amber;
    } else if (!idle && frame_.state!=vfs::State::Closed) {
        status=amber;
    }
    lv_obj_set_style_bg_color(status_,lv_color_hex(status),0);
}

void CallScreen::refresh() {
    if (link_.closed()) {
        lv_obj_add_flag(root_,LV_OBJ_FLAG_HIDDEN);
        return;
    }
    const bool wasMuted=frame_.muted;
    if (!link_.read(frame_)) return;
    const auto& c=frame_.text;
    const bool active=frame_.state==vfs::State::Active;
#if VFS_WS206_V1 || defined(VFS_ES3C28P)
    // The owner publishes Idle only on a fresh call cycle. Connecting and
    // Active snapshots can be coalesced while a Hangup is in flight.
    accepting_=false;
    if (frame_.state==vfs::State::Idle) hanging_up_=false;
#else
    if (frame_.state!=vfs::State::Idle) accepting_=false;
    if (!active) hanging_up_=false;
#endif
    updateControls();
    if (wasMuted!=frame_.muted) lv_obj_invalidate(mic_);

    const bool live=active && !frame_.muted && frame_.ms-c.captured_ms<160 && c.peak>0;
    const int volume=live ? std::min(100,1+int(c.peak)/96) : 0;
    lv_bar_set_value(level_,volume,LV_ANIM_OFF);
    for (int i=0;i<5;++i) {
        const int weight=i==2 ? 60 : i%2 ? 38 : 20;
        lv_obj_set_height(bars_[i],4+volume*weight*lv_obj_get_height(orb_)/10000);
    }

    const bool boardVisible=active && *c.board;
    lv_obj_set_flag(lv_obj_get_parent(board_),LV_OBJ_FLAG_HIDDEN,!boardVisible);
    lv_obj_set_flag(orb_,LV_OBJ_FLAG_HIDDEN,boardVisible);
    lv_obj_set_flag(captions_,LV_OBJ_FLAG_HIDDEN,!active);
    if (!active) {
        first_=true;
        return;
    }
    if (!first_ && rendered_==c.changes) return;
    first_=false;
    rendered_=c.changes;
    const auto* font=lv_obj_get_style_text_font(root_,LV_PART_MAIN);
    displayText(frame_.text.input,font);
    displayText(frame_.text.answer,font);
    displayText(frame_.text.board,font);
    updateText(user_,c.input,true);
    lv_obj_set_style_text_color(user_,lv_color_hex(c.final ? ink : dim),0);
    updateText(answer_,c.answer,true);
    updateText(board_,c.board,false);
}

} // namespace voice_ui
