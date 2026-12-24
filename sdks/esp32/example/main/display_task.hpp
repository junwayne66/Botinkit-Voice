#pragma once
#include "vfs_device.hpp"

namespace voice_ui {

// Only the Device.poll() owner calls this interface. A screen-only host must
// abort on start failure and use idle() after the previous Device is released.
vfs::Captions* start();
bool available();
bool idle();
bool accepted();
void connecting();
bool cancelled();
bool update(vfs::Device& device,uint32_t ms);
void close();

} // namespace voice_ui
