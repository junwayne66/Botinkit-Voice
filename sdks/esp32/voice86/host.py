"""Local provisioning for installed Voice86 firmware. Never flashes or enumerates devices."""
import argparse
import getpass
import hashlib
import os
import socket
import ssl
import subprocess
from ipaddress import IPv4Address
from pathlib import Path
import re
import sys
import time
from urllib.parse import urlsplit
import warnings

BOARD = b"voice86-b57p"
STATUS = re.compile(r"BV86 voice86-b57p ([0-9a-f]{16}) (.+)")
FIELD = re.compile(r"(?:store|damaged|saved|ip|route|ticket|call|lag24|gaps|age|lis|heap|dma|dmafree|dmamax|oom|oomdma|dsp|slot|up|key|cue|mic|tx|probe|afe|[lcsdmrx][ab]|mpp|rpp|io|sent|wait|fail|chunk|full|stall|v[dhnseu]|vskip|emax|nmax|vstack|r[eflnsq]|rmax|t[eflpzc]|late|poll|mn|mnu|mnn|local|isolate|level|mv|wake|hits|cmd)=-?[0-9]+"
                   r"|state=(?:idle|local|offline|unavailable|audio_fault|power_blocked|ended|dialing|aligning|active|playing)")
OK = {"K": "OK wifi", "F": "OK forgotten", "R": "OK route", "T": "OK ticket"}


def derive(ssid, phrase):
    secret = phrase.encode("utf-8")
    if not 1 <= len(ssid) <= 32 or b"\x00" in ssid or not 8 <= len(secret) <= 63 or b"\0" in secret:
        raise ValueError("invalid WPA2 input")
    return hashlib.pbkdf2_hmac("sha1", secret, ssid, 4096, 32).hex().encode()


def route(uri, device, certificate):
    u = urlsplit(uri)
    if (not uri.startswith("wss://") or not u.hostname or u.username is not None
            or u.query or u.fragment or u.path != "/vfs" or any(x in uri for x in "@?#\\")
            or u.port == 0 or not re.fullmatch("[!-~]{1,256}", uri)
            or not re.fullmatch("[!-~]{1,80}", device)):
        raise ValueError("invalid WSS route")
    if (len(certificate) > 4096 or not re.fullmatch(
            rb"(?:-----BEGIN CERTIFICATE-----\r?\n[A-Za-z0-9+/=\r\n]+-----END CERTIFICATE-----\s*)+", certificate)):
        raise ValueError("public certificate required")
    return [uri.encode("ascii"), device.encode("ascii"), certificate]


def parse_ticket(stream):
    token = stream.read(515)
    if not re.fullmatch(rb"[!-~]{1,512}\r?\n?", token):
        raise ValueError("invalid ticket")
    return token.rstrip(b"\r\n")


def packet(op, fields):
    data = b"\0".join(fields) + b"\0"
    if len(data) > 4608 or any(not field or b"\0" in field for field in fields):
        raise ValueError("bad fields")
    return b"BV86" + op.encode("ascii") + len(data).to_bytes(2, "little") + data


class TrustChanged(ValueError):
    """Re-pair only through the explicit route command."""


class WaitForIdle(ValueError):
    """A poll or its nonce exchange overlapped a button press or USB timeout."""


def read_reply(wire):
    line = wire.readline()
    # A timeout can leave a syntactically valid prefix, even an apparent OK.
    if not line.endswith(b"\n") or not line.isascii() or not line.startswith(b"BV"):
        raise WaitForIdle("incomplete board response")
    reply = line.decode("ascii").strip()
    if reply in ("BV86 FAIL busy", "BV86 FAIL status", "BV86 FAIL pending",
                 "BV86 FAIL peer", "BV86 FAIL route"):
        raise WaitForIdle("board or network busy")
    return reply


def exchange(wire, op, fields):
    wire.write(packet("Q", [BOARD]))
    reply = read_reply(wire)
    if not reply.startswith("BV86 voice86-b57p "):
        raise ValueError("no matching Voice86 handshake")
    check = STATUS.fullmatch(reply)
    if not check or not all(FIELD.fullmatch(kv) for kv in check[2].split()):
        raise WaitForIdle("incomplete status")
    info = check[2]
    if op == "Q":
        return info
    if "call=0" not in info.split():
        raise WaitForIdle("call in progress")
    wire.write(packet(op, [check[1].encode("ascii")] + fields))
    reply = read_reply(wire)
    if op == "P":
        # Only the local provisioning process needs the exact VFS peer.
        peer = re.fullmatch(r"BV86 peer ([0-9a-f]{8})", reply)
        if not peer:
            raise ValueError("no active station address")
        return str(IPv4Address(bytes.fromhex(peer[1])))
    if op == "K" and reply == "BV86 WAIT dhcp":
        wire.timeout = 22
        reply = read_reply(wire)
    if reply != "BV86 " + OK[op]:
        raise ValueError("setup not acknowledged")
    return OK[op]


class TicketWindow:
    """One approved USB attachment. The board still needs a physical SW1 press."""
    def __init__(self, peer, issue):
        self.peer = peer
        self.issue = issue
        self.refresh = self.retry = self.wall_until = 0

    def poll(self, wire, now):
        try:
            fields = dict(kv.split("=", 1) for kv in exchange(wire, "Q", []).split())
            status = {k: int(fields[k]) for k in ("slot", "ip", "route", "call", "mic", "ticket", "local", "cue")}
            if status["slot"] != 1:
                raise ValueError("unexpected Voice86 slot")
            return self.update(wire, status, now)
        except (WaitForIdle, KeyError):
            # Missing busy flags never count as permission. Retry a fresh handshake.
            self.retry = now + 3
            return "waiting_for_idle_status"

    def update(self, wire, status, now):
        if not status["ip"] or not status["route"] or status["call"] or status["mic"]:
            self.refresh = 0
            return
        if status["local"] or status["cue"] == 1 or now < self.retry:
            return
        # The board exposes presence only. Never trust the lifetime of an inherited ticket.
        if status["ticket"] and now < self.refresh and time.time() < self.wall_until:
            return
        if exchange(wire, "P", []) != self.peer:
            raise ValueError("approved station changed")
        token = self.issue()
        if not token:
            self.retry = now + 3
            return "service_unavailable"
        exchange(wire, "T", [str(int(time.time())).encode("ascii"), token])
        # The Go issuer uses wall time. A sleeping Mac can pause its monotonic clock.
        self.refresh = now + 225
        self.wall_until = time.time() + 225
        return "issued"


def issue_for_listener(uri, issuer, device, runtime, certificate):
    """Only the explicitly provisioned, local VFS host may issue device tickets."""
    endpoint = urlsplit(uri)
    try:
        if (runtime / "vfs.crt").read_bytes() != certificate:
            raise TrustChanged("VFS certificate changed; re-pair the approved route")
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        ctx.load_verify_locations(cadata=certificate.decode("ascii"))
        with socket.create_connection((endpoint.hostname, endpoint.port or 443), timeout=1.5) as raw:
            with ctx.wrap_socket(raw, server_hostname=endpoint.hostname):
                pass
        proc = subprocess.run([str(issuer), "ticket", device], stdin=subprocess.DEVNULL,
                              stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=3,
                              env={"VFS_RUNTIME_DIR": str(runtime)})
    except (OSError, subprocess.TimeoutExpired):
        return None
    # Go prints 32 random bytes in unpadded base64url. Never install a partial response.
    if proc.returncode or not re.fullmatch(rb"[A-Za-z0-9_-]{43}\r?\n?", proc.stdout):
        return None
    return proc.stdout.rstrip(b"\r\n")


def assist(wire, args):
    runtime = Path(os.environ.get("VFS_RUNTIME_DIR", ""))
    if not args.issuer.is_absolute() or not runtime.is_absolute() or not 1 <= args.seconds <= 3600:
        raise ValueError("trusted VFS runtime, executable and bounded duration required")
    certificate = args.ca.read_bytes()
    route(args.uri, args.device, certificate)
    window = TicketWindow(str(args.peer), lambda: issue_for_listener(
        args.uri, args.issuer, args.device, runtime, certificate))
    end = time.monotonic() + args.seconds
    wall_end = time.time() + args.seconds
    while time.monotonic() < end and time.time() < wall_end:
        event = window.poll(wire, time.monotonic())
        if event:
            print(event, flush=True)
        time.sleep(0.5)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--port", required=True, help="explicit approved USB application port")
    sub = parser.add_subparsers(dest="cmd", required=True)
    sub.add_parser("status")
    sub.add_parser("wifi")
    sub.add_parser("forget-wifi").add_argument("--confirm", action="store_true", required=True)
    endpoint = sub.add_parser("route")
    endpoint.add_argument("--uri", required=True)
    endpoint.add_argument("--device", required=True)
    endpoint.add_argument("--ca", type=Path, required=True)
    sub.add_parser("ticket", help="one-time ticket on protected stdin only")
    live = sub.add_parser("assist", help="keep a preconfigured board ready on its trusted VFS host")
    live.add_argument("--peer", type=IPv4Address, required=True)
    live.add_argument("--uri", required=True)
    live.add_argument("--device", required=True)
    live.add_argument("--ca", type=Path, required=True)
    live.add_argument("--issuer", type=Path, required=True)
    live.add_argument("--seconds", type=int, required=True)
    a = parser.parse_args()
    op = {"status":"Q", "wifi":"K", "forget-wifi":"F", "route":"R", "ticket":"T", "assist":"assist"}[a.cmd]
    fields = []
    if op == "K":
        if not sys.stdin.isatty():
            raise ValueError("terminal required")
        warnings.simplefilter("error", getpass.GetPassWarning)
        ssid = input("Wi-Fi SSID ").encode()
        fields = [ssid, derive(ssid, getpass.getpass("WPA2 "))]
    elif op == "R":
        fields = route(a.uri, a.device, a.ca.read_bytes())
    elif op == "T":
        if sys.stdin.isatty():
            raise ValueError("protected pipe required")
        fields = [str(int(time.time())).encode("ascii"), parse_ticket(sys.stdin.buffer)]
    import serial
    # Explicit DTR/RTS transitions reset the S3 USB-JTAG port on macOS.
    # A status check must not drop an in-RAM call ticket.
    passive = sys.platform == "darwin"
    with serial.Serial(port=None, baudrate=115200, timeout=2, write_timeout=2,
                       exclusive=True, dsrdtr=passive, rtscts=passive) as wire:
        if not passive:
            wire.dtr = wire.rts = False
        wire.port = a.port
        wire.open()
        wire.reset_input_buffer()
        if a.cmd == "assist":
            assist(wire, a)
        else:
            print(exchange(wire, op, fields))


if __name__ == "__main__":
    try:
        main()
    except TrustChanged:
        sys.exit("VFS certificate changed. Verify and re-pair the approved route.")
    except (OSError, ValueError, KeyError, EOFError, ImportError, getpass.GetPassWarning):
        sys.exit("Voice86 setup failed. Check the application port, input and device status.")
