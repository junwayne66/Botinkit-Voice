#pragma once

#include "vfs_session.hpp"
#include "lvgl.h"
#include <atomic>

namespace voice_ui {

enum Command : unsigned { Mute=1, Open=2, Accept=4, Hangup=8 };

// Events flow toward the audio owner; neither a slow panel nor a stalled draw
// can hold a session lock. The owner may coalesce visual revisions.
class Link {
public:
    struct Frame {
        vfs::Captions text;
        vfs::State state=vfs::State::Idle;
        bool muted=false, replying=false;
        uint32_t ms=0;
    };

    bool publish(const vfs::Captions& captions,vfs::State state,bool muted,bool replying,uint32_t ms) {
        if (busy_.test_and_set()) return false;
        latest_.text=captions;
        latest_.state=state;
        latest_.muted=muted;
        latest_.replying=replying;
        latest_.ms=ms;
        changed_=true;
        busy_.clear();
        return true;
    }
    bool read(Frame& out) {
        if (busy_.test_and_set()) return false;
        bool fresh=changed_;
        if (fresh) out=latest_;
        changed_=false;
        busy_.clear();
        return fresh;
    }

    void post(Command button) { pending_.fetch_or(button); }
    unsigned take() { return pending_.exchange(0); }
    void close() { closed_=true; }
    bool closed() const { return closed_.load(); }
private:
    std::atomic_flag busy_=ATOMIC_FLAG_INIT;
    std::atomic<unsigned> pending_{0};
    std::atomic<bool> closed_{false};
    Frame latest_{};
    bool changed_=false;
};

// Construct, refresh and destroy on the LVGL task with an already owned display.
// A board can supply a full CJK font instead of the small bundled LVGL subset.
class CallScreen {
public:
    CallScreen(lv_obj_t* parent,Link& link,const lv_font_t* font);
    ~CallScreen();
    CallScreen(const CallScreen&)=delete;
    CallScreen& operator=(const CallScreen&)=delete;
    void refresh();
    lv_obj_t* button(Command action) const;
private:
    Link& link_;
    Link::Frame frame_;
    lv_obj_t *root_, *status_, *level_, *orb_, *bars_[5];
    lv_obj_t *board_, *captions_, *user_, *answer_, *accept_, *mic_, *end_;
    int activeY_,idleY_;
    uint32_t rendered_=0;
    bool first_=true, accepting_=false, hanging_up_=false;
    static void clicked(lv_event_t*);
    static void drawIcon(lv_event_t*);
    lv_obj_t* makeButton(int x,int y,int w,int h,uint32_t color);
    void updateControls();
};

} // namespace voice_ui
