#pragma once
#include "ws206_audio.hpp"
namespace voice_board {
// nullptr selects synthetic DSP only. A physical bus requires a fresh touch.
bool es3Check(Bus206* bus,void (*report)(const char*));
}
