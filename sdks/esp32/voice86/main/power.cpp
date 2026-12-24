#include "power.hpp"
#include "control.hpp"
#include "driver/i2c_master.h"
#include "driver/rtc_io.h"
#include "esp_adc/adc_cali_scheme.h"
#include "esp_sleep.h"
#include "esp_attr.h"
#include "esp_system.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include <algorithm>

namespace voice86 {
namespace {
RTC_DATA_ATTR int sensorStandby=-1;
constexpr gpio_num_t quiet[]={boost,usbHigh,bclk,ws,speaker};

bool low(gpio_num_t pin) {
    return gpio_set_level(pin,0)==ESP_OK &&
           gpio_set_direction(pin,GPIO_MODE_INPUT_OUTPUT)==ESP_OK && !gpio_get_level(pin);
}

bool stopAccelerometer() {
    i2c_master_bus_config_t cfg{};
    cfg.i2c_port=I2C_NUM_0;
    cfg.sda_io_num=GPIO_NUM_5;
    cfg.scl_io_num=GPIO_NUM_6;
    cfg.clk_source=I2C_CLK_SRC_DEFAULT;
    cfg.glitch_ignore_cnt=7;
    i2c_master_bus_handle_t master=nullptr;
    if (i2c_new_master_bus(&cfg,&master)!=ESP_OK) return false;
    i2c_device_config_t chip{};
    chip.dev_addr_length=I2C_ADDR_BIT_LEN_7;
    chip.device_address=0x19;
    chip.scl_speed_hz=100000;
    i2c_master_dev_handle_t sensor=nullptr;
    bool ok=i2c_master_bus_add_device(master,&chip,&sensor)==ESP_OK;
    if (ok) {
        for (uint8_t reg:{0x20,0x22,0x23,0x24}) {
            const uint8_t pair[]={reg,0};
            ok &= i2c_master_transmit(sensor,pair,2,25)==ESP_OK;
        }
        uint8_t ctrl=0x20, val=0xff;
        ok &= i2c_master_transmit_receive(sensor,&ctrl,1,&val,1,25)==ESP_OK && val==0;
        i2c_master_bus_rm_device(sensor);
    }
    i2c_del_master_bus(master);
    gpio_set_direction(GPIO_NUM_5,GPIO_MODE_INPUT);
    gpio_set_direction(GPIO_NUM_6,GPIO_MODE_INPUT);
    return ok;
}
} // namespace

bool Power::begin() {
    for (auto pin:quiet) {
        rtc_gpio_hold_dis(pin);
        rtc_gpio_deinit(pin);
        if (!low(pin)) return false;
    }
    rtc_gpio_hold_dis(runPin);
    rtc_gpio_deinit(runPin);
    gpio_config_t input{};
    input.pin_bit_mask=(1ULL<<keyPin)|(1ULL<<runPin);
    input.mode=GPIO_MODE_INPUT;
    if (gpio_config(&input)!=ESP_OK) return false;
    adc_oneshot_unit_init_cfg_t cfg{};
    cfg.unit_id=ADC_UNIT_1;
    adc_oneshot_chan_cfg_t channel{};
    channel.bitwidth=ADC_BITWIDTH_DEFAULT;
    channel.atten=ADC_ATTEN_DB_12;
    adc_cali_curve_fitting_config_t calibration{};
    calibration.unit_id=ADC_UNIT_1;
    calibration.chan=ADC_CHANNEL_9; // GPIO10
    calibration.atten=channel.atten;
    calibration.bitwidth=channel.bitwidth;
    if (adc_oneshot_new_unit(&cfg,&adc_)!=ESP_OK ||
        adc_oneshot_config_channel(adc_,ADC_CHANNEL_9,&channel)!=ESP_OK ||
        adc_cali_create_scheme_curve_fitting(&calibration,&cal_)!=ESP_OK) return false;
    return xTaskCreate(monitor,"bat",4096,this,12,nullptr)==pdPASS;
}

int Power::readCell() {
    int sum=0;
    for (int n=0;n<8;n++) {
        int raw, mv;
        if (adc_oneshot_read(adc_,ADC_CHANNEL_9,&raw)!=ESP_OK ||
            adc_cali_raw_to_voltage(cal_,raw,&mv)!=ESP_OK) return 0;
        sum+=mv;
    }
    const int mv=cellMv((sum+4)/8);
    voltage_=mv;
    return mv;
}

bool Power::qualify() {
    int lo=10000, hi=0;
    for (int i=0;i<12;i++) {
        const int v=readCell();
        lo=std::min(lo,v);
        hi=std::max(hi,v);
        if (sleepRequested()) return false;
        vTaskDelay(pdMS_TO_TICKS(10));
    }
    return safeStart(lo,hi);
}

bool Power::arm() {
    if (enabled()) return !sleepRequested();
    if (!low(boost) || !low(usbHigh) || sleepRequested() || !qualify()) return false;
    for (int i=0;i<20;i++) {
        if (sleepRequested()) return false;
        vTaskDelay(pdMS_TO_TICKS(10));
    }
    if (gpio_get_level(usbHigh) || gpio_get_level(boost) || !qualify()) return false;
    vTaskDelay(pdMS_TO_TICKS(25));
    if (sleepRequested() || !canRun(readCell()) || gpio_get_level(usbHigh)) return false;
    if (gpio_set_level(boost,1)!=ESP_OK) return false;
    vTaskDelay(pdMS_TO_TICKS(10));
    for (int i=0;i<12;i++) {
        if (sleepRequested() || !gpio_get_level(boost) || !canRun(readCell())) {
            off();
            return false;
        }
        vTaskDelay(pdMS_TO_TICKS(5));
    }
    enabled_=true;
    return true;
}

void Power::monitor(void* arg) {
    auto& p=*static_cast<Power*>(arg);
    for (;;) {
        // A long TLS operation must not suspend the running voltage guard.
        if (p.enabled() && (sleepRequested() || gpio_get_level(usbHigh) ||
                            !gpio_get_level(boost) || !canRun(p.readCell()))) p.off();
        vTaskDelay(pdMS_TO_TICKS(5));
    }
}

void Power::off() {
    gpio_set_level(boost,0);
    gpio_set_level(usbHigh,0);
    enabled_=false;
}

int Power::standby() const { return sensorStandby; }

void Power::sleep() {
    off();
    vTaskDelay(pdMS_TO_TICKS(30));
    if (!sleepRequested()) return;
    for (auto pin:quiet) low(pin);
    // Retain v8 fail-safe sleep even with an unresponsive sensor. Record it in RTC RAM.
    sensorStandby=stopAccelerometer();
    if (!sensorStandby) {
        vTaskDelay(pdMS_TO_TICKS(5));
        sensorStandby=stopAccelerometer();
    }
    esp_sleep_disable_wakeup_source(ESP_SLEEP_WAKEUP_ALL);
    if (esp_sleep_enable_ext1_wakeup_io(1ULL<<runPin,ESP_EXT1_WAKEUP_ANY_HIGH)!=ESP_OK ||
        !sleepRequested()) return;
    for (auto pin:quiet) {
        if (gpio_get_level(pin) || rtc_gpio_init(pin)!=ESP_OK ||
            rtc_gpio_set_level(pin,0)!=ESP_OK ||
            rtc_gpio_set_direction(pin,RTC_GPIO_MODE_OUTPUT_ONLY)!=ESP_OK ||
            rtc_gpio_pullup_dis(pin)!=ESP_OK || rtc_gpio_pulldown_dis(pin)!=ESP_OK ||
            rtc_gpio_hold_en(pin)!=ESP_OK) {
            esp_restart(); // reinitialise all pads before accepting SW1
        }
    }
    rtc_gpio_pullup_dis(runPin);
    rtc_gpio_pulldown_dis(runPin);
    esp_deep_sleep_start();
}
} // namespace voice86
