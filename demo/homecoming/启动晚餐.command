#!/bin/zsh
set -eu
app="${VOICE_APP_DEST:-$HOME/Applications/Botinkit-Voice.app}"
if [[ ! -d "$app" ]]; then
  echo '请先按 docs/deploy/go.md 安装 Mac 客户端和 VFS。' >&2
  exit 1
fi
exec /usr/bin/open "$app"
