#!/bin/zsh
set -eu
umask 077
app="${VOICE_APP_DEST:-$HOME/Applications/Botinkit-Voice.app}"
/usr/bin/codesign --verify --strict --deep "$app"
docker --context desktop-linux exec botinkit-voice-vfs-mac /vfs ready | /usr/bin/python3 -Bc '
import json,sys
if json.load(sys.stdin).get("calls") != 0:
    sys.exit("通话进行中，请稍后运行。")'
if [[ ! -r "$app/Contents/Resources/workspace/runtime.json" ]]; then
  echo "请按 docs/deploy/go.md 安装本机工具并重建客户端。" >&2
  exit 1
fi
node=$(/usr/bin/plutil -extract node raw -o - "$app/Contents/Resources/workspace/runtime.json")
exec "$node" "${0:A:h}/../../sdks/go/deploy/macos/test-call.mjs" "$app" "$@"
