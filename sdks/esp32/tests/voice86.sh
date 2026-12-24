#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
json="$ESP_CJSON_COMPONENT/cJSON"
cc -Wno-deprecated-declarations -O1 -g -fsanitize=address,undefined -I"$json" -c "$json/cJSON.c" -o "$tmp/json.o"
c++ -I"$json" -std=c++17 -Wall -Wextra -Werror -pedantic -O1 -g -fsanitize=address,undefined -fno-sanitize-recover=all \
  -Ivoice86/main -Icomponents/vfs_voice/include -Icomponents/vfs_afe/include \
  tests/voice86.cpp voice86/main/duplex.cpp components/vfs_voice/session.cpp "$tmp/json.o" -o "$tmp/voice86"
"$tmp/voice86"
sed -n '/^static const char\* hello =/p' tests/session_test.cpp > "$tmp/hello.inc"
c++ -std=c++17 -pthread -Wall -Wextra -Werror -O1 -g -fsanitize=address,undefined -fno-sanitize-recover=all \
  -I"$tmp" -I"$json" -Icomponents/vfs_voice -Icomponents/vfs_voice/include \
  -DVFS_ASYNC_TX=1 tests/voice86_tx.cpp components/vfs_voice/session.cpp "$tmp/json.o" -o "$tmp/tx"
"$tmp/tx"
echo 'Voice86 single writer: congestion/gap, failed write, mute, join and reuse passed'
c++ -std=c++17 -Wall -Wextra -Werror -O1 -g -fsanitize=address,undefined -fno-sanitize-recover=all \
  -Ivoice86/main tests/voice86_setup.cpp voice86/main/setup.cpp -o "$tmp/setup"
"$tmp/setup"
# Only IDF's external API surface is stubbed for the Network host replay.
for h in esp_wifi esp_event esp_netif nvs_flash nvs; do : > "$tmp/$h.h"; done
c++ -std=c++17 -Wall -Wextra -Werror -O1 -g -fsanitize=address,undefined -fno-sanitize-recover=all \
  -I"$tmp" -Ivoice86/main tests/voice86_network.cpp voice86/main/setup.cpp -o "$tmp/network"
"$tmp/network"
python3 -B tests/voice86_host.py
# Digital path only. Use the same converter as the board and a generated signal.
c++ -std=c++17 -Wall -Wextra -Werror -O1 -g -fsanitize=address,undefined -fno-sanitize-recover=all \
  -Ivoice86/main -Icomponents/vfs_voice/include -Icomponents/vfs_afe/include \
  tests/voice86_pcm.cpp voice86/main/duplex.cpp components/vfs_voice/session.cpp -I"$json" "$tmp/json.o" -o "$tmp/voice86_pcm"
python3 -B - "$tmp/voice86_pcm" <<'PY'
from array import array
from math import pi, sin
import subprocess
import sys
x = array("h", (round(10000*sin(2*pi*i/24)) for i in range(4800)))
y = array("h", subprocess.check_output([sys.argv[1]], input=x.tobytes()))
assert len(y) == 3200
assert next(i for i,s in enumerate(y) if abs(s)>5000) < 16
assert all(max(y[start:start+320]) > 9500 for start in range(0,len(y),320))
print("Generated 1 kHz PCM: all ten 20 ms frames including onset reach the pre-AEC boundary")
PY
if [ -n "${VOICE86_HOST_OUT:-}" ]; then
  mkdir "$VOICE86_HOST_OUT"
  cp "$tmp/voice86_pcm" "$VOICE86_HOST_OUT/"
  c++ -std=c++17 -Wall -Wextra -Werror -O1 -g -fsanitize=address,undefined -fno-sanitize-recover=all \
    -Icomponents/vfs_voice/include -I"$json" tests/host_session.cpp components/vfs_voice/session.cpp "$tmp/json.o" -o "$VOICE86_HOST_OUT/host_session"
fi
