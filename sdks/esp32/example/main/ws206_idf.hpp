#pragma once
#include "ws206_audio.hpp"
#include "driver/i2s_std.h"

namespace voice_board {

// Board owner supplies a persistent binding only after matching the V1.0 PCB,
// power rails, clock and codec wiring. Discovery must not open a microphone.
struct Mount206 {
    bool (*callKeyPressed)();
    // Configure ES8311 + ES7210 on the existing board control bus. Neither
    // allocate a second I2S pair nor run another reader or writer.
    bool (*startCodecs)(i2s_chan_handle_t tx, i2s_chan_handle_t rx);
    // Release power/codec state even after partial setup, leaving I2S to us.
    void (*stopCodecs)();
};

Bus206* idfBus206();
} // namespace voice_board

extern "C" const voice_board::Mount206* vfs_verified_ws206_v1();
