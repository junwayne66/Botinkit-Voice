"""Local setup for an already installed evaluation app. No discovery or flash. Opening USB may reset an S3."""
import argparse
import getpass
import hashlib
import re
import struct
import sys
import time
import warnings
from pathlib import Path
from urllib.parse import urlsplit

BOARD = "ws206-v1-16"
ES3 = "es3c28p-16"
ROUTES = {BOARD: "measured:ws206-v1:slots01:24k", ES3: "measured:es3c28p:adc-dac:24k"}


def frame(op, *fields):
    if any(not s or "\0" in s for s in fields):
        raise ValueError("field")
    body = b"".join(s.encode() + b"\0" for s in fields)
    if len(body) > 5000:
        raise ValueError("frame")
    return b"BV16" + op + struct.pack("<H", len(body)) + body


def wifi_plan(ssid, password):
    if not 1 <= len(ssid.encode()) <= 32 or not 8 <= len(password.encode()) <= 63:
        raise ValueError("Wi-Fi profile")
    return frame(b"W", ssid, password)


def persist_plan(ssid, password):
    # WPA2-Personal. The derived PSK is still a credential for this network.
    name, phrase = ssid.encode(), password.encode()
    if not 1 <= len(name) <= 32 or not 8 <= len(phrase) <= 63 or b"\0" in phrase:
        raise ValueError("Wi-Fi profile")
    return frame(b"K", ssid, hashlib.pbkdf2_hmac("sha1", phrase, name, 4096, 32).hex())


def call_plan(lead, ssid, password, uri, device, clock, certificate, *, board=BOARD):
    saved = board == ES3 and ssid is None and password is None
    if not saved and (not ssid or not password or len(ssid.encode()) > 32
                      or not 8 <= len(password.encode()) <= 63):
        raise ValueError("Wi-Fi profile")
    url = urlsplit(uri)
    limit = 119 if board == ES3 else 480
    if (not -limit <= lead <= limit
            or not uri.startswith("wss://") or not url.hostname or url.path != "/vfs"
            or any(c in uri for c in "@?#\\") or url.port == 0 or not 1 <= len(uri) <= 256
            or len(device) > 80 or len(clock) > 127 or not re.fullmatch(r"[!-~]+", uri + device + clock)
            or len(certificate.encode()) > 4096 or not certificate.startswith("-----BEGIN CERTIFICATE-----")
            or "-----END CERTIFICATE-----" not in certificate or "PRIVATE KEY" in certificate):
        raise ValueError("profile")
    fields = (uri, device, clock, certificate)
    if saved:
        return frame(b"L", ROUTES[board], str(lead), *fields)
    return frame(b"C", ROUTES[board], str(lead), ssid, password, *fields)


def send(port, data):
    if port.write(data) != len(data):
        raise OSError("incomplete USB transfer")


def read(port, deadline):
    line = bytearray()
    while time.monotonic() < deadline:
        line.extend(port.read_until(size=192-len(line)))
        if not line.endswith(b"\n"):
            if len(line) == 192:
                raise RuntimeError("oversized USB status")
            continue
        msg = line.strip().decode("ascii")
        if re.fullmatch(r"(FAIL|REJECT) [a-z_]+|EXPIRED|NEED_BOARD|NEED_PLAN", msg):
            raise RuntimeError(msg)
        return msg
    raise TimeoutError("no reply")


def drain_startup(port):
    # Opening the Mac serial port may reset the S3. Boot text and an unsolicited
    # DISPLAY must never count as the reply to a board query.
    deadline = time.monotonic() + 3
    line = bytearray()
    while time.monotonic() < deadline:
        line.extend(port.read_until(size=320-len(line)))
        if line.endswith(b"\n"):
            if line.strip() == b"DISPLAY":
                return
            line.clear()
        elif len(line) == 320:
            line.clear()


def session(port, slot, plan, get_ticket, report=print, *, board=BOARD):
    binding = board + "-" + slot
    # Only transmit credentials after both the application and board handshakes.
    setup = b"A" if board == ES3 and plan is not None else b"B"
    kind = plan[4:5] if plan else None
    persistent = kind in (b"K", b"F", b"G", b"L")
    if persistent:
        if board != ES3:
            raise ValueError("board")
        setup = b"U"
    for op, reply in [(b"Q", "BV16 " + binding), (setup, "WLAN1" if persistent else "DISPLAY")]:
        send(port, frame(op, binding))
        if read(port, time.monotonic() + 6) != reply:
            raise RuntimeError("unexpected application or board")
    report("WLAN1" if persistent else "DISPLAY")
    if plan is None:
        if board == ES3:
            send(port, frame(b"S", binding))
            ready = read(port, time.monotonic() + 3)
            if not re.fullmatch(rf"READY {binding} frame=1 touch_ready=1 codec_boot_ack=1 taps=\d+ plan=0", ready):
                raise RuntimeError("display, touch or codec not ready")
            report(ready)
        return
    send(port, plan)
    if kind == b"G":
        # Reopening USB on macOS may reset this board before DHCP completes.
        # Keep this connection and repeat only the read-only status request.
        deadline = time.monotonic() + 20
        while True:
            line = read(port, time.monotonic() + 3)
            if not re.fullmatch(r"NET store=[01] saved=[01] auto=[01] linked=[01] dhcp=[01] reason=\d+ reset=\d+ up_ms=\d+", line):
                raise RuntimeError("Wi-Fi status unavailable")
            report(line)
            if "store=0" in line:
                raise RuntimeError("Wi-Fi storage unavailable")
            if "saved=0" in line or "dhcp=1" in line:
                return
            if time.monotonic() >= deadline:
                raise RuntimeError("Saved Wi-Fi has not received an address (timed out)")
            time.sleep(1)
            send(port, frame(b"U", binding))
            if read(port, time.monotonic() + 3) != "WLAN1":
                raise RuntimeError("unexpected application or board")
            send(port, plan)
    if kind in (b"K", b"F"):
        line = read(port, time.monotonic() + 27)
        if line != ("FORGOT" if kind == b"F" else "SAVED linked=1 dhcp=1"):
            raise RuntimeError("Wi-Fi update failed")
        report(line)
        return
    if plan[4:5] in (b"D", b"E"):
        physical = plan[4:5] == b"E"
        if physical:
            if read(port, time.monotonic() + 3) != "TAP":
                raise RuntimeError("plan not accepted")
            report("TAP")
        deadline = time.monotonic() + (150 if physical else 12)
        bands, tones, levels = [], [], []
        frames = 0
        engine = io_ok = sync = False
        while True:
            line = read(port, deadline)
            if line == "ENDED":
                phases = list(range(6))
                if (not io_ok or not engine or physical != sync or tones != phases or
                        [i for i, _ in bands] != phases or bands != levels or
                        sum(n for _, n in bands) != frames * 320):
                    raise RuntimeError("missing DSP evidence")
                report(line)
                return
            if physical and not sync and line == "SYNC":
                sync = True
                report(line)
                continue
            if not re.fullmatch(r"(PROBE|LAG|IO|DSP|BAND|MEM|CODEC|TONE|LEVEL)( [a-z_]+=-?[0-9]+)+", line):
                raise RuntimeError("unexpected measurement")
            report(line)
            fields = {k: int(v) for k, v in re.findall(r"([a-z_]+)=(-?[0-9]+)", line)}
            if line.startswith("IO "):
                io_ok = " rx=550 " in line and line.endswith(" stop=0")
            elif line.startswith("DSP "):
                chunk = fields.get("chunk", 0)
                frames = fields.get("frames", 0)
                engine = (fields.get("physical") == int(physical) and fields.get("blocks") == 550
                          and fields.get("error") == 0 and 0 < chunk <= 512 and chunk % 8 == 0
                          and frames == 88000 // chunk * chunk // 320)
            elif line.startswith(("BAND ", "TONE ", "LEVEL ")):
                index = fields.get("i", -1)
                if line.startswith("BAND "):
                    bands.append((index, fields.get("out", -1)))
                elif line.startswith("TONE "):
                    tones.append(index)
                else:
                    n = fields.get("samples", 0)
                    if (n <= 0 or n % 320 or fields.get("clip") != 0 or
                            not 0 <= fields.get("hits", -1) <= n // 320):
                        raise RuntimeError("invalid uplink measurement")
                    levels.append((index, n))
    if plan[4:5] == b"W":
        if read(port, time.monotonic() + 25) != "WIFI linked=1 dhcp=1":
            raise RuntimeError("Wi-Fi not confirmed")
        report("WIFI linked=1 dhcp=1")
        return
    if read(port, time.monotonic() + 3) != "TAP":
        raise RuntimeError("plan not accepted")
    report("TAP")
    deadline = time.monotonic() + 180
    issued = active = audio_ok = measured = False
    while True:
        msg = read(port, deadline)
        if msg == "ENDED":
            report(msg)
            completed = active and audio_ok if kind in (b"C", b"L") else measured
            if not completed:
                raise RuntimeError("ended before active call or measurement")
            return
        if (msg == "ACTIVE" and issued) or (msg == "LIVE" and active):
            active = True
            # Bound diagnostic silence, never the duration of a healthy call.
            deadline = time.monotonic() + 35
            if msg == "ACTIVE":
                report(msg)
        elif msg.startswith("TICKET ") and kind in (b"C", b"L") and not issued:
            if not re.fullmatch(r"TICKET [0-9a-f]{16}", msg):
                raise RuntimeError("bad challenge")
            start = time.monotonic()
            ticket = get_ticket()
            if not re.fullmatch(r"[!-~]{1,512}", ticket) or time.monotonic()-start >= 29:
                raise ValueError("ticket")
            send(port, frame(b"T", msg[7:], ticket))
            issued = True
            deadline = time.monotonic() + 40
        elif re.fullmatch(r"(MEM|AUDIO|FRAMES|SLOT|LAG_HINT|BENCH)( [a-z_]+=| -?)[0-9]+( [a-z_]+=[0-9]+)*|LAG_UNKNOWN", msg):
            if msg.startswith("FRAMES "):
                measured = int(msg.split()[1]) >= 48000
            report(msg)
            if msg.startswith("AUDIO "):
                # The final state is normally Inactive (1) after device.hangup().
                # Worker failures are counted separately, even after recovery.
                fields = msg.split()
                audio_ok = ("active=1" in fields and "worker_fail=0" in fields
                            and ("error=1" in fields or "error=0" in fields))
                if not audio_ok:
                    raise RuntimeError("audio pipeline failure")


def main():
    warnings.simplefilter("error", getpass.GetPassWarning)
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("mode", choices=["display", "near", "sweep", "call", "wifi", "wifi-status", "forget-wifi", "acoustic", "dsp"])
    parser.add_argument("--port", required=True)
    parser.add_argument("--slot", choices=["ota_0", "ota_1"], required=True)
    parser.add_argument("--confirm-board", required=True, choices=list(ROUTES))
    parser.add_argument("--measured-ref-lead", type=int,
                        help="Operator-verified microphone and playback reference. Signed 24 kHz samples.")
    parser.add_argument("--ca", type=Path, help="Public PEM only")
    parser.add_argument("--confirm-forget", action="store_true",
                        help="Remove only the saved Botinkit-Voice station on the selected device")
    args = parser.parse_args()
    if args.confirm_forget != (args.mode == "forget-wifi"):
        parser.error("forget-wifi requires --confirm-forget; use this flag only when forgetting")
    if args.mode in ("forget-wifi", "wifi-status"):
        if args.confirm_board != ES3:
            parser.error("ES3C28P required")
        plan = frame(b"F" if args.confirm_forget else b"G", ES3 + "-" + args.slot)
    elif args.mode in ("dsp", "acoustic"):
        if args.confirm_board != ES3:
            parser.error("ES3C28P required")
        plan = frame(b"D" if args.mode == "dsp" else b"E", args.mode)
    elif args.mode == "wifi":
        if args.confirm_board != ES3 or not sys.stdin.isatty():
            parser.error("wifi requires an ES3C28P and an interactive terminal")
        plan = persist_plan(getpass.getpass("SSID: "), getpass.getpass("WPA2: "))
    elif args.mode == "call":
        if not sys.stdin.isatty() or args.measured_ref_lead is None or not args.ca:
            parser.error("call requires an interactive terminal, --ca and measured slot alignment")
        network = (None, None) if args.confirm_board == ES3 else (getpass.getpass("SSID: "), getpass.getpass("WPA2: "))
        plan = call_plan(args.measured_ref_lead, *network,
                         getpass.getpass("VFS wss://…/vfs: "), getpass.getpass("Device ID: "),
                         getpass.getpass("Approved NTP host: "), args.ca.read_text(encoding="ascii"), board=args.confirm_board)
    else:
        plan = {"display": None, "near": frame(b"N", "near"), "sweep": frame(b"P", "sweep")}[args.mode]
    import serial
    class StatusPort(serial.Serial):
        # pySerial's open() otherwise pulses the S3 USB-JTAG reset lines.
        def _update_dtr_state(self):
            pass

        def _update_rts_state(self):
            pass

    inspect = args.mode == "wifi-status" and sys.platform == "darwin"
    port_type = StatusPort if inspect else serial.Serial
    port = port_type(port=None, baudrate=115200, timeout=0.4, write_timeout=2, exclusive=True)
    if not inspect:
        port.dtr = port.rts = False
    port.port = args.port
    with port:
        if args.confirm_board == ES3:
            drain_startup(port)
        else:
            port.reset_input_buffer()
        session(port, args.slot, plan, lambda: getpass.getpass("One-call VFS ticket (< 29 s): "),
                board=args.confirm_board)


if __name__ == "__main__":
    try:
        main()
    except RuntimeError as error:
        sys.exit(str(error))
    except (ValueError, OSError, EOFError, KeyboardInterrupt, getpass.GetPassWarning):
        sys.exit("Stopped. Verify local setup, connection and ticket. End any active call on the device.")
