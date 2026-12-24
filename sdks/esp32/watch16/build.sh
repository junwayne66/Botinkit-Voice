#!/bin/sh
# Build an application in a new, isolated directory. No device selection or flash target.
set -eu
umask 077
cd "$(dirname "$0")"
case "${VFS_BOARD:-}" in
    es3c28p-16-dual-ota)
        : "${ESP_ILI9341_COMPONENT:?}" ;;
    ws206-v1-16-dual-ota) ;;
    *) echo 'Select VFS_BOARD explicitly.' >&2; exit 2 ;;
esac
case "${VFS_WATCH_SLOT:-}" in
    ota_0|ota_1) ;;
    *) echo 'Select VFS_WATCH_SLOT=ota_0 or ota_1 for offline checks.' >&2; exit 2 ;;
esac
: "${IDF_PATH:?}" "${ESP_WS_COMPONENT:?}" "${ESP_CJSON_COMPONENT:?}" "${ESP_CODEC_COMPONENT:?}"
: "${ESP_LVGL_COMPONENT:?}" "${ESP_SR_COMPONENTS:?}" "${VFS_WATCH_OUT:?Use a new isolated output directory}"
python=${PYTHON:-python3}
export PYTHONDONTWRITEBYTECODE=1 IDF_COMPONENT_MANAGER=0 GIT_OPTIONAL_LOCKS=0
export IDF_SKIP_CHECK_SUBMODULES=1 CCACHE_DISABLE=1
"$python" -B ../portable/verify.py --afe-inputs "$ESP_SR_COMPONENTS"
"$python" -B bundle.py --check-inputs
out=$("$python" -c 'import os,pathlib; print(pathlib.Path(os.environ["VFS_WATCH_OUT"]).resolve())')
mkdir "$out"
mkdir "$out/tmp"
export TMPDIR="$out/tmp"
dir="$out/idf"
cmake -S . -B "$dir" -G Ninja -DIDF_TARGET=esp32s3 -DVFS_BOARD="$VFS_BOARD" -DVFS_WATCH_SLOT="$VFS_WATCH_SLOT" \
    -DPYTHON="$python" -DSDKCONFIG="$dir/sdkconfig" -DPYTHON_DEPS_CHECKED=1 -DCCACHE_ENABLE=0
# The measured layout already has its own bootloader and OTA state. IDF's
# generated whole-project programming lists do not describe this deliverable.
cmake --build "$dir" --target partition-table app --parallel "${JOBS:-6}"
"$python" -B bundle.py "$out"
(cd "$out/NOT-FOR-FLASH" && shasum -a 256 -c SHA256SUMS)
