#!/bin/sh
# Offline host test for the firmware CallScreen and Session using LVGL 9.5.
set -eu
if [ "${1:-}" = --help ] || [ "${1:-}" = -h ]; then
    printf '%s\n' 'screen.sh                         Test 240x240, 320x320 and 410x502.' \
        'screen.sh board.raw [width [height]]    Test one size and export RGB565 frames.' \
        'Set ESP_LVGL_COMPONENT and ESP_CJSON_COMPONENT to local sources.' \
        'LVGL_BUILD_DIR may point to an existing sanitized host build using tests/lv_conf.h.'
    exit 0
fi
[ "$#" -le 3 ] || exit 2
: "${ESP_LVGL_COMPONENT:?Set ESP_LVGL_COMPONENT to the lvgl__lvgl 9.5 source directory}"
: "${ESP_CJSON_COMPONENT:?Set ESP_CJSON_COMPONENT to the espressif__cjson source directory}"
root=$(CDPATH= cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/vfs-screen.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
export TMPDIR="$work" CLANG_MODULE_CACHE_PATH="$work/clang-cache" UBSAN_OPTIONS=halt_on_error=1
flags="-O1 -g -fsanitize=address,undefined -fno-omit-frame-pointer"
lib="${LVGL_BUILD_DIR:-$work/lvgl}"
if [ -z "${LVGL_BUILD_DIR:-}" ]; then
    cmake -G Ninja -S "$ESP_LVGL_COMPONENT" -B "$lib" -DLV_BUILD_CONF_DIR="$root/tests" \
        -DCONFIG_LV_BUILD_EXAMPLES=OFF -DCONFIG_LV_BUILD_DEMOS=OFF -DCONFIG_LV_USE_THORVG_INTERNAL=OFF \
        -DCMAKE_C_FLAGS="$flags" -DCMAKE_CXX_FLAGS="$flags"
    cmake --build "$lib" --target lvgl --parallel "${JOBS:-6}"
fi
json="$ESP_CJSON_COMPONENT/cJSON"
"${CC:-cc}" $flags -I"$json" -c "$json/cJSON.c" -o "$work/cJSON.o"
"${CXX:-c++}" $flags -std=c++17 -Wall -Wextra -Werror -DLV_KCONFIG_IGNORE -DLV_CONF_INCLUDE_SIMPLE \
    -I"$json" -I"$root/components/vfs_voice/include" -I"$root/example/main" -I"$root/tests" \
    -isystem "$ESP_LVGL_COMPONENT" "$root/tests/screen_test.cpp" "$root/components/vfs_voice/session.cpp" \
    "$root/example/main/call_screen.cpp" "$work/cJSON.o" "$lib/lib/liblvgl.a" -o "$work/screen-test"
if [ "$#" -gt 0 ]; then
    "$work/screen-test" "$@"
else
    "$work/screen-test" "" 240 240
    "$work/screen-test" "" 320 320
    "$work/screen-test" "" 410 502
fi
