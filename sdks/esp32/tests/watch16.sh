#!/bin/sh
# Only synthetic bytes, no physical serial or audio devices.
set -eu
cd "$(dirname "$0")/.."
build=$(mktemp -d "${TMPDIR:-/tmp}/watch16.XXXXXXXX")
trap 'rm -rf "$build"' EXIT
trap 'exit 1' HUP INT TERM
export TMPDIR="$build" UBSAN_OPTIONS=halt_on_error=1
json="${ESP_CJSON_COMPONENT:?Set the cJSON component}/cJSON"
flags="-O1 -g -fsanitize=address,undefined -fno-omit-frame-pointer"
cc $flags -I"$json" -c "$json/cJSON.c" -o "$build/cJSON.o"
set -- $flags -std=c++17 -Wall -Wextra -Werror -Iwatch16/main -Iexample/main \
    -Icomponents/vfs_afe/include -Icomponents/vfs_voice/include
for index in 0 1; do
    c++ "$@" -DWATCH_OTA_INDEX="$index" tests/watch16_provision.cpp watch16/main/provision.cpp -o "$build/decoder"
    python3 -B tests/watch16_setup.py "$build/decoder" "ota_$index"
    c++ "$@" -DVFS_ES3C28P=1 -DWATCH_OTA_INDEX="$index" tests/watch16_provision.cpp watch16/main/provision.cpp -o "$build/decoder"
    python3 -B tests/watch16_setup.py "$build/decoder" "ota_$index" es3c28p-16
done
c++ "$@" -Iwatch16/es3c28p tests/es3_route.cpp -o "$build/route"
"$build/route"
c++ "$@" tests/watch16_bench.cpp -o "$build/bench"
"$build/bench"
c++ "$@" -I"$json" tests/ws206_mr_test.cpp example/main/ws206_mr.cpp \
    components/vfs_afe/afe_audio.cpp components/vfs_voice/session.cpp "$build/cJSON.o" -o "$build/mr"
"$build/mr"
