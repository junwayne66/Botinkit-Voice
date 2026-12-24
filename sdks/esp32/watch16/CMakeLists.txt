cmake_minimum_required(VERSION 3.22)
if(VFS_BOARD STREQUAL "es3c28p-16-dual-ota")
    set(SDKCONFIG_DEFAULTS "sdkconfig.defaults;es3c28p/sdkconfig.defaults")
    set(PROJECT_VER "es3c28p-16-${VFS_WATCH_SLOT}-r8")
elseif(VFS_BOARD STREQUAL "ws206-v1-16-dual-ota")
    set(PROJECT_VER "ws206-16-${VFS_WATCH_SLOT}-r1")
else()
    message(FATAL_ERROR "Build only via watch16/build.sh, candidate is not a verified board.")
endif()
if(NOT VFS_WATCH_SLOT MATCHES "^ota_[01]$")
    message(FATAL_ERROR "Select ota_0 or ota_1 for offline evaluation.")
endif()
set(COMPONENTS main)
set(EXTRA_COMPONENT_DIRS "${CMAKE_CURRENT_SOURCE_DIR}/../components"
                         "${CMAKE_CURRENT_SOURCE_DIR}/../portable/cjson")
foreach(dep IN ITEMS ESP_CJSON_COMPONENT ESP_WS_COMPONENT ESP_CODEC_COMPONENT ESP_LVGL_COMPONENT)
    list(APPEND EXTRA_COMPONENT_DIRS "$ENV{${dep}}")
endforeach()
foreach(dep IN ITEMS espressif__esp-sr espressif__esp-dsp espressif__dl_fft)
    list(APPEND EXTRA_COMPONENT_DIRS "$ENV{ESP_SR_COMPONENTS}/${dep}")
    list(APPEND COMPONENTS "${dep}")
endforeach()
include($ENV{IDF_PATH}/tools/cmake/project.cmake)
if(NOT "${IDF_TARGET}" STREQUAL "esp32s3" OR NOT "$ENV{IDF_VERSION}" STREQUAL "6.1.0")
    message(FATAL_ERROR "The candidate targets only ESP32-S3 on ESP-IDF 6.1.0.")
endif()
project(botinkit_voice_watch16)

# IDF 6.1 uses --partition-boot-default (ota_0 here) even for an ota_1 build.
# Fail before IDF's standard installation commands can run in this project.
add_custom_target(watch16_offline_only
    COMMAND ${CMAKE_COMMAND} -E echo "Offline candidate only. IDF installation is disabled."
    COMMAND ${CMAKE_COMMAND} -E false)
foreach(action IN ITEMS flash app-flash encrypted-flash encrypted-app-flash
        bootloader-flash encrypted-bootloader-flash partition-table-flash
        encrypted-partition-table-flash partition_table-flash otadata-flash
        encrypted-otadata-flash erase-otadata erase_otadata erase-flash dfu-flash)
    if(TARGET ${action})
        add_dependencies(${action} watch16_offline_only)
    endif()
endforeach()
