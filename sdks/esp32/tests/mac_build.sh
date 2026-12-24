#!/bin/sh
# Build only the off-screen host executable. No firmware, downloads or device I/O.
set -eu
: "${ESP_LVGL_COMPONENT:?set local LVGL 9.5 path}"
: "${ESP_CJSON_COMPONENT:?set local espressif__cjson component path}"
root=$(CDPATH= cd "$(dirname "$0")/.." && pwd)
out=${1:-$root/.build/mac/simulator}
work=$(mktemp -d "${TMPDIR:-/tmp}/voice-mac.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
export TMPDIR="$work" CLANG_MODULE_CACHE_PATH="$work/clang"
lib=${LVGL_BUILD_DIR:-$work/lvgl}
ft=${FREETYPE_PREFIX:-}
if [ -z "$ft" ] && command -v pkg-config >/dev/null; then
    ft=$(pkg-config --variable=prefix freetype2 2>/dev/null || true)
fi
if [ -z "$ft" ] && command -v brew >/dev/null; then
    ft=$(brew --prefix freetype 2>/dev/null || true)
fi
test -f "$ft/include/freetype2/ft2build.h" || { echo "Set FREETYPE_PREFIX to your local FreeType installation" >&2; exit 2; }
# Both LVGL and the host must see the same configuration. The firmware keeps its own font and allocator.
flags="-DLV_USE_FREETYPE=1 -DLV_USE_STDLIB_MALLOC=LV_STDLIB_CLIB -I$ft/include/freetype2"
cmake -G Ninja -S "$ESP_LVGL_COMPONENT" -B "$lib" -DLV_BUILD_CONF_DIR="$root/tests" \
    -DCONFIG_LV_BUILD_EXAMPLES=OFF -DCONFIG_LV_BUILD_DEMOS=OFF -DCONFIG_LV_USE_THORVG_INTERNAL=OFF \
    -DCMAKE_BUILD_TYPE=Release -DCMAKE_C_FLAGS="$flags" -DCMAKE_CXX_FLAGS="$flags"
cmake --build "$lib" --target lvgl --parallel "${JOBS:-6}"
json="$ESP_CJSON_COMPONENT/cJSON"
"${CC:-cc}" -O2 -I"$json" -c "$json/cJSON.c" -o "$work/cJSON.o"
mkdir -p "$(dirname "$out")"
"${CXX:-c++}" $flags -O2 -std=c++17 -Wall -Wextra -Werror -DLV_KCONFIG_IGNORE -DLV_CONF_INCLUDE_SIMPLE \
    -I"$json" -I"$root/components/vfs_voice/include" -I"$root/example/main" -I"$root/tests" \
    -isystem "$ESP_LVGL_COMPONENT" "$root/tests/mac_sim.cpp" "$root/components/vfs_voice/session.cpp" \
    "$root/example/main/call_screen.cpp" "$work/cJSON.o" "$lib/lib/liblvgl.a" -L"$ft/lib" -lfreetype -o "$out"
