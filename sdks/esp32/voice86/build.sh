#!/bin/sh
# Isolated application build. No port discovery, bootloader or flash step.
set -eu
umask 077
cd "$(dirname "$0")"
: "${IDF_PATH:?}" "${ESP_WS_COMPONENT:?}" "${ESP_CJSON_COMPONENT:?}"
: "${ESP_SR_COMPONENTS:?}" "${VOICE86_OUT:?Use a new output directory}"
python=${PYTHON:-python3}
export PYTHONDONTWRITEBYTECODE=1 IDF_COMPONENT_MANAGER=0 GIT_OPTIONAL_LOCKS=0
export IDF_SKIP_CHECK_SUBMODULES=1 CCACHE_DISABLE=1
"$python" -B ../portable/verify.py --afe-inputs "$ESP_SR_COMPONENTS"
"$python" -B bundle.py --check-inputs
out=$("$python" -c 'import os,pathlib; print(pathlib.Path(os.environ["VOICE86_OUT"]).resolve())')
mkdir "$out"
mkdir "$out/tmp"
"$python" -B bundle.py --pack-models "$out/models.bin"
export TMPDIR="$out/tmp"
dir="$out/idf"
cmake -S . -B "$dir" -G Ninja -DIDF_TARGET=esp32s3 \
    -DVOICE86_CUES="${VOICE86_CUES:-}" -DPYTHON="$python" -DSDKCONFIG="$dir/sdkconfig" -DPYTHON_DEPS_CHECKED=1 -DCCACHE_ENABLE=0
cmake --build "$dir" --target partition-table app --parallel "${JOBS:-6}"
"$python" -B bundle.py "$out"
(cd "$out/voice86-b57p" && shasum -a 256 -c SHA256SUMS)
