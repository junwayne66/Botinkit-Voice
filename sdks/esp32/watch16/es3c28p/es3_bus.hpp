#pragma once
#include "driver/i2c_master.h"

namespace voice_board {
bool es3Mount();
bool es3CodecSeen();
i2c_master_bus_handle_t es3ControlBus();
}
