"""Verify original inputs and export only the Voice86 application, never flash scripts."""
from functools import reduce
import hashlib
import json
import operator
import os
from pathlib import Path
import re
import shutil
import struct
import zlib
import subprocess
import sys

NAME = "botinkit_voice86"
PROFILE = os.getenv("VOICE86_PROFILE", "")
VERSION = "voice86-b57p-v8-ota1-r34" if PROFILE else "voice86-b57p-n8r8-v1-r34"
TABLE = "1d9cca96de0fe07ad7fc0648b9878ddecd9ce565e38b589ad20fea698ed4c80c"
SLOT = 0x330000
CUES = {
    "offline": "9a237d8f4e83b6f862d19c7d93ebb5f04341d3f6aa8f5f1fac6f81bf0a20cce3",
    "unavailable": "c037f652cef25d71027c7ec9e8bcc03e98ae7799667206aeb8d13961ce98862e",
    "audio_error": "ce2eab418aa100462cfcca833b6f5556877ff6d257d23ae80e89fe383742a55b",
    "high": "776a3761a9d50021de543a0115e338adc932a34e5e6d70654f35868776bd4e5d",
    "low": "493e5640b3b9aefb80c83e895e8da6607ff014764bb98eb312254e1eec86fd17",
    "louder": "4e58defc8790de410c646bda74a524138e0329570f8c3679767c7e4afb570ae2",
    "softer": "fdd9503a813f948983ee8ab3c1f37cddef753110fd19f6f817fe8fc2e1908c10",
    "cell": "ec7940e9ab8696f77e55123496c897f27904dbe2ce30b404afc26ca9b5902f17",
    "point": "287cb54c01b0d8c866992aa0447bd82c6f1c741bd6516de9d1a70b0a13d21583",
    "volt": "1e1876a764944280b69a8f5f722fdaf5856b49724a3dff50a876339fc3c2ce10",
    "unknown": "9208c94b2b67a12a410d1f278813933dc5e5f6b311c482610f49c93f820bd279",
    "offline_ready": "ecc2835f3b29bb55f52046c66dfcc16dd191890812339f66d0e72006cfdc8b76",
    "n0": "4e0a0e09b773b5bf20784315bd3e807ce9b15da68574d34e224914f2f2e5f955",
    "n1": "9a0b9dce6e399ad671f9536ce9524a746f6008ddf9d506b803d78fa6c5d517a3",
    "n2": "6a3698f255e43afffdf4485f6958c2b7c03b7673a8322063e6e1dd3133c17d47",
    "n3": "f08f7c74a5cea400485e5aa0426af0427b9c30b18dad3a9288310e10b68b0dce",
    "n4": "a92108e656483f3f8065dba65d0ebf0ce679656b47c514b003c708dc1443ae39",
    "n5": "db66928def4d897912341937d756c6b4147f10aa50a9c36f1c75874222f6983a",
    "n6": "576d252acad1f0c25fc16f82e5363dd35fca55d714f0290e3cc5ce9151e7fb2e",
    "n7": "14f424b76549e1905ed8e41234de3aa48c68577d1d3d94e417b1ed3ca5b5ce27",
    "n8": "020f9331d36aa3838cfd7166cb0f5e3524ef069af381cc70da669454cdf36367",
    "n9": "d8104cd002bd7e62173bb3739aa5f6eec404127d9c42bbc0137709e62eb5b6e6",
}
VENDOR = {
    "ESP_WS_COMPONENT": ("1.8.0", "4681e4473bc1ec0f2ca2fc1a0e2cffc5d846d82ee06c0b1b6e86ac9bff7b7b89"),
    "ESP_CJSON_COMPONENT": ("1.7.19~2", "aa07cb0a25b584460b3dd4119384af41bbec0ddc49c0efa0cbd015cbb439f9d3"),
}


def sha(p):
    return hashlib.sha256(p.read_bytes()).hexdigest()


def inputs():
    if PROFILE not in ("", "v8-ota1") or (PROFILE and not os.getenv("VOICE86_CUES")):
        sys.exit("Use the default offline build or v8-ota1 with the verified prompts")
    idf = Path(os.environ["IDF_PATH"])
    sr = Path(os.environ["ESP_SR_COMPONENTS"])
    versions = re.findall(r"set\(IDF_VERSION_(?:MAJOR|MINOR|PATCH) (\d+)\)",
                          (idf / "tools/cmake/version.cmake").read_text())
    if versions != ["6", "1", "0"] or subprocess.check_output(
            ["xtensa-esp-elf-gcc", "-dumpfullversion"], text=True).strip() != "15.2.0":
        sys.exit("Expected ESP-IDF 6.1.0 and Xtensa GCC 15.2.0")
    for key, (version, expected) in VENDOR.items():
        folder = Path(os.environ[key])
        index = folder / "CHECKSUMS.json"
        if not folder.is_absolute() or sha(index) != expected:
            sys.exit(f"Need original {key} {version}")
        for entry in json.loads(index.read_bytes())["files"]:
            if sha(folder / entry["path"]) != entry["hash"]:
                sys.exit(f"Modified {key}/{entry['path']}")
    if os.getenv("VOICE86_CUES"):
        folder = Path(os.environ["VOICE86_CUES"])
        for name, expected in CUES.items():
            clip = folder / (name + ".pcm")
            if not folder.is_absolute() or clip.is_symlink() or sha(clip) != expected:
                sys.exit("Expected locked synthetic prompts (24 kHz mono S16LE)")
    licenses = {
        "ESP-IDF": idf / "LICENSE", "esp_phy": idf / "components/esp_phy/lib/LICENSE",
        "FreeRTOS": idf / "components/freertos/FreeRTOS-Kernel/LICENSE.md",
        "lwip": idf / "components/lwip/lwip/COPYING",
        "wpa_supplicant": idf / "components/wpa_supplicant/COPYING",
        "mbedtls": idf / "components/mbedtls/mbedtls/LICENSE",
        "esp-sr": sr / "espressif__esp-sr/LICENSE", "esp-dsp": sr / "espressif__esp-dsp/LICENSE",
        "dl_fft": Path(os.environ.get("ESP_DL_FFT_LICENSE", sr / "espressif__dl_fft/LICENSE")),
        "esp_websocket_client": Path(os.environ["ESP_WS_COMPONENT"]) / "LICENSE",
        "cjson": Path(os.environ["ESP_CJSON_COMPONENT"]) / "LICENSE",
    }
    if not licenses["dl_fft"].is_file() or sha(licenses["dl_fft"]) != (
            "3513f1605ebcc227f7364956f6c30a303412597e232648cb3090e76697ca5aa3"):
        sys.exit("Set ESP_DL_FFT_LICENSE to the upstream MIT license")
    return licenses


def cue_bank():
    # One offset table and 12 kHz mono. The 24 kHz DAC reconstructs even
    # samples and interpolates odd ones; all phrases start on page boundaries.
    if not os.getenv("VOICE86_CUES"):
        return b""
    folder = Path(os.environ["VOICE86_CUES"])
    expected = ("offline unavailable audio_error high low louder softer cell point volt unknown "
                "offline_ready n0 n1 n2 n3 n4 n5 n6 n7 n8 n9").split()
    if list(CUES)!=expected:
        sys.exit("Voice bank index does not match Prompt::speak")
    header = 4*(len(CUES)+1)
    bank = bytearray(header)
    for i, name in enumerate(CUES):
        struct.pack_into("<I", bank, i*4, len(bank))
        raw = (folder / (name + ".pcm")).read_bytes()
        if not raw or len(raw) % 240:
            sys.exit("Cue must contain whole 5 ms pages")
        # Decimate with a symmetric low-pass filter, saturating in Python.
        samples = [v for v, in struct.iter_unpack("<h", raw)]
        for n in range(0, len(samples), 2):
            a = samples[n-1] if n else 0
            bank.extend(struct.pack("<h", (a + 2*samples[n] + samples[n+1]) // 4))
    struct.pack_into("<I", bank, header-4, len(bank))
    return bank


def speech_models():
    # srmodel_load registers a single list for both recognizers. Preserve
    # alignment when decompressing into PSRAM. Never use a shared model slot.
    component = Path(os.environ["ESP_SR_COMPONENTS"]) / "espressif__esp-sr"
    index = json.loads((component / "CHECKSUMS.json").read_bytes())["files"]
    models = [("vadnet_model", "vadnet1_medium", "VOICE86_VAD_MODEL", "vadn1"),
              ("multinet_model", "mn5q8_cn", "VOICE86_COMMAND_MODEL", "mn5q8")]
    data = bytearray(4 + len(models)*(36 + 3*40))
    struct.pack_into("<I", data, 0, len(models))
    pos = 4
    for folder, name, key, fileset in models:
        prefix = f"model/{folder}/{name}/"
        root = Path(os.getenv(key, component / prefix))
        files = [e for e in index if e["path"].startswith(prefix)]
        if len(files) != 3 or {Path(e["path"]).name for e in files} != {
                "_MODEL_INFO_", fileset+"_data", fileset+"_index"}:
            sys.exit("Expected ESP-SR 2.4.7 " + name)
        struct.pack_into("<32sI", data, pos, name.encode(), len(files))
        pos += 36
        for entry in files:
            filename = Path(entry["path"]).name
            content = (root / filename).read_bytes()
            if hashlib.sha256(content).hexdigest() != entry["hash"]:
                sys.exit("Wrong ESP-SR weight " + filename)
            data.extend(bytes(-len(data) % 16))
            struct.pack_into("<32sII", data, pos, filename.encode(), len(data), len(content))
            pos += 40
            data.extend(content)
    return struct.pack("<I", len(data)) + zlib.compress(data, 9)


def verify_image(raw):
    def field(offset):
        return raw[offset:offset+32].split(b"\0")[0]
    if not 320 <= len(raw) <= SLOT or raw[0] != 0xe9 or not 1 <= raw[1] <= 16 or raw[23] != 1:
        raise ValueError("ESP image header/size")
    if (raw[2:4] != b"\x02\x3f" or raw[12:14] != b"\x09\0" or raw[212:214] != b"\x10\x03"
            or raw[36:40] != bytes(4)
            or raw[32:36] != b"\x32\x54\xcd\xab" or field(80) != NAME.encode()
            or field(48) != VERSION.encode() or field(144) != b"v6.1"):
        raise ValueError("S3, DIO 8 MiB, 64 KiB MMU or app identity")
    pos, check = 24, 0xef
    mapped = set()
    for _ in range(raw[1]):
        start, size = struct.unpack_from("<II",raw,pos)
        pos += 8
        if size % 4 or pos+size > len(raw):
            raise ValueError("segment")
        for base in (0x3c000000, 0x42000000):
            if base <= start < base + 0x02000000:
                if any((slot+pos-start) % 65536 for slot in (0x10000, 0x340000)):
                    raise ValueError("OTA mapping")
                mapped.add(base)
        check = reduce(operator.xor, memoryview(raw)[pos:pos+size], check)
        pos += size
    at = (pos+16) & ~15
    if (len(mapped) != 2 or at+32 != len(raw) or any(raw[pos:at-1]) or raw[at-1] != check
            or hashlib.sha256(raw[:at]).digest() != raw[at:]):
        raise ValueError("segment mapping, checksum or image digest")


def bundle(output, licenses):
    build = output / "idf"
    image = build / (NAME + ".bin")
    elf = build / (NAME + ".elf")
    raw = image.read_bytes()
    verify_image(raw)
    packed = speech_models()
    if raw.count(packed) != 1 or raw.index(packed) % 16:
        sys.exit("Missing or misaligned speech models")
    if raw[176:208].hex() != sha(elf) or sha(build / "partition_table/partition-table.bin") != TABLE:
        sys.exit("ELF / B5.7P-v8 partition mismatch")
    cfg = set((build / "sdkconfig").read_text().splitlines())
    for key in ("SPIRAM_MODE_OCT", "SPIRAM_SPEED_80M", "SPIRAM_FETCH_INSTRUCTIONS",
                "ESPTOOLPY_FLASHSIZE_8MB", "ESPTOOLPY_FLASHMODE_DIO",
                "ESP_CONSOLE_NONE", "MBEDTLS_HAVE_TIME_DATE", "MBEDTLS_INTERNAL_MEM_ALLOC",
                "SPIRAM_TRY_ALLOCATE_WIFI_LWIP", "ESP_WIFI_STATIC_TX_BUFFER", "SR_MN_CN_MULTINET5_RECOGNITION_QUANT8", "SR_MN_EN_NONE", "SR_VADN_VADNET1_MEDIUM"):
        if "CONFIG_"+key+"=y" not in cfg:
            sys.exit("Unexpected sdkconfig " + key)
    if {"CONFIG_ESP_WIFI_NVS_ENABLED=y", "CONFIG_ESP_PHY_CALIBRATION_AND_DATA_STORAGE=y"} & cfg:
        sys.exit("Unexpected system NVS writes")
    if "CONFIG_PTHREAD_TASK_STACK_SIZE_DEFAULT=8192" not in cfg:
        sys.exit("Unexpected Voice86 writer stack")
    if "CONFIG_LWIP_TCP_SND_BUF_DEFAULT=46080" not in cfg:
        sys.exit("Unexpected Voice86 TCP send buffer")
    if not {"CONFIG_ESP_WIFI_STATIC_TX_BUFFER_NUM=8", "CONFIG_ESP_WIFI_CACHE_TX_BUFFER_NUM=16",
            "CONFIG_ESP_WIFI_STATIC_RX_BUFFER_NUM=10", "CONFIG_ESP_WIFI_RX_BA_WIN=6"} <= cfg:
        sys.exit("Unexpected Voice86 Wi-Fi buffer profile")
    names = subprocess.check_output(["xtensa-esp-elf-nm", "-C", str(elf)], text=True)
    for symbol in ("voice86::Power::arm()", "voice86::AudioPort::sent(", "voice86::AudioPort::received(",
                   "voice86::Network::begin()", "voice86::Probe::delay(voice86::Alignment&)", "vfs::Device::poll()",
                   "vfs::afe::Audio::process()", "afe_aec_process", "ns_process", "esp_vadn_handle_from_name", "esp_mn_handle_from_name", "srmodel_load", "nvs_set_blob",
                   "mbedtls_ssl_handshake", "esp_websocket_client_start", "esp_wifi_connect", "pthread_create"):
        if symbol not in names:
            sys.exit("Missing " + symbol)
    dest = output / "voice86-b57p"
    dest.mkdir()
    (dest / "licenses").mkdir()
    for key, source in licenses.items():
        shutil.copyfile(source, dest / "licenses" / (key + ".txt"))
    cues = {}
    if os.getenv("VOICE86_CUES"):
        bank = cue_bank()
        if raw.count(bank) != 1:
            sys.exit("Cue bank differs from inputs")
        (dest / "cues").mkdir()
        for name, expected in CUES.items():
            src = Path(os.environ["VOICE86_CUES"]) / (name + ".pcm")
            if sha(src) != expected:
                sys.exit("Application does not contain the locked synthetic clip")
            cues[name] = {"sha256": expected, "ms": src.stat().st_size//48}
            shutil.copyfile(src, dest / "cues" / src.name)
    elif "_binary_voicebank_bin_start" in names:
        sys.exit("Missing matching cue sources")
    app_name = "voice86-b57p-v8-ota1.bin" if PROFILE else "voice86-b57p-APP-ONLY-NOT-FOR-FLASH.bin"
    shutil.copyfile(image, dest / app_name)
    manifest = {
        "board": "Voice86 B5.7P-v8", "version": VERSION, "chip": "ESP32-S3-WROOM-1U-N8R8",
        "target_flash_bytes": 8 << 20, "target_psram_bytes": 8 << 20, "psram_mode": "OCT",
        "layout_sha256": TABLE, "ota_offsets": ["0x10000","0x340000"], "slot_bytes": SLOT,
        "selected_slot": None, "bootloader_included": False, "flash_authorized": False,
        "hardware_verified": False, "image": app_name, "app_sha256": sha(image), "elf_sha256": sha(elf),
        "app_bytes": len(raw), "free_per_slot_bytes": SLOT-len(raw),
        "spiffs_bytes": 0x180000, "spiffs_included": False, "partition_table_included": False,
        "tcp_send_buffer_bytes": 46080, "instruction_fetch": "octal_psram_80mhz",
        "wifi": {"prefer_psram": True, "static_tx": 8, "cache_tx": 16, "static_rx": 10, "rx_ba_win": 6},
        "audio": "24 kHz stereo 32-bit slots, left M, post-limiter completed TX R, AEC+NS at 16 kHz",
        "activity": {"model": "vadnet1_medium", "commands": "mn5q8_cn",
                     "ram_blob_bytes": struct.unpack_from("<I", packed)[0], "combined_sha256": hashlib.sha256(packed).hexdigest(),
                     "embedded_bytes": len(packed), "rate": 16000, "continuous_uplink_except_local_window": True,
                     "observer_slots": 24, "observer_core": "unpinned", "aec_core": 1},
        "acoustic_alignment_verified": False, "cue_inputs_s16le_24000": cues,
        "cue_bank_s16le_12000_bytes":len(cue_bank()),
        "speech_commands": ["she bei","tiao da yin liang","tiao xiao yin liang","cha xun dian liang"], "on_device_tts": False, "credentials_included": False,
        "dependencies": {"esp-idf":"6.1.0", "xtensa-gcc":"15.2.0", "esp-sr":"2.4.7",
                         "esp-dsp":"1.8.0", "dl_fft":"0.8.0", **{k:v[0] for k,v in VENDOR.items()}},
    }
    if PROFILE:
        manifest.update(profile=PROFILE, selected_slot="app1", app_offset="0x340000",
                        requires_live_preflight=True, activation_included=False,
                        requires_original_bootloader_sha256="6cdeee242e1c244dd65e498eca6ea6a5984de4b28646979660ab2f7b41b2489e",
                        requires_original_app0_sha256="046866eb18ea48c945e554dbce4d3cff141851a01434db151a2ef9254e63b9db")
    (dest / "manifest.json").write_text(json.dumps(manifest, indent=2, sort_keys=True)+"\n")
    (dest / "SHA256SUMS").write_text("".join(f"{sha(f)}  {f.relative_to(dest)}\n"
          for f in sorted(dest.rglob("*")) if f.is_file()))
    print(f"{PROFILE or 'OFFLINE CANDIDATE ONLY'} {len(raw)} B, per-slot free {SLOT-len(raw)} B, sha256 {sha(image)}")


if __name__ == "__main__":
    notices = inputs()
    if sys.argv[1] == "--pack-models":
        Path(sys.argv[2]).with_name("voicebank.bin").write_bytes(cue_bank())
        Path(sys.argv[2]).write_bytes(speech_models())
    elif sys.argv[1] != "--check-inputs":
        bundle(Path(sys.argv[1]), notices)
