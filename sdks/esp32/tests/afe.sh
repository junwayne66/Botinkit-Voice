#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
build=$(mktemp -d "${TMPDIR:-/tmp}/vfs-afe.XXXXXXXX")
trap 'rm -rf "$build"' EXIT
trap 'exit 1' HUP INT TERM
json="${ESP_CJSON_COMPONENT:?Set the cJSON component}/cJSON"
flags="-O1 -g -fsanitize=address,undefined -fno-omit-frame-pointer"
cc $flags -I"$json" -c "$json/cJSON.c" -o "$build/cJSON.o"
c++ $flags -std=c++17 -Wall -Wextra -Werror -I"$json" \
    -Icomponents/vfs_afe/include -Icomponents/vfs_voice/include tests/afe_test.cpp \
    components/vfs_afe/afe_audio.cpp components/vfs_voice/session.cpp "$build/cJSON.o" -o "$build/test"
UBSAN_OPTIONS=halt_on_error=1 "$build/test"
