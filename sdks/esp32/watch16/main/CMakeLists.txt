get_filename_component(ui "${CMAKE_CURRENT_LIST_DIR}/../../example/main" ABSOLUTE)
if(VFS_BOARD STREQUAL "es3c28p-16-dual-ota")
    get_filename_component(board "${CMAKE_CURRENT_LIST_DIR}/../es3c28p" ABSOLUTE)
    set(lcd "$ENV{ESP_ILI9341_COMPONENT}")
    set(hw_src "${board}/es3_store.cpp" "${board}/es3_bus.cpp" "${board}/es3_panel.cpp" "${board}/es3_audio.cpp" "${board}/es3_check.cpp"
               "${lcd}/esp_lcd_ili9341.c")
    set(hw_include "${board}" "${lcd}/include")
    # The registry CMake macro normally sets these from idf_component.yml.
    set(hw_defs VFS_ES3C28P=1 VFS_WS206_V1=0 ESP_LCD_ILI9341_VER_MAJOR=2
                ESP_LCD_ILI9341_VER_MINOR=1 ESP_LCD_ILI9341_VER_PATCH=0)
else()
    set(hw_src "${ui}/ws206_mount.cpp" "${ui}/ws206_idf.cpp" "${ui}/ws206_panel.cpp")
    set(hw_defs VFS_WS206_V1=1)
endif()
idf_component_register(
    SRCS "watch.cpp" "provision.cpp" ${hw_src}
        "${ui}/ws206_mr.cpp" "${ui}/call_screen.cpp" "${ui}/display_task.cpp"
    LDFRAGMENTS "watch.lf"
    INCLUDE_DIRS "." "${ui}" ${hw_include}
    PRIV_REQUIRES vfs_voice vfs_afe lvgl__lvgl espressif__esp_codec_dev
        esp_driver_gpio esp_driver_i2c esp_driver_i2s esp_driver_spi esp_driver_usb_serial_jtag
        esp_lcd esp_psram esp_hw_support spi_flash esp_partition app_update esp_timer
        esp_event esp_netif esp_wifi nvs_flash)
string(SUBSTRING "${VFS_WATCH_SLOT}" 4 1 slot_index)
target_compile_definitions(${COMPONENT_LIB} PRIVATE ${hw_defs} VFS_WATCH16=1 WATCH_OTA_INDEX=${slot_index})
target_compile_options(${COMPONENT_LIB} PRIVATE -fstack-usage
    "-ffile-prefix-map=${ui}=/COMPONENT_WATCH_UI_DIR")
if(VFS_BOARD STREQUAL "es3c28p-16-dual-ota")
    target_compile_options(${COMPONENT_LIB} PRIVATE "-ffile-prefix-map=${lcd}=/COMPONENT_ILI9341_DIR")
endif()
