#pragma once
#include <stdint.h>
#include "lvgl.h"

extern "C" lv_obj_t* vfs_board_open_display();
bool es3_display_ready();
bool es3_touch_ready();
extern "C" void vfs_board_close_display();

// Valid single-contact down edges since the most recent open, without coordinates.
uint32_t es3_touch_count();
