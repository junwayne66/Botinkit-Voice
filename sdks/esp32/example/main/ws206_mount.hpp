#pragma once
#include "driver/i2c_master.h"
#include "ws206_idf.hpp"

namespace voice_board {
// One I2C0 owner for the app lifetime. LVGL borrows the handle for touch.
i2c_master_bus_handle_t controlBus206();
const Mount206* mountWatch16();
Bus206* watch16Bus(const Mount206&);
bool captureAdc206(bool enable);
bool amplifier206(bool enabled);
bool firstFrame206(uint64_t& us);
}
