#!/bin/sh
# Run in an already activated ESP-IDF 6.1 environment. Never fetch packages or flash a target.
set -eu
cd "$(dirname "$0")"
: "$IDF_PATH" "$ESP_WS_COMPONENT" "$ESP_CJSON_COMPONENT" "$ESP_CODEC_COMPONENT"
for dep in "$ESP_WS_COMPONENT" "$ESP_CJSON_COMPONENT" "$ESP_CODEC_COMPONENT"; do
    test -f "$dep/CMakeLists.txt" || { echo "Missing component directory" >&2; exit 2; }
done
board=${VFS_BOARD:-ref18}
case "$board" in
    ref18) output=release ;;
    ws206-lab|ws206-idf) output=.build/$board/artifacts ;;
    *) echo "Unknown board profile" >&2; exit 2 ;;
esac
mode=headless
if [ -n "${ESP_LVGL_COMPONENT:-}" ]; then mode=screen; fi
dir=".build/$board/$mode"
mkdir -p "$dir/tmp" "$output/include"
export PYTHONDONTWRITEBYTECODE=1 GIT_OPTIONAL_LOCKS=0 IDF_COMPONENT_MANAGER=0
export IDF_SKIP_CHECK_SUBMODULES=1 CCACHE_DISABLE=1 TMPDIR="$PWD/$dir/tmp"
cmake -S example -B "$dir/idf" -G Ninja -DIDF_TARGET=esp32s3 -DVFS_BOARD="$board" \
    -DPYTHON="${PYTHON:-python3}" -DSDKCONFIG="$PWD/$dir/firmware.config" \
    -DPYTHON_DEPS_CHECKED=1 -DCCACHE_ENABLE=0
cmake --build "$dir/idf" --parallel "${JOBS:-6}"
xtensa-esp-elf-objcopy --strip-debug "$dir/idf"/esp-idf/vfs_voice/libvfs_voice.a "$output"/libvfs_voice.a
cp components/vfs_voice/include/*.hpp "$output"/include/
cp "$dir/idf"/vfs_call.bin "$dir/idf"/bootloader/bootloader.bin "$dir/idf"/partition_table/partition-table.bin "$output"/
cd "$output"
shasum -a 256 *.a *.bin include/*.hpp >SHA256SUMS
shasum -a 256 -c SHA256SUMS
