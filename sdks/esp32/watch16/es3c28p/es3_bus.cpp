#include "es3_bus.hpp"
#include "driver/gpio.h"

namespace voice_board {
namespace {
i2c_master_bus_handle_t control=nullptr;
bool codecSeen=false;
}

bool es3Mount() {
    // Latch high before output enable. The amplifier is active low.
    if (gpio_set_level(GPIO_NUM_1,1)!=ESP_OK ||
        gpio_set_direction(GPIO_NUM_1,GPIO_MODE_OUTPUT)!=ESP_OK) return false;
    i2c_master_bus_config_t cfg{};
    cfg.i2c_port=I2C_NUM_0;
    cfg.sda_io_num=GPIO_NUM_16;
    cfg.scl_io_num=GPIO_NUM_15;
    cfg.clk_source=I2C_CLK_SRC_DEFAULT;
    cfg.glitch_ignore_cnt=7;
    cfg.flags.enable_internal_pullup=true;
    if (i2c_new_master_bus(&cfg,&control)!=ESP_OK) return false;
    codecSeen=i2c_master_probe(control,0x18,100)==ESP_OK;
    return codecSeen;
}

bool es3CodecSeen() { return codecSeen; }

i2c_master_bus_handle_t es3ControlBus() { return control; }
} // namespace voice_board
