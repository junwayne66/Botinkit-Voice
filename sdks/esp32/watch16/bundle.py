"""Verify the offline inputs. Export one quarantined app, never IDF's flash bundle."""
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys

from check_candidate import ES3, ES3_TABLE, PROJECT, TABLE_SHA256, WS, check_app, check_table

ROOT = Path(__file__).resolve().parent
LOCKS = {
    "ESP_CODEC_COMPONENT": ("1.6.2", "549328c602f3b603de982cc2b64ff79b6ce595662af80fb458018ed7faffbf9c"),
    "ESP_LVGL_COMPONENT": ("9.5.0", "f1f90c07506098e1c8080a66aacfdca026ad27b45711e2d39a448d2577537d86"),
    "ESP_WS_COMPONENT": ("1.8.0", "4681e4473bc1ec0f2ca2fc1a0e2cffc5d846d82ee06c0b1b6e86ac9bff7b7b89"),
    "ESP_CJSON_COMPONENT": ("1.7.19~2", "aa07cb0a25b584460b3dd4119384af41bbec0ddc49c0efa0cbd015cbb439f9d3"),
}
BOARD = os.environ["VFS_BOARD"]
if BOARD not in (WS+"-dual-ota", ES3+"-dual-ota"):
    sys.exit("Unknown board")
PROFILE = BOARD.removesuffix("-dual-ota")
if PROFILE == ES3:
    LOCKS["ESP_ILI9341_COMPONENT"] = ("2.1.0", "25044a5a75f7cdf2b8a549c0374570b000b8c9bff79c93d9cda3eb1485ded8f4")
IDF = Path(os.environ["IDF_PATH"])
SR = Path(os.environ["ESP_SR_COMPONENTS"])
LV = Path(os.environ["ESP_LVGL_COMPONENT"])
DL_LICENSE = Path(os.environ.get("ESP_DL_FFT_LICENSE", SR/"espressif__dl_fft"/"LICENSE"))


def digest(file):
    return hashlib.sha256(file.read_bytes()).hexdigest()


def verify_inputs():
    versions = re.findall(r"set\(IDF_VERSION_(?:MAJOR|MINOR|PATCH) (\d+)\)",
                          (IDF/"tools/cmake/version.cmake").read_text())
    if versions != ["6", "1", "0"] or subprocess.check_output(
            ["xtensa-esp-elf-gcc", "-dumpfullversion"], text=True).strip() != "15.2.0":
        sys.exit("Use ESP-IDF 6.1.0 and Xtensa GCC 15.2.0")
    if not DL_LICENSE.is_file() or digest(DL_LICENSE) != "3513f1605ebcc227f7364956f6c30a303412597e232648cb3090e76697ca5aa3":
        sys.exit("Set ESP_DL_FFT_LICENSE to the upstream MIT license (see docs/deploy/esp32.md)")
    for var, (version, sha) in LOCKS.items():
        root = Path(os.environ[var])
        checks = root / "CHECKSUMS.json"
        if not root.is_absolute() or not checks.is_file() or digest(checks) != sha:
            sys.exit(f"Need original {var} {version} registry package")
        for entry in json.loads(checks.read_bytes())["files"]:
            path = root / entry["path"]
            if not path.is_file() or digest(path) != entry["hash"]:
                sys.exit(f"Missing or modified {var}/{entry['path']}")


def copy_licenses(dest):
    fonts = LV / "scripts/built_in_font/font_license"
    sources = {
        "ESP-IDF": IDF/"LICENSE", "esp_phy": IDF/"components/esp_phy/lib/LICENSE",
        "FreeRTOS": IDF/"components/freertos/FreeRTOS-Kernel/LICENSE.md",
        "lwip": IDF/"components/lwip/lwip/COPYING", "wpa_supplicant": IDF/"components/wpa_supplicant/COPYING",
        "mbedtls": IDF/"components/mbedtls/mbedtls/LICENSE",
        "esp-sr": SR/"espressif__esp-sr/LICENSE", "esp-dsp": SR/"espressif__esp-dsp/LICENSE",
        "dl_fft": DL_LICENSE, "lvgl": LV/"LICENCE.txt", "lvgl-credits": LV/"COPYRIGHTS.md",
        "TLSF": LV/"src/stdlib/builtin/LICENSE_TLSF.txt", "sprintf": LV/"src/stdlib/builtin/LICENSE_SPRINTF.txt",
        "SourceHanSansSC": fonts/"SourceHanSansSC/LICENSE.txt", "Montserrat": fonts/"Montserrat/OFL.txt",
        "FontAwesome5": fonts/"FontAwesome5/LICENSE.txt",
        "esp_codec_dev": Path(os.environ["ESP_CODEC_COMPONENT"])/"LICENSE",
        "esp_websocket_client": Path(os.environ["ESP_WS_COMPONENT"])/"LICENSE",
        "cjson": Path(os.environ["ESP_CJSON_COMPONENT"])/"LICENSE",
    }
    if PROFILE == ES3:
        sources["esp_lcd_ili9341"] = Path(os.environ["ESP_ILI9341_COMPONENT"])/"license.txt"
    # Exact same Apache text as Waveshare's locked factory BSP license.
    if digest(IDF/"LICENSE") != "cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30":
        sys.exit("Unexpected Apache-2.0 text")
    dest.mkdir()
    for name, path in sources.items():
        shutil.copyfile(path, dest/(name+".txt"))
    panel = ("Espressif esp_lcd_ili9341 2.1.0, Apache-2.0. FT6336G register access via IDF I2C.\n"
             if PROFILE == ES3 else
        "Panel sequence adapted to ESP-IDF 6.1 from waveshareteam/ESP32-S3-Touch-AMOLED-2.06\n"
        "3de8684cc3b27a8b6aa920157ecf399287528181, examples/factory BSP, Apache-2.0 (ESP-IDF.txt).\n"
        "Panel IO conventions checked against SH8601, Copyright 2023 Espressif Systems (Shanghai) CO LTD,\n"
        "touch registers against FT5x06, Copyright 2015-2026 Espressif Systems (Shanghai) CO LTD, Apache-2.0.\n"
        "Neither vendor panel driver nor the Arduino touch library is linked.\n")
    (dest/"NOTICE.txt").write_text(
        "Internal candidate for Espressif products only. Not cleared for redistribution.\n" + panel +
        "dl_fft license from espressif/esp-dl 1ab1e264d4270bfad6a45760ea19273dca0cedfc.\n"
        "Review all binary component terms, including wireless libraries, before distribution.\n")


def export(out):
    src = out / "idf"
    app = src / (PROJECT+".bin")
    table = src / "partition_table/partition-table.bin"
    slot = os.environ["VFS_WATCH_SLOT"]
    info = check_app(app, slot, PROFILE)
    if info["elf_sha256"] != digest(src/(PROJECT+".elf")):
        sys.exit("The application does not match its ELF")
    info["table_sha256"] = check_table(table, "table", PROFILE)
    # Both builds have the same IDF *default*, which is not a deployment address.
    if (src/"app-flash_args").read_text().splitlines()[1:] != ["0x20000 " + app.name]:
        sys.exit("Unexpected IDF boot-default layout")
    cfg = (src/"CMakeCache.txt").read_text().splitlines()
    if not any(line.startswith("VFS_WATCH_SLOT:") and line.endswith("="+slot) for line in cfg):
        sys.exit("Build slot mismatch")
    rules = (src/"build.ninja").read_text().splitlines()
    for target in ["app-flash", "flash", "erase-flash", "partition-table-flash", "bootloader-flash",
                   "otadata-flash", "erase-otadata"]:
        if not any("CMakeFiles/"+target in line and ": CUSTOM_COMMAND" in line and
                   "watch16_offline_only" in line.split() for line in rules if line.startswith("build ")):
            sys.exit("Missing offline interlock for "+target)
    for p in ("bootloader/bootloader.bin", "srmodels/srmodels.bin", "ota_data_initial.bin"):
        if (src/p).exists():
            sys.exit("Refusing a whole-project build")
    flags = set((src/"sdkconfig").read_text().splitlines())
    if not {"CONFIG_MMU_PAGE_SIZE=0x10000", "CONFIG_PARTITION_TABLE_OFFSET=0x8000"} <= flags:
        sys.exit("Unexpected page size or partition geometry")
    for option in ["SPIRAM_MODE_OCT", "SPIRAM_SPEED_80M", "SPIRAM_MEMTEST", "ESP_CONSOLE_NONE",
                   "APP_REPRODUCIBLE_BUILD", "MBEDTLS_HAVE_TIME_DATE", "SR_NSN_WEBRTC"]:
        if "CONFIG_"+option+"=y" not in flags:
            sys.exit("Missing " + option)
    for option in ["ESP_WIFI_NVS_ENABLED", "ESP_PHY_CALIBRATION_AND_DATA_STORAGE", "ESP_COREDUMP_ENABLE_TO_FLASH",
                   "ESP_PHY_INIT_DATA_IN_PARTITION", "BOOTLOADER_APP_ROLLBACK_ENABLE",
                   "BOOTLOADER_APP_ANTI_ROLLBACK", "SECURE_FLASH_ENC_ENABLED", "SECURE_BOOT"]:
        if "CONFIG_"+option+"=y" in flags:
            sys.exit("Unexpected persistent setting: " + option)
    nm = subprocess.check_output(["xtensa-esp-elf-nm", "-CS", src/(PROJECT+".elf")], text=True)
    board_symbols = (["voice_board::es3Mount()", "esp_lcd_new_panel_ili9341", "voice_board::es3AudioBus()"]
                     if PROFILE == ES3 else ["voice_board::mountWatch16()", "es7210_codec_new"])
    if PROFILE == ES3 and re.search(r"es7210_codec_new|mountWatch16|ws206_display_ready", nm):
        sys.exit("Incompatible hardware driver")
    for symbol in board_symbols + ["vfs_board_open_display",
                   "es8311_codec_new", "afe_aec_process", "WebRtcNs_Process", "ns_process",
                   "vfs::afe::Audio::process()", "esp_websocket_client_start", "esp_wifi_connect",
                   "esp_wifi_set_storage", "esp_ota_get_running_partition"]:
        if " "+symbol+"\n" not in nm:
            sys.exit("Missing symbol " + symbol)
    if re.search("wakenet|multinet|WebRtcVad|vad_process|esp_srmodel_init", nm, re.I):
        sys.exit("Unexpected speech feature")
    if re.search(r" (esp_ota_(?:set_|mark_|begin|write|erase)|nvs_flash_erase|nvs_erase_all|nvs_purge_all)\w*(?:\n|$)", nm):
        sys.exit("Unexpected update or bulk erase path")
    # NVS internally links flash mutation primitives. App code must never call
    # them directly. Keep the no-persistence rule on the separate watch.
    direct = subprocess.check_output(["xtensa-esp-elf-nm", "-u", src/"esp-idf/main/libmain.a"], text=True)
    raw = r" (?:esp_(?:partition|flash)_(?:write|erase)|spi_flash_(?:write|erase)|esp_efuse_(?:burn|write))"
    if re.search(raw, direct if PROFILE == ES3 else nm):
        sys.exit("Unexpected direct flash access")
    if PROFILE == ES3:
        allowed = {"nvs_flash_init_partition", "nvs_open_from_partition", "nvs_commit",
                   "nvs_close", "nvs_get_blob", "nvs_set_blob", "nvs_erase_key"}
        if set(re.findall(r"\bU (nvs_\w+)",direct)) != allowed:
            sys.exit("Unexpected NVS API surface")
    elif "nvs_flash_init" in nm:
        sys.exit("Unexpected NVS initialization")
    if not re.search(r"^3c[0-9a-f]{6} 00020000 b work_mem_int", nm, re.M):
        sys.exit("LVGL pool not located in external RAM")
    size = json.loads(subprocess.check_output([sys.executable, "-m", "esp_idf_size", "--format",
                                               "json2", PROJECT+".map"], cwd=src))
    dest = out / "NOT-FOR-FLASH"
    dest.mkdir()
    copy_licenses(dest/"licenses")
    name = PROJECT+"."+slot+".app.bin.candidate"
    shutil.copyfile(app, dest/name)
    if digest(dest/name) != info["app_sha256"]:
        sys.exit("Application copy failed verification")
    info.update(kind="slot-bound-offline-evaluation", file=name, release_authorized=False, device_verified=False,
                board=BOARD, expected_sector_sha256=(ES3_TABLE if PROFILE == ES3 else TABLE_SHA256)[4096],
                running_slot="unknown", spare_verified=False, activation_included=False,
                rollback_confirm_included=False, psram="8MiB OCT candidate",
                runtime_memory_measured=False, static_layout=size["layout"], sr_model_image_included=False,
                components={**{k:v[0] for k,v in LOCKS.items()}, "esp-sr":"2.4.7", "esp-dsp":"1.8.0",
                            "dl_fft":"0.8.0"}, credential_storage=("NVS: SSID + network-specific WPA2 PSK; unencrypted. Call ticket in RAM"
                             if PROFILE == ES3 else "RAM"), replaces_data=False)
    (dest/"manifest.json").write_text(json.dumps(info, indent=2, sort_keys=True)+"\n")
    entries = [digest(path)+"  "+str(path.relative_to(dest))+"\n" for path in sorted(dest.rglob("*")) if path.is_file()]
    (dest/"SHA256SUMS").write_text("".join(entries))
    print("OFFLINE EVALUATION ONLY:", dest, info["app_sha256"])


if __name__ == "__main__":
    if sys.argv[1:] == ["--check-inputs"]:
        verify_inputs()
    else:
        export(Path(sys.argv[1]))
