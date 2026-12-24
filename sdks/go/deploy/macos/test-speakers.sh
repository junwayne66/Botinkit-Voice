#!/bin/sh
# Synthetic speech only. No microphone, keychain, application store or VFS.
set -eu
umask 077
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../../.." && pwd)
command -v ffmpeg >/dev/null || { echo "ffmpeg required for test fixtures" >&2; exit 1; }
work=$(mktemp -d -t botinkit-speakers)
trap 'rm -rf "$work"' EXIT
assets="$work/assets"
cd "$work"
. "$here/speaker-build.sh"
swiftc -parse-as-library -swift-version 6 -target arm64-apple-macos13.0 -O \
  -import-objc-header "$here/SpeakerEngine.h" "$here/Speakers.swift" \
  "$here/VoiceEnrollment.swift" "$here/SpeakerTests.swift" SpeakerEngine.o \
  "$lib"/lib/*.a -lc++ -framework Accelerate -framework CoreML -framework Foundation \
  -framework AudioToolbox -framework CoreAudio -o check-speakers
i=0
for voice in Tingting 'Eddy (Chinese (China mainland))' Meijia 'Grandma (Chinese (China mainland))'; do
    while read -r key phrase; do
        /usr/bin/say -v "$voice" -r 190 -o "$i-$key.aiff" "$phrase" </dev/null
        ffmpeg -loglevel error -nostdin -i "$i-$key.aiff" -f s16le -ar 16000 -ac 1 "$i-$key.raw"
    done <<'UTTERANCES'
enroll 窗外的阳光照在书桌上，我喜欢在周末爬山，去看看外面的风景。今天屋子里很安静，我在这里准备下一次旅行。
red 我建议周日上午九点去森林公园散步。
blue 我更想去海边，还可以带个风筝。
invite 助手，请结合大家的意见，告诉我们几点出发，去哪里合适？
idle 我得回去看看天气预报。
normal 接下来咱们一起讨论吧，先说说路线。
self 请给我讲一个关于小刺猬的故事。
natural 小婷，今天晚上吃什么好？要是周末天气不错，我们去哪儿走走？
daily 出门要不要带把伞？
UTTERANCES
    i=$((i+1))
done
./check-speakers "$work" "$speaker_assets"
