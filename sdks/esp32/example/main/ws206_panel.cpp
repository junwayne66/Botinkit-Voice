// Opt-in for the Waveshare ESP32-S3-Touch-AMOLED-2.06 V1.0 candidate only.
// Register sequence adapted for IDF panel IO from Waveshare's Apache-2.0
// factory BSP, ESP32-S3-Touch-AMOLED-2.06@3de8684cc3b27a8b6aa920157ecf399287528181.
// CO5300 uses the factory's SH8601-compatible QSPI framing. FT3168 registers
// follow the same board's Arduino_FT3x68.h. No secondary LVGL port or I2C bus.
#include "ws206_panel.hpp"
#include "ws206_mount.hpp"
#include "driver/gpio.h"
#include "driver/i2c_master.h"
#include "driver/spi_master.h"
#include "esp_heap_caps.h"
#include "esp_lcd_panel_io.h"
#include "esp_log.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"

#if !VFS_WS206_V1 || !VFS_WATCH16
#error "Select the WS206 V1 candidate explicitly before building its board driver"
#endif

namespace {
constexpr char Tag[] = "ws206-panel";
constexpr int Width=410, Height=502, XGap=22;
constexpr size_t DrawBytes=Width*12*sizeof(uint16_t);
constexpr gpio_num_t PanelReset=GPIO_NUM_8, TouchReset=GPIO_NUM_9;
constexpr uint8_t Brightness=102; // 40% of the controller's 8-bit range.

struct Panel {
    i2c_master_dev_handle_t touch=nullptr;
    esp_lcd_panel_io_handle_t io=nullptr;
    void* buffer=nullptr;
    bool spi=false, lvgl=false, lit=false, failed=false, waitRelease=true;
};
Panel panel;

bool reset(gpio_num_t pin, unsigned lowMs, unsigned settleMs) {
    if (gpio_reset_pin(pin)!=ESP_OK || gpio_set_direction(pin,GPIO_MODE_OUTPUT)!=ESP_OK ||
        gpio_set_level(pin,0)!=ESP_OK) return false;
    vTaskDelay(pdMS_TO_TICKS(lowMs));
    if (gpio_set_level(pin,1)!=ESP_OK) return false;
    vTaskDelay(pdMS_TO_TICKS(settleMs));
    return true;
}

bool touchRead(uint8_t reg, uint8_t* dst, size_t size) {
    return i2c_master_transmit_receive(panel.touch,&reg,1,dst,size,30)==ESP_OK;
}

bool startTouch(i2c_master_bus_handle_t bus) {
    i2c_device_config_t cfg{};
    cfg.dev_addr_length=I2C_ADDR_BIT_LEN_7;
    cfg.device_address=0x38;
    cfg.scl_speed_hz=400000;
    if (!reset(TouchReset,20,50) || i2c_master_bus_add_device(bus,&cfg,&panel.touch)!=ESP_OK)
        return false;
    uint8_t id=0;
    if (!touchRead(0xa0,&id,1) || id!=0x03) {
        ESP_LOGE(Tag,"FT3168 missing or unexpected ID (0x%02x)",id);
        return false;
    }
    uint8_t contact[5];
    return touchRead(0x02,contact,sizeof contact);
}

// Poll the first contact from LVGL. GPIO38 is reserved for TP_INT, not driven.
void readTouch(lv_indev_t* dev, lv_indev_data_t* data) {
    data->state=LV_INDEV_STATE_RELEASED;
    uint8_t contact[5];
    if (!panel.lit || panel.failed) return;
    if (!touchRead(0x02,contact,sizeof contact)) {
        ESP_LOGE(Tag,"Touch unavailable, disabling call controls");
        panel.failed=true;
        lv_indev_reset(dev,nullptr);
        return;
    }
    const int count=contact[0]&15;
    if (!count) {
        panel.waitRelease=false;
        return;
    }
    // A held finger at startup or after an ambiguous contact is not an Accept tap.
    if (panel.waitRelease) return;
    const int x=((contact[1]&15)<<8)|contact[2];
    const int y=((contact[3]&15)<<8)|contact[4];
    if (count!=1 || x>=Width || y>=Height) {
        panel.waitRelease=true;
        lv_indev_reset(dev,nullptr);
        return;
    }
    data->point={x,y};
    data->state=LV_INDEV_STATE_PRESSED;
}

bool command(uint8_t reg, const uint8_t* bytes=nullptr, size_t size=0) {
    return esp_lcd_panel_io_tx_param(panel.io,0x02000000|(reg<<8),bytes,size)==ESP_OK;
}

bool window(uint8_t reg, int from, int to) {
    const uint8_t range[]={uint8_t(from>>8),uint8_t(from),uint8_t(to>>8),uint8_t(to)};
    return command(reg,range,sizeof range);
}

bool startPanel() {
    // The factory profile uses partial RAM writes. TE (GPIO13) is not driven.
    spi_bus_config_t bus{};
    bus.sclk_io_num=11;
    bus.data0_io_num=4;
    bus.data1_io_num=5;
    bus.data2_io_num=6;
    bus.data3_io_num=7;
    bus.data4_io_num=bus.data5_io_num=bus.data6_io_num=bus.data7_io_num=-1;
    bus.max_transfer_sz=DrawBytes;
    if (spi_bus_initialize(SPI2_HOST,&bus,SPI_DMA_CH_AUTO)!=ESP_OK) return false;
    panel.spi=true;
    esp_lcd_panel_io_spi_config_t io{};
    io.cs_gpio_num=GPIO_NUM_12;
    io.dc_gpio_num=GPIO_NUM_NC;
    io.pclk_hz=40000000;
    io.lcd_cmd_bits=32;
    io.lcd_param_bits=8;
    io.trans_queue_depth=1;
    io.flags.quad_mode=1;
    if (esp_lcd_new_panel_io_spi(SPI2_HOST,&io,&panel.io)!=ESP_OK ||
        !reset(PanelReset,10,150)) return false;

    struct Cmd { uint8_t reg, size, waitMs, params[2]; };
    constexpr Cmd init[]={
        {0x36,1,0,{0}}, {0x3a,1,0,{0x55}}, {0x11,0,120,{}},
        {0xc4,1,0,{0x80}}, {0x44,2,0,{0x01,0xd1}}, {0x35,1,0,{0}},
        {0x53,1,10,{0x20}}, {0x63,1,10,{0xff}}, {0x51,1,10,{0}}
    };
    for (const auto& c:init) {
        if (!command(c.reg,c.params,c.size)) return false;
        if (c.waitMs) vTaskDelay(pdMS_TO_TICKS(c.waitMs));
    }
    if (!window(0x2a,XGap,XGap+Width-1) || !window(0x2b,0,Height-1) || !command(0x29))
        return false;
    vTaskDelay(pdMS_TO_TICKS(10));
    return true;
}

void alignArea(lv_event_t* event) {
    auto* area=static_cast<lv_area_t*>(lv_event_get_param(event));
    area->x1&=~1;
    area->y1&=~1;
    area->x2|=1;
    area->y2|=1;
}

void flush(lv_display_t* display, const lv_area_t* area, uint8_t* pixels) {
    if (!panel.failed) {
        const auto count=lv_area_get_size(area);
        lv_draw_sw_rgb565_swap(pixels,count);
        // IDF 6.1 tx_param with no command drains queued color DMA before LVGL
        // reuses our single partial buffer. Only this display task waits.
        panel.failed=!window(0x2a,area->x1+XGap,area->x2+XGap) ||
                     !window(0x2b,area->y1,area->y2) ||
                     esp_lcd_panel_io_tx_color(panel.io,0x32002c00,pixels,count*2)!=ESP_OK ||
                     esp_lcd_panel_io_tx_param(panel.io,-1,nullptr,0)!=ESP_OK;
        if (!panel.failed && !panel.lit && lv_display_flush_is_last(display)) {
            panel.lit=command(0x51,&Brightness,1);
            panel.failed=!panel.lit;
        }
        if (panel.failed) ESP_LOGE(Tag,"AMOLED transfer failed, touch disabled");
    }
    lv_display_flush_ready(display);
}

lv_obj_t* mount() {
    auto bus=voice_board::controlBus206();
    if (!bus || !startTouch(bus) || !startPanel()) return nullptr;
    panel.buffer=heap_caps_malloc(DrawBytes,MALLOC_CAP_DMA|MALLOC_CAP_INTERNAL);
    if (!panel.buffer) return nullptr;
    lv_init();
    panel.lvgl=true;
    lv_tick_set_cb([]() -> uint32_t { return esp_timer_get_time()/1000; });
    auto* display=lv_display_create(Width,Height);
    if (!display) return nullptr;
    lv_display_set_color_format(display,LV_COLOR_FORMAT_RGB565);
    lv_display_set_buffers(display,panel.buffer,nullptr,DrawBytes,LV_DISPLAY_RENDER_MODE_PARTIAL);
    lv_display_set_flush_cb(display,flush);
    lv_display_add_event_cb(display,alignArea,LV_EVENT_INVALIDATE_AREA,nullptr);
    auto* input=lv_indev_create();
    if (!input) return nullptr;
    lv_indev_set_type(input,LV_INDEV_TYPE_POINTER);
    lv_indev_set_display(input,display);
    lv_indev_set_read_cb(input,readTouch);
    return lv_display_get_screen_active(display);
}
} // namespace

extern "C" lv_obj_t* vfs_board_open_display() {
    auto* screen=mount();
    if (!screen) {
        ESP_LOGE(Tag,"Display/touch unavailable");
        vfs_board_close_display();
    }
    return screen;
}

bool ws206_display_ready() {
    return panel.lit && !panel.failed;
}

extern "C" void vfs_board_close_display() {
    if (panel.lvgl) lv_deinit();
    if (panel.io) {
        command(0x28);
        esp_lcd_panel_io_del(panel.io);
        gpio_reset_pin(PanelReset);
    }
    if (panel.spi) spi_bus_free(SPI2_HOST);
    if (panel.touch) i2c_master_bus_rm_device(panel.touch);
    gpio_reset_pin(TouchReset);
    heap_caps_free(panel.buffer);
    panel={};
}
