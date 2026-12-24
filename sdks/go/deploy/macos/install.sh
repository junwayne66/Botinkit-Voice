#!/bin/sh
# Only the VFS runs in Docker. The app owns the Go child and native audio session.
set -eu
umask 077
cd "$(dirname "$0")"
here=$PWD
root=$(cd ../../../.. && pwd -P)
case "${1:-all}" in all|client|vfs) ;; *) echo 'Usage: install.sh [client|vfs|all]' >&2; exit 2;; esac
[ "$(uname -s)" = Darwin ] || { echo 'Requires macOS.' >&2; exit 1; }
export GOCACHE="$root/cache/go-build" GOMODCACHE="$root/cache/go-mod" GOTOOLCHAIN=local GOWORK=off
if ! command -v go >/dev/null; then
    for bin in "${GOPATH:-$HOME/go}"/pkg/mod/golang.org/toolchain@*.darwin-"$(uname -m)"/bin; do
        [ ! -x "$bin/go" ] || PATH="$bin:$PATH"
    done
fi
command -v go >/dev/null || { echo 'Go 1.22+ required' >&2; exit 1; }
work=$(mktemp -d "${TMPDIR:-/tmp}/botinkit-mac.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
if [ "${1:-all}" != client ]; then
    arch=$(docker --context desktop-linux version --format '{{.Server.Arch}}')
    (cd "$root/services/vfs" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -mod=readonly -buildvcs=false -trimpath -o "$work/vfs" ./cmd/vfs)
    python3 -B "$root/services/vfs/deploy/macos.py" "$work/vfs"
fi
[ "${1:-all}" != vfs ] || exit 0

dest="${VOICE_APP_DEST:-$HOME/Applications/Botinkit-Voice.app}"
if [ -e "$dest" ] || [ -L "$dest" ]; then
    echo 'Move the previous Botinkit-Voice.app aside before installing.' >&2
    exit 1
fi
app="$work/Botinkit-Voice.app"
mac="$app/Contents/MacOS"
assets="$app/Contents/Resources"
mkdir -p "$mac" "$assets/web" "$work/Voice.iconset" "$(dirname "$dest")"
(cd "$root/sdks/go" && go build -mod=readonly -buildvcs=false -trimpath -o "$mac/h5-agent" ./cmd/h5-agent)
for file in index.html app.mjs audio-worklet.js board.mjs mac-media.mjs people.mjs media.mjs protocol.mjs readiness.mjs style.css subtitles.mjs tasks.mjs; do
    cp "$root/web/app/$file" "$assets/web/"
done
python3 -B tool-build.py "$assets/workspace"
plutil -lint Info.plist
cp Info.plist "$app/Contents/"
swift icon.swift "$work/Voice.iconset"
iconutil -c icns "$work/Voice.iconset" -o "$assets/Voice.icns"
# Build the WebRTC VAD locally. Do not run upstream build scripts.
ref=532ab666c20d3cfda38bca63abbb0f152706c369
sha=bf639e4a5bc37b1c90e047c42524e80a1d0cecadeb6e0a61a33580fca22a00ab
archive="$root/cache/libfvad/$ref.tgz"
mkdir -p "$root/cache/libfvad" "$assets/libfvad"
if [ ! -f "$archive" ]; then
    curl --fail --proto '=https' --max-time 90 "https://codeload.github.com/dpirch/libfvad/tar.gz/$ref" -o "$work/libfvad.tgz"
    echo "$sha  $work/libfvad.tgz" | shasum -a 256 -c -
    mv "$work/libfvad.tgz" "$archive"
fi
echo "$sha  $archive" | shasum -a 256 -c -
tar -xzf "$archive" -C "$work"
src="$work/libfvad-$ref"
for notice in LICENSE AUTHORS PATENTS; do cp "$src/$notice" "$assets/libfvad/"; done
# A virtual microphone cannot always share a hardware clock with the speakers.
# Build only the AEC, preprocessor and FFT, without running upstream scripts.
dsp=speexdsp-1.2.1
archive="$root/cache/speexdsp/$dsp.tar.gz"
sha=8c777343e4a6399569c72abc38a95b24db56882c83dbdb6c6424a5f4aeb54d3d
if [ ! -f "$archive" ]; then
    mkdir -p "$root/cache/speexdsp"
    curl --fail --proto '=https' --max-time 90 "https://ftp.osuosl.org/pub/xiph/releases/speex/$dsp.tar.gz" -o "$work/dsp.tgz"
    echo "$sha  $work/dsp.tgz" | shasum -a 256 -c -
    mv "$work/dsp.tgz" "$archive"
fi
echo "$sha  $archive" | shasum -a 256 -c -
tar -xzf "$archive" -C "$work" "$dsp/COPYING" "$dsp/include" "$dsp/libspeexdsp"
mkdir -p "$assets/speexdsp"
cp "$work/$dsp/COPYING" "$assets/speexdsp/"
head -n 17 "$work/$dsp/libspeexdsp/smallft.c" > "$assets/speexdsp/smallft-notice"
(
    cd "$work"
    clang -O2 -mmacosx-version-min=13.0 -std=c11 -I "$src/include" -c "$src/src/fvad.c" "$src"/src/signal_processing/*.c "$src"/src/vad/*.c
    libdsp="$work/$dsp/libspeexdsp"
    clang -O2 -mmacosx-version-min=13.0 -std=c11 -I "$dsp/include" -DFLOATING_POINT -DUSE_SMALLFT -DEXPORT= \
        -c "$libdsp/preprocess.c" "$libdsp/mdf.c" "$libdsp/fftwrap.c" "$libdsp/filterbank.c" "$libdsp/smallft.c"
    clang -O2 -mmacosx-version-min=13.0 -fobjc-arc -fblocks -I "$src/include" -I "$dsp/include" "$here/audio_test.m" ./*.o -framework AVFoundation -framework Foundation -framework CoreAudio -framework AudioToolbox -o audio-test
    ./audio-test
    clang -O2 -mmacosx-version-min=13.0 -fobjc-arc -fblocks -I "$src/include" -I "$dsp/include" -c "$here/Audio.m"
    . "$here/speaker-build.sh"
    swiftc -swift-version 6 -target "$(uname -m)-apple-macos13.0" -O -import-objc-header "$here/Audio.h" "$here/main.swift" \
        "$here/Speakers.swift" "$here/VoiceEnrollment.swift" ./*.o "$work/$lib"/lib/*.a -lc++ \
        -framework Accelerate -framework CoreML -framework CoreAudio -framework AudioToolbox -framework AVFoundation -o "$mac/Botinkit-Voice"
)
identity=${VOICE_MAC_SIGN_IDENTITY:--}
codesign -f -s "$identity" "$mac/h5-agent"
codesign -f -s "$identity" "$app"
codesign --verify --deep --strict "$app"
mv "$app" "$dest"
printf 'Installed %s\n' "$dest"
