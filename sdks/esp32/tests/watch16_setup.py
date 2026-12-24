"""Synthetic USB stream, using the real host encoder and firmware decoder."""
import io
from functools import partial
from pathlib import Path
import subprocess
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "watch16"))
import host  # noqa: E402
from host import frame, read  # noqa: E402

BOARD = sys.argv[3] if len(sys.argv) > 3 else host.BOARD
call_plan = partial(host.call_plan, board=BOARD)
session = partial(host.session, board=BOARD)

CERT = "-----BEGIN CERTIFICATE-----\n" + "a" * 4000 + "\n-----END CERTIFICATE-----"
ARGS = ["测试", "nopassword", "wss://demo.invalid/vfs", "demo", "clock.invalid", CERT]
SLOT = sys.argv[2]
BINDING = BOARD + "-" + SLOT
OTHER = BOARD + ("-ota_1" if SLOT=="ota_0" else "-ota_0")
ACK = "BV16 " + BINDING + "\nDISPLAY\n"
TICKET = "0123456789abcdef"


class Cable(io.BytesIO):
    def __init__(self, replies, split=192):
        super().__init__(replies.encode())
        self.split = split
        self.sent = []
        self.empty = True

    def write(self, payload):
        self.sent.append(payload)
        return len(payload)

    def read_until(self, size):
        self.empty = not self.empty
        if self.empty:
            return b""
        line = self.readline(min(size, self.split))
        assert line, "unexpected wait"
        return line


def main(decoder):
    raw = []
    setup = b"A" if BOARD == host.ES3 else b"B"
    try:
        read(Cable(""), time.monotonic() - 1)
    except TimeoutError:
        pass
    else:
        raise AssertionError("expired USB deadline")
    standby = f"READY {BINDING} frame=1 touch_ready=1 codec_boot_ack=1 taps=0 plan=0"
    if BOARD == host.ES3:
        prefix = "ESP-ROM:esp32s3\nrst:0x15 (USB_UART_CHIP_RESET)\n" + "a"*350 + "\nDISPLAY\n"
        cable = Cable(prefix + ACK + standby + "\n", split=3)
        host.drain_startup(cable)
        statuses = []
        session(cable, SLOT, None, None, statuses.append)
        assert statuses == ["DISPLAY", standby]
        assert cable.sent == [frame(op, BINDING) for op in (b"Q", b"B", b"S")]
        for field in ("frame=1", "touch_ready=1", "codec_boot_ack=1", "plan=0"):
            bad = standby.replace(field, field[:-1] + str(1-int(field[-1])))
            try:
                session(Cable(ACK + bad + "\n"), SLOT, None, None, lambda _: None)
            except RuntimeError:
                continue
            raise AssertionError(field)
        print("PASS ES3 startup, display only, four negative hardware/status replies")
        saved = host.persist_plan("demo-network", "test-only")
        assert b"test-only" not in saved and saved[4:5] == b"K"
        replay = host.call_plan(29, None, None, *ARGS[2:], board=BOARD)
        assert replay[4:5] == b"L" and b"demo-network" not in replay
        bad = [frame(b"K", "demo-network", v) for v in ("z"*64, "a"*63, "a"*65)]
        bad += [frame(b"K", "a"*33, "a"*64), frame(b"K", "x","a"*64,"trailing")]
        case = subprocess.run([decoder], input=saved + replay + b"".join(bad),
                              capture_output=True, check=True)
        assert case.stdout.splitlines() == [b"SAVE", b"SAVEDCALL 29"] + [b"REJECT"]*len(bad)
        new_ack = ACK.replace("DISPLAY", "WLAN1")
        for plan, reply in [(saved,"SAVED linked=1 dhcp=1"), (frame(b"F", BINDING),"FORGOT"),
                            (frame(b"G",BINDING),"NET store=1 saved=1 auto=1 linked=1 dhcp=1 reason=0 reset=1 up_ms=3784")]:
            cable = Cable(new_ack + reply + "\n", split=3)
            notes=[]
            session(cable,SLOT,plan,None,notes.append)
            assert cable.sent == [frame(b"Q",BINDING),frame(b"U",BINDING),plan]
            assert notes == ["WLAN1",reply] and all("demo-network" not in line for line in notes)
        for body in (ACK, ACK.replace("DISPLAY", "REJECT board"), new_ack.replace(BINDING,OTHER)):
            old = Cable(body)
            try:
                session(old,SLOT,saved,None,lambda _: None)
            except RuntimeError:
                assert saved not in old.sent
            else:
                raise AssertionError("credentials sent before board and storage capability check")
        waiting = "NET store=1 saved=1 auto=1 linked=0 dhcp=0 reason=0 reset=1 up_ms=500"
        online = "NET store=1 saved=1 auto=1 linked=1 dhcp=1 reason=0 reset=1 up_ms=3250"
        reconnect = Cable(new_ack + waiting + "\nWLAN1\n" + online + "\n")
        notes = []
        session(reconnect,SLOT,frame(b"G",BINDING),None,notes.append)
        assert notes[-1] == online
        assert [msg[4:5] for msg in reconnect.sent] == [b"Q", b"U", b"G", b"U", b"G"]
        for invalid in ("NET store=0 saved=0 auto=0 linked=0 dhcp=0 reason=0 reset=1 up_ms=810", waiting):
            from unittest.mock import patch
            with patch.object(host.time, "monotonic", return_value=0) as now:
                def expire(line):
                    if line.startswith("NET "):
                        now.return_value = 25
                try:
                    session(Cable(new_ack + invalid + "\n"),SLOT,frame(b"G",BINDING),None,expire)
                except RuntimeError as exc:
                    assert "storage" in str(exc) or "timed out" in str(exc)
                else:
                    raise AssertionError("unavailable storage or DHCP timeout reported as ready")
        failed = Cable(new_ack + "FAIL storage_uncertain\n")
        try:
            session(failed, SLOT, saved, None, lambda _: None)
        except RuntimeError as exc:
            assert str(exc) == "FAIL storage_uncertain"
        else:
            raise AssertionError("storage failure reported saved")
        call = Cable(new_ack+"TAP\nTICKET "+TICKET+"\nACTIVE\nAUDIO active=1 worker_fail=0 error=1\nENDED\n")
        session(call,SLOT,replay,lambda:"synthetic",lambda _:None)
        assert call.sent[-1]==frame(b"T", TICKET, "synthetic")
        print("PASS bound saved network, wrong capability, invalid key, status, forget and saved-network call")
        profile = host.wifi_plan("demo-network", "test-only")
        packets = [profile, frame(b"W", "demo-network", "short"), frame(b"W", "a"*33, "test-only"),
                   frame(b"W", "demo-network", "test-only", "more"), frame(b"W", "demo-network", "a"*64)]
        result = subprocess.run([decoder], input=b"".join(packets), capture_output=True, check=True)
        assert result.stdout.splitlines() == [b"WIFI"] + [b"REJECT"]*4
        cable = Cable(ACK + "WIFI linked=1 dhcp=1\n")
        events = []
        session(cable, SLOT, profile, None, events.append)
        assert events == ["DISPLAY", "WIFI linked=1 dhcp=1"]
        assert cable.sent == [frame(b"Q", BINDING), frame(b"A", BINDING), profile]
        for init in ("BV16 "+OTHER+"\n", ACK.replace("DISPLAY", "REJECT board")):
            bad = Cable(init)
            try:
                session(bad, SLOT, profile, None, events.append)
            except RuntimeError:
                assert profile not in bad.sent
            else:
                raise AssertionError("Wi-Fi before matching the target")
        print("PASS Wi-Fi only, invalid records and wrong-target protection")
        for op,mode,tap in [(b"D","dsp",""),(b"E","acoustic","TAP\n")]:
            data = frame(op, mode)
            engine = f"DSP physical={int(bool(tap))} chunk=256 lead=12 blocks=550 frames=274 error=0 max_us=1\n"
            counts = (4800, 19200, 20800, 12800, 20800, 9280)
            measurements = "".join(
                f"BAND i={i} out={n} m=10 r=9 aec=2 ns=1 first=-1 after=-1\n"
                f"TONE i={i} mic=1 aec=1 ns=1\n"
                f"LEVEL i={i} samples={n} rms=3 peak=4 clip=0 max_frame=3 hits=0 tone=2 start=-1\n"
                for i, n in enumerate(counts))
            io = "IO rx=550 tx=132000 dma=1100 peak_queue=2 max_gap_us=1740 stop=0\n"
            sync = "CODEC mic=26 scale=7\nSYNC\n" if tap else ""
            reply = ACK + tap + sync + io + engine + measurements + "ENDED\n"
            cable = Cable(reply, split=4)
            statuses = []
            session(cable, SLOT, data, None, statuses.append)
            assert statuses[-1] == "ENDED" and ("TAP" in statuses) == bool(tap)
            assert cable.sent == [frame(b"Q", BINDING), frame(b"A", BINDING), data]
            for broken in [reply.replace(engine, ""), reply.replace("BAND i=2", "BAND i=1"),
                           reply.replace("LEVEL i=3", "LEVEL i=2"),
                           reply.replace("samples=12800", "samples=320"),
                           reply.replace("TONE i=0 mic=1 aec=1 ns=1\n", ""),
                           reply.replace("hits=0", "hits=99"), reply.replace("clip=0", "clip=1"),
                           reply[:reply.index("LEVEL i=5")] + "ENDED\n",
                           reply.replace(io, "SYNC\n" + io),
                           reply.replace("error=0", "error=8"), reply.replace("blocks=550", "blocks=200"),
                           reply.replace("stop=0", "stop=4"), reply.replace("frames=274", "frames=0"),
                           reply.replace(f"physical={int(bool(tap))}", f"physical={int(not tap)}")]:
                try:
                    session(Cable(broken), SLOT, data, None, lambda _: None)
                except RuntimeError:
                    continue
                raise AssertionError("partial or mislabeled audio diagnostics")
        print("PASS DSP and tap-only on-device diagnostics, incomplete and mislabelled results rejected")
    summary = "AUDIO active=1 error=1 gaps=0 worker_fail=0\n"
    active = "TAP\nTICKET " + TICKET + "\nACTIVE\nLIVE\n" + summary + "ENDED\n"
    limit = 119 if BOARD == host.ES3 else 480
    for rejected in (-limit-1, limit+1):
        try:
            call_plan(rejected, *ARGS)
        except ValueError:
            continue
        raise AssertionError("out-of-range reference accepted before provisioning")
    for plan, reply in [
        (None, ""), (frame(b"N", "near"), "TAP\nFRAMES 48000 elapsed_ms=2000\nLAG_UNKNOWN\nENDED\n"),
        (frame(b"P", "sweep"), "TAP\nFRAMES 48000 elapsed_ms=2000\nSLOT 1 peak=1024 clips=0 power_sum=123\nLAG_HINT -6\nENDED\n"),
        (call_plan(limit, *ARGS), active), (call_plan(-limit, *ARGS), active)
    ]:
        if plan is None and BOARD == host.ES3:
            reply = standby + "\n"
        cable = Cable(ACK + reply, split=3)
        events = []
        session(cable, SLOT, plan, lambda: "synthetic", events.append)
        assert events[-1] == (("DISPLAY" if BOARD != host.ES3 else standby) if plan is None else "ENDED")
        assert not any(TICKET in s or "synthetic" in s or "nopassword" in s for s in events)
        assert cable.sent[1] == frame(b"B" if plan is None else setup, BINDING)
        raw += cable.sent[:2] if plan is None else cable.sent
    events = []
    session(Cable(ACK + "TAP\nFRAMES 48017 elapsed_ms=2001\nENDED\n", split=1),
            SLOT, frame(b"N", "near"), None, events.append)
    assert events[-1] == "ENDED"
    for kind, replies, writes in [
        ("old_binding", "BV16 " + BOARD + "\n", 1),
        ("wrong_slot", "BV16 " + OTHER + "\n", 1),
        ("unrecognized", "NOT_EVAL\n", 1), ("FAIL target", "FAIL target\n", 1),
        *((reason, ACK.replace("DISPLAY", reason), 2)
          for reason in ("FAIL board", "FAIL stack", "FAIL screen")),
        ("expired", ACK + "TAP\nEXPIRED\n", 3), ("cancel", ACK + "TAP\nENDED\n", 3),
        ("challenge", ACK + "TAP\nTICKET invalid\n", 3),
        ("audio", ACK + active.replace("error=1", "error=10"), 4),
        ("fault", ACK + active.replace("worker_fail=0", "worker_fail=1"), 4),
        ("join", ACK + active.replace(summary, "FAIL dsp_join\n"), 4),
        ("missing", ACK + active.replace(summary, ""), 4),
        ("truncated", "x"*192, 1),
        ("short", ACK + "TAP\nFRAMES 47999 elapsed_ms=1999\nENDED\n", 3)
    ]:
        cable = Cable(replies, split=2)
        try:
            session(cable, SLOT, call_plan(0, *ARGS), lambda: "synthetic", lambda _: None)
        except RuntimeError as exc:
            assert len(cable.sent) == writes, kind
            if kind.startswith("FAIL "):
                assert str(exc) == kind, (kind, exc)
                assert cable.sent == [frame(op, BINDING) for op in (b"Q", setup)[:writes]], kind
        else:
            raise AssertionError(kind)
    for i, value in [(0, "x"*33), (1, "tiny"), (2, "ws://demo.invalid/vfs"),
                     (2, "wss://demo.invalid/vfs?auth=none"), (3, "cr\r\n"),
                     (4, ""), (5, CERT+"PRIVATE KEY")]:
        args = ARGS.copy()
        args[i] = value
        try:
            call_plan(0, *args)
        except ValueError:
            continue
        raise AssertionError(i)
    route = host.ROUTES[BOARD]
    other_route = host.ROUTES[host.BOARD if BOARD == host.ES3 else host.ES3]
    raw += [b"junkBV16C\0\0", b"BV16C\xff\xff", frame(b"B", "other"),
            frame(b"C", "unverified", "0", *ARGS), frame(b"C", other_route, "0", *ARGS), frame(b"C", route, str(limit+1), *ARGS), frame(b"C", route, str(-limit-1), *ARGS),
            frame(b"C", route, "1", *ARGS, "extra"), frame(b"T", "wrong", "synthetic"),
            frame(b"T", TICKET, "synthetic", "extra"), frame(b"B", BOARD), frame(b"B", OTHER), frame(b"B", BINDING)]
    result = subprocess.run([decoder], input=b"".join(raw), stdout=subprocess.PIPE, check=True)
    assert result.stdout.decode().splitlines() == [
        "QUERY", "BOARD", "QUERY", "BOARD", "NEAR", "QUERY", "BOARD", "SWEEP",
        "QUERY", "BOARD", f"CALL {limit}", "TICKET", "QUERY", "BOARD", f"CALL {-limit}", "TICKET",
        "INVALID", "INVALID", *(["REJECT"]*10), "BOARD"]
    print("PASS watch16", BOARD, SLOT, "slot guard, USB empty reads and timeout, 6 fragmented flows, 16 aborts (4 startup reasons), 7 input rejections, 29 firmware frame outcomes")


if __name__ == "__main__":
    main(sys.argv[1])
