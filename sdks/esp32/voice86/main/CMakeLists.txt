idf_component_register(
    SRCS "application.cpp" "activity.cpp" "model.S" "power.cpp" "audio.cpp" "network.cpp" "setup.cpp" "duplex.cpp"
    INCLUDE_DIRS "."
    PRIV_REQUIRES espressif__esp-sr vfs_voice vfs_afe esp_adc esp_driver_gpio esp_driver_i2c esp_driver_i2s
        esp_driver_usb_serial_jtag esp_psram esp_hw_support spi_flash esp_partition
        app_update esp_timer esp_event esp_netif esp_wifi nvs_flash)
target_compile_options(${COMPONENT_LIB} PRIVATE -fstack-usage)
if("$ENV{VOICE86_PROFILE}" STREQUAL "v8-ota1")
    target_compile_definitions(${COMPONENT_LIB} PRIVATE VOICE86_V8_OTA1=1)
endif()
if(VOICE86_CUES)
    target_add_binary_data(${COMPONENT_LIB} "${CMAKE_BINARY_DIR}/../voicebank.bin" BINARY)
    target_compile_definitions(${COMPONENT_LIB} PRIVATE VOICE86_CUES=1)
endif()
target_compile_definitions(${COMPONENT_LIB} PRIVATE VOICE86_MODEL="${CMAKE_BINARY_DIR}/../models.bin")
set_source_files_properties(model.S PROPERTIES OBJECT_DEPENDS "${CMAKE_BINARY_DIR}/../models.bin")
