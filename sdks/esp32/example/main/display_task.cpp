#include "display_task.hpp"
#include "call_screen.hpp"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include <memory>
#include <new>

// Optional BSP hook. Called on the display task, never on the audio or WSS task.
// The BSP owns power, bus, pins, display flush, touch and LVGL tick callback. It
// returns the mounted screen after lv_init(), or nullptr. No second LVGL loop.
#if defined(VFS_ES3C28P)
#include "es3_panel.hpp"
static constexpr auto displayReady=es3_display_ready;
#elif VFS_WS206_V1
#include "ws206_panel.hpp"
static constexpr auto displayReady=ws206_display_ready;
#else
extern "C" lv_obj_t* vfs_board_open_display() __attribute__((weak));
#endif
// Optional full font supplied by the board. The bundled LVGL CJK subset
// cannot display all names and must not be treated as full language support.
extern "C" const lv_font_t* vfs_board_call_font() __attribute__((weak));

namespace voice_ui {
namespace {
struct Display {
    Link link;
    vfs::Captions captions;
    uint32_t last_ms=0;
    bool last_muted=false, last_playing=false, cancelled=false;
    vfs::State last_state=vfs::State::Idle;
    std::atomic<bool> ready{false},finished{false};
};
std::unique_ptr<Display> display;

void draw(void* data) {
    auto& ui=*static_cast<Display*>(data);
    auto* parent=vfs_board_open_display();
    if (parent) {
        const auto* font=vfs_board_call_font ? vfs_board_call_font() : nullptr;
        std::unique_ptr<CallScreen> screen(new (std::nothrow)
            CallScreen(parent,ui.link,font ? font : &lv_font_source_han_sans_sc_16_cjk));
        if (screen) {
#if VFS_WS206_V1 || defined(VFS_ES3C28P)
            // Do not enable calls until the first complete DMA refresh and brightness command.
            lv_refr_now(lv_obj_get_display(parent));
            ui.ready=displayReady();
#else
            ui.ready=true;
#endif
            while (ui.ready && !ui.link.closed()) {
                screen->refresh();
                lv_timer_handler();
#if VFS_WS206_V1 || defined(VFS_ES3C28P)
                if (!displayReady()) ui.link.close();
#endif
                vTaskDelay(pdMS_TO_TICKS(10));
            }
            screen.reset();
#if !VFS_WS206_V1 && !defined(VFS_ES3C28P)
            lv_refr_now(lv_obj_get_display(parent));
#endif
        }
    }
#if VFS_WS206_V1 || defined(VFS_ES3C28P)
    if (parent) vfs_board_close_display();
#endif
    ui.finished=true;
    vTaskDelete(nullptr);
}
} // namespace

vfs::Captions* start() {
    if (display) return nullptr;
#if !VFS_WS206_V1 && !defined(VFS_ES3C28P)
    if (!vfs_board_open_display) return nullptr;
#endif
    display.reset(new (std::nothrow) Display());
    if (!display || xTaskCreate(draw,"voice-ui",8192,display.get(),1,nullptr)!=pdPASS) {
        display.reset();
        return nullptr;
    }
    while (!display->ready && !display->finished) vTaskDelay(pdMS_TO_TICKS(5));
    if (!available()) { close(); return nullptr; }
    return &display->captions;
}

bool available() {
    return display && display->ready && !display->link.closed();
}

bool accepted() {
    return available() && (display->link.take()&Accept);
}

bool idle() {
    if (!available()) return false;
    auto& ui=*display;
    ui.link.take();
    ui.cancelled=false;
    ui.last_state=vfs::State::Idle;
    // Reinitialize in place to avoid a 12 KiB temporary on the call owner's stack.
    new (&ui.captions) vfs::Captions{};
    while (available() && !ui.link.publish(ui.captions,vfs::State::Idle,false,false,0))
        vTaskDelay(1);
    return available();
}

void connecting() {
    if (!available()) return;
    auto& ui=*display;
#if VFS_WS206_V1 || defined(VFS_ES3C28P)
    // Hello is the sole on-screen cancellation path while waiting for a ticket.
    while (available() && !ui.link.publish(ui.captions,vfs::State::Hello,false,false,0))
        vTaskDelay(1);
#else
    if (!ui.link.publish(ui.captions,vfs::State::Hello,false,false,0)) {
        vTaskDelay(1);
        ui.link.publish(ui.captions,vfs::State::Hello,false,false,0);
    }
#endif
}

bool cancelled() {
    if (!available()) return true;
    auto& ui=*display;
    if (ui.link.take()&Hangup) ui.cancelled=true;
    return ui.cancelled;
}

bool update(vfs::Device& device,uint32_t ms) {
    if (!display) return true;
    auto& ui=*display;
    if (!available() || ui.cancelled) return false;
    const auto buttons=ui.link.take();
    if (buttons&Hangup) return false;
    if (buttons&Mute) device.mute(true);
    else if (buttons&Open) device.mute(false);
    if (device.state()==vfs::State::Closed) return false;
    // update() runs only after acceptance. Idle here means WSS hasn't
    // opened yet, not that another call can be accepted.
    const auto state=device.state()==vfs::State::Idle ? vfs::State::Hello : device.state();
    // Never wait for LVGL. Limit full snapshots to ten per second unless call
    // state changed. A busy reader receives the latest revision next poll.
    if (ms-ui.last_ms<100 && state==ui.last_state &&
        device.muted()==ui.last_muted && device.playing()==ui.last_playing) return true;
    if (ui.link.publish(ui.captions,state,device.muted(),device.playing(),ms)) {
        ui.last_ms=ms;
        ui.last_state=state;
        ui.last_muted=device.muted();
        ui.last_playing=device.playing();
    }
    return true;
}

void close() {
    if (!display) return;
    display->link.close();
    // The call has stopped already. Release storage only after LVGL is done.
    while (!display->finished) vTaskDelay(pdMS_TO_TICKS(5));
    display.reset();
}

} // namespace voice_ui
