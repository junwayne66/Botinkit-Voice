cmake_minimum_required(VERSION 3.22)
# IDF also resolves component dependencies in a separate CMake script.
set(ENV{VFS_DIGITAL_I2S_ONLY} "1")
set(PROJECT_VER "voice86-b57p-n8r8-v1-r34")
if("$ENV{VOICE86_PROFILE}" STREQUAL "v8-ota1")
    set(PROJECT_VER "voice86-b57p-v8-ota1-r34")
endif()
set(COMPONENTS main)
set(EXTRA_COMPONENT_DIRS "${CMAKE_CURRENT_SOURCE_DIR}/../components"
                         "${CMAKE_CURRENT_SOURCE_DIR}/../portable/cjson")
foreach(dep IN ITEMS ESP_CJSON_COMPONENT ESP_WS_COMPONENT)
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
project(botinkit_voice86)

# The two OTA slots are a layout contract, not an installation choice.
add_custom_target(voice86_offline_only
    COMMAND ${CMAKE_COMMAND} -E echo "Offline candidate only. IDF installation is disabled."
    COMMAND ${CMAKE_COMMAND} -E false)
foreach(action IN ITEMS flash app-flash encrypted-flash encrypted-app-flash
        bootloader-flash encrypted-bootloader-flash partition-table-flash
        encrypted-partition-table-flash partition_table-flash otadata-flash
        encrypted-otadata-flash erase-otadata erase_otadata erase-flash dfu-flash)
    if(TARGET ${action})
        add_dependencies(${action} voice86_offline_only)
    endif()
endforeach()
