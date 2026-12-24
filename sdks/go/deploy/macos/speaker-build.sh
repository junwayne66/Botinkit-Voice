#!/bin/sh
# Sourced by install.sh in its temporary build directory.
[ "$(uname -m)" = arm64 ] || { echo 'The local speaker models require Apple Silicon.' >&2; exit 1; }
speaker_cache="$root/cache/mac-speakers"
speaker_assets="$assets/Speaker"
mkdir -p "$speaker_cache" "$speaker_assets"
pinned_asset() {
    name=$1
    digest=$2
    url=$3
    if [ ! -f "$speaker_cache/$name" ]; then
        curl --fail --location --proto '=https' --proto-redir '=https' --retry 2 --max-time 240 "$url" -o "$work/$name.part"
        echo "$digest  $work/$name.part" | shasum -a 256 -c -
        mv "$work/$name.part" "$speaker_cache/$name"
    fi
    echo "$digest  $speaker_cache/$name" | shasum -a 256 -c -
}
sherpa=https://github.com/k2-fsa/sherpa-onnx/releases/download
src_ort=https://raw.githubusercontent.com/microsoft/onnxruntime/v1.28.2
lib=sherpa-onnx-v2.0.4-osx-arm64-static-no-tts-lib
pinned_asset sherpa.tar.bz2 c59422852f4af8d8efbc797785b9e0c0b09c973b2fc01020b375f33b08e71d2c "$sherpa/v2.0.4/$lib.tar.bz2"
pinned_asset camp.onnx 53cab20ba8f2eb2f6e2d89ecc18e88ef3222169b61b4419cbc13666744a4574b "$sherpa/speaker-recongition-models/3dspeaker_speech_campplus_sv_zh_en_16k-common_advanced.onnx"
pinned_asset segmentation.tar.bz2 24615ee884c897d9d2ba09bb4d30da6bb1b15e685065962db5b02e76e4996488 "$sherpa/speaker-segmentation-models/sherpa-onnx-pyannote-segmentation-3-0.tar.bz2"
pinned_asset c-api.h 584fab7e0a2e5efc2655fcf181f5949bf2fb506fbec0994c042cdf57b3ed277b https://raw.githubusercontent.com/k2-fsa/sherpa-onnx/v2.0.4/sherpa-onnx/c-api/c-api.h
while read -r digest name; do
    pinned_asset "$name" "$digest" "$src_ort/include/onnxruntime/core/session/$name"
done <<'END_HEADERS'
b69a133143c0da61782b2b02cc8a620d21ac139231fd211719776d10385135c1 onnxruntime_c_api.h
c6bf005e4063b7db911d0a6b030452bcb9d4fc5e87530a39d94c4a5fcd311b61 onnxruntime_cxx_api.h
97f960b1bc4a372918893ef4c77102dee725ccfce0d76607f4570b03e7e28325 onnxruntime_cxx_inline.h
db86df0f846b8d3bdbf429a5c76c5805293196575ca3c475878612591cd18e51 onnxruntime_ep_c_api.h
5ce3b054e798eced8d14f5b86e98692fd33470463f96194ce0700a2d53dd8721 onnxruntime_error_code.h
88b242845d25981633a0bbd1c148e273cf8bfb016ea3f57c4af41a06530f72b0 onnxruntime_float16.h
END_HEADERS
pinned_asset LICENSE.sherpa cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30 https://raw.githubusercontent.com/k2-fsa/sherpa-onnx/v2.0.4/LICENSE
pinned_asset LICENSE.ort 2f07c72751aed99790b8a4869cf2311df85a860b22ded05fa22803587a48922c "$src_ort/LICENSE"
pinned_asset LICENSE.3dspeaker c71d239df91726fc519c6eb72d318ec65820627232b2f796219e87dcf35d0ab4 https://raw.githubusercontent.com/modelscope/3D-Speaker/main/LICENSE
cp "$speaker_cache"/LICENSE.sherpa "$speaker_cache"/LICENSE.ort "$speaker_cache"/LICENSE.3dspeaker "$speaker_cache"/camp.onnx "$speaker_assets/"
seg=sherpa-onnx-pyannote-segmentation-3-0
tar -xOf "$speaker_cache/segmentation.tar.bz2" "$seg/model.onnx" > "$speaker_assets/segment.onnx"
tar -xOf "$speaker_cache/segmentation.tar.bz2" "$seg/LICENSE" > "$speaker_assets/LICENSE.pyannote"
tar -xjf "$speaker_cache/sherpa.tar.bz2" -C "$work" "$lib/lib"
clang++ -std=c++17 -O2 -mmacosx-version-min=13.0 -fobjc-arc -I "$speaker_cache" -c "$here/SpeakerEngine.mm" -o "$work/SpeakerEngine.o"
