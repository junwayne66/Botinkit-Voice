#include "es3_panel.hpp"
#include "driver/gpio.h"
#include "driver/i2c_master.h"
#include "driver/spi_master.h"
#include "es3_bus.hpp"
#include "esp_heap_caps.h"
#include "esp_lcd_ili9341.h"
#include "esp_lcd_io_spi.h"
#include "esp_lcd_panel_commands.h"
#include "esp_lcd_panel_io.h"
#include "esp_lcd_panel_ops.h"
#include "esp_log.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include <atomic>

namespace {
constexpr char Tag[]="es3-panel";
constexpr int Width=240, Height=320;
constexpr size_t DrawBytes=Width*16*sizeof(uint16_t);
constexpr gpio_num_t Light=GPIO_NUM_45, TouchReset=GPIO_NUM_18, TouchInt=GPIO_NUM_17;

struct Panel {
    esp_lcd_panel_io_handle_t io=nullptr;
    esp_lcd_panel_handle_t lcd=nullptr;
    i2c_master_dev_handle_t touch=nullptr;
    void* pixels=nullptr;
    bool lightPin=false, touchPins=false, spi=false, lvgl=false;
    bool failed=false, waitRelease=true, pressed=false;
};
Panel panel;
std::atomic<bool> ready{false}, touchReady{false};
std::atomic<uint32_t> contacts{0};

bool initLcd() {
    if (gpio_set_level(Light,0)!=ESP_OK || gpio_set_direction(Light,GPIO_MODE_OUTPUT)!=ESP_OK)
        return false;
    panel.lightPin=true;
    spi_bus_config_t spi{};
    spi.mosi_io_num=11;
    spi.miso_io_num=13;
    spi.sclk_io_num=12;
    spi.quadwp_io_num=spi.quadhd_io_num=-1;
    spi.data4_io_num=spi.data5_io_num=spi.data6_io_num=spi.data7_io_num=-1;
    spi.max_transfer_sz=DrawBytes;
    if (spi_bus_initialize(SPI2_HOST,&spi,SPI_DMA_CH_AUTO)!=ESP_OK) return false;
    panel.spi=true;
    esp_lcd_panel_io_spi_config_t io{};
    io.cs_gpio_num=GPIO_NUM_10;
    io.dc_gpio_num=GPIO_NUM_46;
    io.spi_mode=0;
    io.pclk_hz=20000000;
    io.lcd_cmd_bits=8;
    io.lcd_param_bits=8;
    io.trans_queue_depth=1;
    if (esp_lcd_new_panel_io_spi(SPI2_HOST,&io,&panel.io)!=ESP_OK) return false;

    esp_lcd_panel_dev_config_t cfg{};
    cfg.reset_gpio_num=GPIO_NUM_NC; // LCD reset shares EN. Use a software reset only.
    cfg.rgb_ele_order=LCD_RGB_ELEMENT_ORDER_BGR;
    cfg.bits_per_pixel=16;
    if (esp_lcd_new_panel_ili9341(panel.io,&cfg,&panel.lcd)!=ESP_OK) return false;
    auto lcd=panel.lcd;
    return esp_lcd_panel_reset(lcd)==ESP_OK &&
           esp_lcd_panel_init(lcd)==ESP_OK &&
           esp_lcd_panel_invert_color(lcd,false)==ESP_OK &&
           esp_lcd_panel_swap_xy(lcd,false)==ESP_OK &&
           esp_lcd_panel_mirror(lcd,true,false)==ESP_OK &&
           esp_lcd_panel_disp_on_off(lcd,true)==ESP_OK;
}

bool readPoint(uint8_t (&point)[5]) {
    constexpr uint8_t status=0x02;
    return i2c_master_transmit_receive(panel.touch,&status,1,point,sizeof point,30)==ESP_OK;
}

bool initTouch(i2c_master_bus_handle_t bus) {
    if (gpio_set_level(TouchReset,1)!=ESP_OK ||
        gpio_set_direction(TouchReset,GPIO_MODE_OUTPUT)!=ESP_OK) return false;
    panel.touchPins=true;
    if (gpio_set_direction(TouchInt,GPIO_MODE_INPUT)!=ESP_OK ||
        gpio_set_level(TouchReset,0)!=ESP_OK) return false;
    vTaskDelay(pdMS_TO_TICKS(10));
    if (gpio_set_level(TouchReset,1)!=ESP_OK) return false;
    vTaskDelay(pdMS_TO_TICKS(200));

    i2c_device_config_t cfg{};
    cfg.dev_addr_length=I2C_ADDR_BIT_LEN_7;
    cfg.device_address=0x38;
    cfg.scl_speed_hz=400000;
    uint8_t point[5];
    return i2c_master_bus_add_device(bus,&cfg,&panel.touch)==ESP_OK && readPoint(point);
}

void fail(const char* reason) {
    ready=false;
    panel.failed=true;
    gpio_set_level(Light,0);
    ESP_LOGE(Tag,"%s",reason);
}

void touch(lv_indev_t* input,lv_indev_data_t* data) {
    data->state=LV_INDEV_STATE_RELEASED;
    if (!ready.load()) return;
    uint8_t raw[5];
    if (!readPoint(raw)) {
        touchReady=false;
        fail("touch read failed");
        lv_indev_reset(input,nullptr);
        return;
    }
    const int n=raw[0]&15;
    if (!n) {
        panel.pressed=false;
        panel.waitRelease=false;
        return;
    }
    // Ignore touches held over startup or following a multi-contact ambiguity.
    if (panel.waitRelease) return;
    const int x=((raw[1]&15)<<8)|raw[2];
    const int y=((raw[3]&15)<<8)|raw[4];
    if (n!=1 || x>=Width || y>=Height) {
        panel.waitRelease=true;
        panel.pressed=false;
        lv_indev_reset(input,nullptr);
        return;
    }
    if (!panel.pressed) {
        contacts.fetch_add(1,std::memory_order_relaxed);
        panel.pressed=true;
    }
    // Only the LCD scan is mirrored. The FT6336G coordinates are native portrait.
    data->point={x,y};
    data->state=LV_INDEV_STATE_PRESSED;
}

bool window(int cmd,int first,int last) {
    const uint8_t span[]={uint8_t(first>>8),uint8_t(first),uint8_t(last>>8),uint8_t(last)};
    return esp_lcd_panel_io_tx_param(panel.io,cmd,span,sizeof span)==ESP_OK;
}

void flush(lv_display_t* display,const lv_area_t* area,uint8_t* pixels) {
    if (!panel.failed) {
        const auto count=lv_area_get_size(area);
        lv_draw_sw_rgb565_swap(pixels,count);
        // ili9341 2.1.0 draw_bitmap ignores the color enqueue result. Check it
        // directly, then drain DMA before returning this single LVGL buffer.
        bool ok=window(LCD_CMD_CASET,area->x1,area->x2) &&
                window(LCD_CMD_RASET,area->y1,area->y2) &&
                esp_lcd_panel_io_tx_color(panel.io,LCD_CMD_RAMWR,pixels,count*2)==ESP_OK;
        if (esp_lcd_panel_io_tx_param(panel.io,-1,nullptr,0)!=ESP_OK) ok=false;
        if (!ok) fail("display transfer failed");
        else if (!ready.load() && lv_display_flush_is_last(display)) {
            if (gpio_set_level(Light,1)==ESP_OK) ready=true;
            else fail("backlight failed");
        }
    }
    lv_display_flush_ready(display);
}

lv_obj_t* openPanel() {
    auto bus=voice_board::es3ControlBus();
    if (!bus || !initLcd() || !initTouch(bus)) return nullptr;
    touchReady=true;
    panel.pixels=heap_caps_malloc(DrawBytes,MALLOC_CAP_INTERNAL|MALLOC_CAP_DMA);
    if (!panel.pixels) return nullptr;
    lv_init();
    panel.lvgl=true;
    lv_tick_set_cb([]() -> uint32_t { return esp_timer_get_time()/1000; });
    auto* display=lv_display_create(Width,Height);
    if (!display) return nullptr;
    lv_display_set_color_format(display,LV_COLOR_FORMAT_RGB565);
    lv_display_set_buffers(display,panel.pixels,nullptr,DrawBytes,LV_DISPLAY_RENDER_MODE_PARTIAL);
    lv_display_set_flush_cb(display,flush);
    auto* input=lv_indev_create();
    if (!input) return nullptr;
    lv_indev_set_type(input,LV_INDEV_TYPE_POINTER);
    lv_indev_set_display(input,display);
    lv_indev_set_read_cb(input,touch);
    return lv_display_get_screen_active(display);
}
} // namespace

extern "C" lv_obj_t* vfs_board_open_display() {
    contacts.store(0,std::memory_order_relaxed);
    auto* root=openPanel();
    if (!root) {
        ESP_LOGE(Tag,"display or touch unavailable");
        vfs_board_close_display();
    }
    return root;
}

bool es3_touch_ready() { return touchReady.load(); }
bool es3_display_ready() { return ready.load(); }

uint32_t es3_touch_count() { return contacts.load(std::memory_order_relaxed); }

extern "C" void vfs_board_close_display() {
    ready=false;
    touchReady=false;
    if (panel.lightPin) gpio_set_level(Light,0);
    if (panel.lvgl) lv_deinit();
    if (panel.lcd) {
        esp_lcd_panel_disp_on_off(panel.lcd,false);
        esp_lcd_panel_del(panel.lcd);
    }
    if (panel.io) esp_lcd_panel_io_del(panel.io);
    if (panel.spi) spi_bus_free(SPI2_HOST);
    heap_caps_free(panel.pixels);
    if (panel.touch) i2c_master_bus_rm_device(panel.touch);
    if (panel.touchPins) {
        gpio_set_direction(TouchReset,GPIO_MODE_INPUT);
        gpio_set_direction(TouchInt,GPIO_MODE_INPUT);
    }
    panel={};
}
