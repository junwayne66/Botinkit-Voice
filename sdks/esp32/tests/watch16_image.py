"""Exercise the offline checker with the built app and temporary negative inputs."""
import hashlib
import json
import struct
import subprocess
import sys
import tempfile
from pathlib import Path


CHECK = Path(__file__).resolve().parents[1] / "watch16" / "check_candidate.py"


def main(app, table, slot, board="ws206-v1-16"):
    passed = []
    data = app.read_bytes()
    sha = hashlib.sha256(data).hexdigest()
    other = {"ota_0": "ota_1", "ota_1": "ota_0"}[slot]
    bounds = {"ota_0": (0x20000, 0x410000), "ota_1": (0x410000, 0x800000)}

    es3 = board == "es3c28p-16"
    if es3:
        bounds = {"ota_0": (0x20000, 0x220000), "ota_1": (0x220000, 0x420000)}

    def check(name, expected, image=app, layout=table, *, target=slot, digest=sha, extra=()):
        args = [sys.executable, "-B", CHECK, image, layout, "--board", board, "--expected-sha256", digest, *extra]
        if target:
            args += ["--slot", target]
        proc = subprocess.run(args, capture_output=True, text=True)
        result = json.loads(proc.stdout)
        if (result["release_authorized"] is not False or result["ok"] is not (expected is None)
                or result.get("reason") != expected or proc.returncode != int(expected is not None)):
            raise AssertionError((name, result, proc.returncode))
        passed.append(name)
        return result

    result = check("idf_build", None)
    start, end = bounds[slot]
    if (result["app_sha256"] != sha or result["app_bytes"] != len(data) or
            (int(result["slot_start"], 16), int(result["slot_end_exclusive"], 16)) != (start, end) or
            int(result["app_end_exclusive"], 16) != start + len(data) or
            not start + len(data) <= int(result["sector_end_exclusive"], 16) <= end or
            result["device_verified"] or result["spare_verified"]):
        raise AssertionError(result)
    check("no_target", "arguments", target=None)
    check("factory_target", "arguments", target="factory")
    check("raw_offset", "arguments", target="0x200000")
    check("opposite_slot", "slot_version", target=other)
    check("running_conflict", "running_slot_conflict", extra=("--running-slot", slot))
    check("other_running_not_permission", None, extra=("--running-slot", other))
    check("wrong_locked_digest", "candidate_sha256", digest="0"*64)
    with tempfile.TemporaryDirectory() as tmp:
        def sample(name, raw):
            path = Path(tmp) / name
            path.write_bytes(raw)
            return path

        raw = table.read_bytes()[:3072]
        check("short_table", None, layout=sample("short", raw))
        check("full_sector", None, layout=sample("full", raw + b"\xff"*1024))
        check("table_changed", "table_mismatch", layout=sample("damaged", bytes(1)+raw[1:]))
        check("table_padding", "table_mismatch", layout=sample("padding", raw + bytes(1024)))
        check("partial_table", "table_size", layout=sample("partial", raw[:-1]))
        check("non_regular_input", "app_not_regular", tmp)
        check("truncated", "app_size", sample("head", data[:288]))
        check("extra_bytes", "footer_layout", sample("extra", data + bytes(1)))
        oversized = Path(tmp) / "oversized"
        with oversized.open("wb") as f:
            f.truncate(end-start+1)
        check("overlap_next_partition", "app_size", oversized)
        token = data.index((board + "-" + slot + "\0").encode())
        irom_header = int(result["mapped_segments"]["IROM"]["image_data_offset"], 16) - 8
        for name, offset, reason in (
            ("magic", 0, "image_header"), ("chip", 12, "chip"), ("mode", 2, "flash_profile"),
            ("capacity", 3, "flash_profile"), ("no_hash", 23, "image_header"),
            ("wrong_rev", 15, "revision_or_mmu"), ("mmu_page", 212, "revision_or_mmu"),
            ("drom_offset", 24, "mapped_segment"), ("irom_offset", irom_header, "mapped_segment"),
            ("segment_length", 31, "segment_length"), ("descriptor", 32, "app_descriptor"),
            ("secure_version", 36, "app_descriptor"), ("version", 48, "slot_version"),
            ("project", 80, "app_descriptor"), ("idf", 144, "app_identity"),
            ("board_binding", token, "board_token"), ("descriptor_spi", 213, "flash_profile"),
            ("payload", 299, "checksum"), ("checksum", -33, "checksum"), ("digest", -1, "image_digest"),
        ):
            changed = bytearray(data)
            changed[offset] ^= 0x10 if name == "capacity" else 1
            check(name, reason, sample("changed", changed))
        changed = bytearray(data)
        struct.pack_into("<I", changed, irom_header, 0x43ff0020)
        # Even a correct page residue cannot justify a segment crossing the IROM limit.
        changed[-32:] = hashlib.sha256(changed[:-32]).digest()
        check("irom_end", "mapped_segment", sample("spill", changed))
    print(json.dumps({"passed": len(passed), "slot": slot, "cases": passed, "app_sha256": sha,
                      "release_authorized": False}))


if __name__ == "__main__":
    main(Path(sys.argv[1]), Path(sys.argv[2]), *sys.argv[3:])
