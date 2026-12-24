# Only discovered in the portable SDK when explicitly selected with its ESP-SR dependencies.
idf_component_register(SRCS "afe_audio.cpp" "esp_sr.cpp" INCLUDE_DIRS "include"
    REQUIRES vfs_voice PRIV_REQUIRES espressif__esp-sr)
target_compile_features(${COMPONENT_LIB} PUBLIC cxx_std_17)
