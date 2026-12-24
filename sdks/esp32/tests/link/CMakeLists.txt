# Link only against the packaged public SDK, never the repository's voice sources.
cmake_minimum_required(VERSION 3.22)
get_filename_component(SDK_ROOT "${CMAKE_CURRENT_SOURCE_DIR}/../../../../dist/esp32" ABSOLUTE)
set(VOICE_SDK "${SDK_ROOT}" CACHE PATH "Packaged ESP32 SDK")
set(EXTRA_COMPONENT_DIRS
    "${VOICE_SDK}/sdk/components/espressif__cjson"
    "${VOICE_SDK}/sdk/components/espressif__esp_websocket_client")
set(COMPONENTS main)
if(VFS_AFE)
    list(APPEND EXTRA_COMPONENT_DIRS "${VOICE_SDK}/sdk/optional_afe/cjson")
    foreach(dep IN ITEMS espressif__esp-sr espressif__esp-dsp espressif__dl_fft)
        list(APPEND EXTRA_COMPONENT_DIRS "$ENV{ESP_SR_COMPONENTS}/${dep}")
        list(APPEND COMPONENTS "${dep}")
    endforeach()
endif()
set(SDKCONFIG_DEFAULTS "${VOICE_SDK}/sdk/sdkconfig.defaults")
include($ENV{IDF_PATH}/tools/cmake/project.cmake)
project(voice_link)
