#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
build=$(mktemp -d "$PWD/.inbox-test.XXXXXX")
trap 'rm -rf "$build"' 0
trap 'exit 1' HUP INT TERM

TMPDIR="$build" "${CXX:-c++}" -std=c++17 -O1 -g -Wall -Wextra -Werror \
    -fsanitize=address,undefined -fno-omit-frame-pointer \
    -Icomponents/vfs_voice tests/inbox_test.cpp -o "$build/inbox-test"
"$build/inbox-test"
