#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
: "$ESP_CJSON_COMPONENT"
mkdir -p .build
export TMPDIR="$PWD/.build"
json="$ESP_CJSON_COMPONENT/cJSON"
flags="-O1 -g -fsanitize=address,undefined -fno-omit-frame-pointer"
cc $flags -I"$json" -c "$json/cJSON.c" -o .build/cJSON.o
c++ $flags -std=c++17 -Wall -Wextra -Werror -I"$json" -Icomponents/vfs_voice/include \
   components/vfs_voice/session.cpp tests/session_test.cpp .build/cJSON.o -o .build/session-test
.build/session-test ../protocol
