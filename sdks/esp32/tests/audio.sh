#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
: "${ESP_CJSON_COMPONENT:?Set ESP_CJSON_COMPONENT to the espressif__cjson source directory}"
build=$(mktemp -d "$PWD/tests/.audio.XXXXXX")
trap 'rm -rf "$build"' EXIT
trap 'exit 1' HUP INT TERM
export TMPDIR="$build"
json="$ESP_CJSON_COMPONENT/cJSON"
flags="-O1 -g -fsanitize=address,undefined -fno-omit-frame-pointer"
cc $flags -I"$json" -c "$json/cJSON.c" -o "$build/cJSON.o"
c++ $flags -std=c++17 -Wall -Wextra -Werror -I"$json" \
    -Icomponents/vfs_voice -Icomponents/vfs_voice/include \
    components/vfs_voice/session.cpp -Iexample/main example/main/ws206_audio.cpp tests/audio_test.cpp "$build/cJSON.o" -o "$build/audio-test"
"$build/audio-test"
