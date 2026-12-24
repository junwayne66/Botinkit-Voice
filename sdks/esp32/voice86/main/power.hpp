#pragma once
#include <atomic>
#include "driver/gpio.h"
#include "esp_adc/adc_oneshot.h"
#include "esp_adc/adc_cali.h"

namespace voice86 {
constexpr auto keyPin=GPIO_NUM_2, runPin=GPIO_NUM_15, boost=GPIO_NUM_4, usbHigh=GPIO_NUM_21;
constexpr auto bclk=GPIO_NUM_8, ws=GPIO_NUM_7, mic=GPIO_NUM_9, speaker=GPIO_NUM_16;
inline bool sleepRequested() { return !gpio_get_level(runPin); }

class Power {
    adc_oneshot_unit_handle_t adc_=nullptr;
    adc_cali_handle_t cal_=nullptr;
    std::atomic<bool> enabled_{false};
    std::atomic<int> voltage_{0};
    int readCell();
    bool qualify();
    static void monitor(void*);
public:
    bool begin();
    bool arm();
    bool enabled() const { return enabled_.load(); }
    void off();
    int measuredMv() const { return enabled() ? voltage_.load() : 0; }
    int standby() const;
    void sleep();
};
} // namespace voice86
