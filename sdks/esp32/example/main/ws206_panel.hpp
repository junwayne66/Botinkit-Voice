#pragma once
#include "lvgl.h"

// Both hooks belong to the single LVGL task, after the board power/bus owner starts.
extern "C" lv_obj_t* vfs_board_open_display();
bool ws206_display_ready();
extern "C" void vfs_board_close_display();
