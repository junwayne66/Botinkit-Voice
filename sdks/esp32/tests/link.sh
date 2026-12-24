#!/bin/sh
# Exercise the shipped C++ archive(s) from a separate IDF project. ELF only.
set -eu
cd "$(dirname "$0")/../../.."
: "${IDF_PATH:?Activate ESP-IDF first}"
py=${PYTHON:-python3}
sdk=${VOICE_SDK:-$PWD/dist/esp32}
"$py" -B "$sdk/verify.py"
modes=OFF
if test -f "$sdk/libvfs_afe.a"; then
    "$py" -B "$sdk/verify.py" --afe-inputs "${ESP_SR_COMPONENTS:?Supply the local ESP-SR components}"
    modes="OFF ON"
fi
out=$(mktemp -d "${TMPDIR:-/tmp}/vfs-link.XXXXXXXX")
trap 'rm -rf "$out"' EXIT
export IDF_COMPONENT_MANAGER=0 CCACHE_DISABLE=1 PYTHONDONTWRITEBYTECODE=1 GIT_OPTIONAL_LOCKS=0
for mode in $modes; do
    dir=$out/$mode
    cmake -S sdks/esp32/tests/link -B "$dir" -G Ninja -DIDF_TARGET=esp32s3 \
        -DVOICE_SDK="$sdk" -DPYTHON="$py" -DSDKCONFIG="$dir/sdkconfig" \
        -DVFS_AFE="$mode" -DCCACHE_ENABLE=0 -DPYTHON_DEPS_CHECKED=1
    cmake --build "$dir" --target voice_link.elf --parallel "${JOBS:-6}"
    xtensa-esp-elf-nm -CS "$dir/voice_link.elf" > "$dir/symbols"
    "$py" -m esp_idf_size --format json2 "$dir/voice_link.map" > "$dir/size.json"
    "$py" -B - "$mode" "$dir" <<'PY'
from pathlib import Path
import json, sys
mode, root = sys.argv[1], Path(sys.argv[2])
symbols = (root / 'symbols').read_text()
for name in ('vfs::Device::begin(', 'esp_websocket_client_start', 'cJSON_ParseWithOpts'):
    if name not in symbols:
        sys.exit('Missing SDK symbol: ' + name)
for name in ('afe_aec_process', 'ns_process', 'WebRtcNs_Process', 'vfs::afe::Audio::process()'):
    if (name in symbols) != (mode == 'ON'):
        sys.exit('Unexpected AFE linkage: ' + name)
for name in ('wakenet', 'multinet', 'esp_wn_handle', 'esp_srmodel_init', 'vfs::Es8311', 'ws206'):
    if name.lower() in symbols.lower():
        sys.exit('Unexpected SDK dependency: ' + name)
flags = (root / 'sdkconfig').read_text().splitlines()
if not {'CONFIG_ESPTOOLPY_FLASHSIZE="16MB"', 'CONFIG_SPIRAM_MODE_OCT=y',
        'CONFIG_PARTITION_TABLE_SINGLE_APP=y'} <= set(flags) or (root / 'srmodels/srmodels.bin').exists():
    sys.exit('Unexpected memory profile or model image')
size = json.loads((root / 'size.json').read_text())
diram = next(row['used'] for row in size['layout'] if row['name'] == 'DIRAM')
print(f"PASS ESP32-S3 ELF AFE={mode} image_estimate={size['total_size']} DIRAM={diram} bytes")
PY
done
