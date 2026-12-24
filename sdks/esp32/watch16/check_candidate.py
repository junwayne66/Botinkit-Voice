"""Offline ESP32-S3 app geometry and identity checks. Cannot authorize or program a device."""
import argparse
import hashlib
import json
import operator
import stat
import struct
import sys
from functools import reduce
from pathlib import Path


# 2026-12-16 read-only preflight. The six-entry table (including entry MD5
# and erased padding) also matches 78/xiaozhi-esp32 v2.6.0 partitions/v2/16m.csv.
TABLE_SHA256 = {
    3072: "4811619cacae08ef2e0e71b7220c6033a346ca5da7ca179082408c963ef530b5",
    4096: "ce40cfe75056ef74bc052942f8a9ee3dce8e5e14ba17a6f63685a8fa0d11a23d",
}
PROJECT = "botinkit_voice_watch16"
SLOTS = {"ota_0": 0x20000, "ota_1": 0x410000}
SLOT_BYTES = 0x3F0000
ES3_TABLE = {
    3072: "c154784527aa56ace16693e210dc8008e8c61f6cfee423f6c5fc71f4abb5ce35",
    4096: "2be14ac29f7b305036442b5f0e4597fae73d92454a715bb8c9674ef84b09b217",
}
ES3 = "es3c28p-16"
WS = "ws206-v1-16"
PAGE = 0x10000
# ESP-IDF v6.1 components/soc/esp32s3/include/soc/soc.h
MAPPED = {"DROM": (0x3C000000, 0x3E000000), "IROM": (0x42000000, 0x44000000)}


class Arguments(argparse.ArgumentParser):
    def error(self, message):
        raise ValueError("arguments")


def read_binary(path, sizes, label):
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode):
        raise ValueError(label + "_not_regular")
    if info.st_size not in sizes:
        raise ValueError(label + "_size")
    with path.open("rb") as src:
        data = src.read(info.st_size + 1)
    if len(data) != info.st_size:
        raise ValueError(label + "_size")
    return data


def check_table(path, label, board=WS):
    expected = ES3_TABLE if board == ES3 else TABLE_SHA256
    table = read_binary(path, expected, label)
    digest = hashlib.sha256(table).hexdigest()
    if digest != expected[len(table)]:
        raise ValueError(label + "_mismatch")
    return digest


def check_app(path, slot, board=WS):
    if slot not in SLOTS or board not in (WS, ES3):
        raise ValueError("slot")
    slot_bytes = 0x200000 if board == ES3 else SLOT_BYTES
    base = 0x20000 + (slot == "ota_1") * slot_bytes
    image = read_binary(path, range(24 + 8 + 256 + 16 + 32, slot_bytes + 1), "app")
    if image[0] != 0xE9 or not 1 <= image[1] <= 16 or image[23] != 1:
        raise ValueError("image_header")
    if struct.unpack_from("<H", image, 12)[0] != 9:
        raise ValueError("chip")
    # IDF v6.1 encodes DIO differently in the image header and app descriptor.
    if image[2:4] != bytes((2, 0x4F)) or image[213] != 3:
        raise ValueError("flash_profile")
    if struct.unpack_from("<HH", image, 15) != (0, 99) or image[212] != 16:
        raise ValueError("revision_or_mmu")
    if image[32:40] != bytes.fromhex("3254cdab00000000") or image[80:112] != PROJECT.encode().ljust(32, b"\0"):
        raise ValueError("app_descriptor")
    version = f"es3c28p-16-{slot}-r8" if board == ES3 else f"ws206-16-{slot}-r1"
    if image[48:80] != version.encode().ljust(32, b"\0"):
        raise ValueError("slot_version")
    if image[144:176] != b"v6.1".ljust(32, b"\0") or image[176:208] in (bytes(32), b"\xff" * 32):
        raise ValueError("app_identity")

    mapped = {}
    pos, checksum = 24, 0xEF
    for i in range(image[1]):
        if pos + 8 > len(image):
            raise ValueError("segment_header")
        addr, length = struct.unpack_from("<II", image, pos)
        pos += 8
        if (i == 0 and length < 256) or length % 4 or pos + length > len(image):
            raise ValueError("segment_length")
        for name, (start, end) in MAPPED.items():
            if start <= addr < end:
                # The physical address is that of the payload, after its 8-byte header.
                if (not length or addr + length > end or name in mapped or
                        (base + pos) % PAGE != addr % PAGE):
                    raise ValueError("mapped_segment")
                mapped[name] = {"image_data_offset": hex(pos), "flash": hex(base + pos),
                                "load": hex(addr), "length": length}
        if i == 0:
            if "DROM" not in mapped:
                raise ValueError("descriptor_location")
            board_tokens = [(b, s) for b in (WS, ES3) for s in SLOTS
                            if (b + "-" + s + "\0").encode() in image[pos:pos + length]]
            if board_tokens != [(board, slot)]:
                raise ValueError("board_token")
        checksum = reduce(operator.xor, memoryview(image)[pos:pos + length], checksum)
        pos += length
    if mapped.keys() != MAPPED.keys():
        raise ValueError("missing_mapping")
    digest_at = (pos + 16) & ~15
    if digest_at + 32 != len(image) or any(image[pos:digest_at - 1]):
        raise ValueError("footer_layout")
    if image[digest_at - 1] != checksum:
        raise ValueError("checksum")
    if hashlib.sha256(image[:digest_at]).digest() != image[digest_at:]:
        raise ValueError("image_digest")
    sectors = (len(image) + 4095) & ~4095
    if sectors > slot_bytes or base % PAGE:
        raise ValueError("slot_bounds")
    return {
        "project": PROJECT, "version": version, "idf": "v6.1", "slot": slot,
        "binding": board + "-" + slot, "chip": "esp32s3", "flash": "16MiB DIO 80MHz",
        "app_bytes": len(image), "app_sha256": hashlib.sha256(image).hexdigest(),
        "elf_sha256": image[176:208].hex(), "mapped_segments": mapped, "mmu_page_bytes": PAGE,
        "slot_start": hex(base), "slot_end_exclusive": hex(base + slot_bytes),
        "app_end_exclusive": hex(base + len(image)), "sector_end_exclusive": hex(base + sectors),
        "slot_remaining_bytes": slot_bytes - len(image), "untouched_whole_sector_bytes": slot_bytes - sectors,
    }


def main():
    parser = Arguments(allow_abbrev=False, add_help=False)
    parser.add_argument("app", type=Path)
    parser.add_argument("table", type=Path)
    parser.add_argument("--board", choices=(WS, ES3), default=WS)
    parser.add_argument("--slot", required=True, choices=SLOTS)
    parser.add_argument("--expected-sha256", required=True)
    parser.add_argument("--running-slot", choices=SLOTS)
    args = parser.parse_args()
    if args.running_slot == args.slot:
        raise ValueError("running_slot_conflict")
    digest = check_table(args.table, "table", args.board)
    app = check_app(args.app, args.slot, args.board)
    if app["app_sha256"] != args.expected_sha256:
        raise ValueError("candidate_sha256")
    return {"ok": True, "check": "offline_candidate_only", "table_sha256": digest,
            "device_verified": False, "spare_verified": False, **app}


if __name__ == "__main__":
    try:
        result = main()
    except (OSError, UnicodeError):
        result = {"ok": False, "reason": "unreadable_input"}
    except ValueError as exc:
        result = {"ok": False, "reason": str(exc)}
    print(json.dumps({"release_authorized": False, **result}, sort_keys=True))
    sys.exit(0 if result["ok"] else 1)
