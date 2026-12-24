#!/bin/sh
# Component targets only. No app_main, flash, board or model partition.
set -eu
cd "$(dirname "$0")"
: "${IDF_PATH:?Activate ESP-IDF first}"
test -f components/vfs_voice/session.cpp || { echo "Run inside the packaged sdk directory" >&2; exit 2; }
set -- __idf_vfs_voice
case "${VFS_AFE:-0}" in
    0) build=.build; afe=OFF ;;
    1) build=.build-afe; afe=ON
       : "${ESP_SR_COMPONENTS:?Set the local ESP-SR component directory}"
       "${PYTHON:-python3}" -B ../verify.py --afe-inputs "$ESP_SR_COMPONENTS"
       set -- "$@" __idf_vfs_afe ;;
    *) echo "VFS_AFE must be 0 or 1" >&2; exit 2 ;;
esac
mkdir -p "$build/tmp"
export TMPDIR="$PWD/$build/tmp" PYTHONDONTWRITEBYTECODE=1 GIT_OPTIONAL_LOCKS=0
export IDF_COMPONENT_MANAGER=0 IDF_SKIP_CHECK_SUBMODULES=1 CCACHE_DISABLE=1
cmake -S . -B "$build" -G Ninja -DIDF_TARGET=esp32s3 -DPYTHON="${PYTHON:-python3}" \
    -DSDKCONFIG="$PWD/$build/sdkconfig" -DPYTHON_DEPS_CHECKED=1 -DCCACHE_ENABLE=0 -DVFS_AFE="$afe"
cmake --build "$build" --target "$@" --parallel "${JOBS:-6}"
