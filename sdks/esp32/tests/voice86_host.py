import hashlib
import importlib.util
import io
from pathlib import Path
import sys
import unittest

sys.dont_write_bytecode = True
spec = importlib.util.spec_from_file_location("host", Path(__file__).resolve().parents[1] / "voice86" / "host.py")
host = importlib.util.module_from_spec(spec)
spec.loader.exec_module(host)


class Link:
    def __init__(self, replies):
        self.replies = list(replies)
        self.sent = []

    def write(self, b):
        self.sent.append(b)
        return len(b)

    def readline(self):
        return self.replies.pop(0)


class Host(unittest.TestCase):
    def test_device_metrics_and_private_peer(self):
        status = b"BV86 voice86-b57p 0123456789abcdef call=0 slot=1 up=124 key=1 cue=2 mic=0 tx=458 probe=0 afe=0\n"
        self.assertIn("slot=1", host.exchange(Link([status]), "Q", []))
        measured = status.rstrip() + (b" la=41 ca=-515 sa=110 da=45 ma=125 ra=1490 xa=46 xb=47"
                                      b" lb=42 cb=-543 sb=98 db=-57 mb=110 rb=1498 mpp=987 rpp=3300 io=0"
                                      b" sent=76 wait=11 fail=0 chunk=256 full=2 stall=0\n")
        self.assertIn("cb=-543", host.exchange(Link([measured]), "Q", []))
        with self.assertRaises(ValueError):
            host.exchange(Link([measured.replace(b"ca=-515", b"ca=other")]), "Q", [])
        wire = Link([status, b"BV86 peer c0000201\n"])
        self.assertEqual(host.exchange(wire, "P", []), "192.0.2.1")
        with self.assertRaises(ValueError):
            host.exchange(Link([status, b"BV86 peer bad\n"]), "P", [])
        with self.assertRaises(ValueError):
            host.exchange(Link([status.replace(b"call=0", b"call=1")]), "P", [])

    def test_transport_memory_status(self):
        status = (b"BV86 voice86-b57p 0123456789abcdef call=1 slot=1 mic=1 dma=540"
                  b" dmafree=38400 dmamax=12288 oom=2 oomdma=1 vskip=3 emax=8100 nmax=700 vstack=4000\n")
        self.assertIn("dmafree=38400 dmamax=12288", host.exchange(Link([status]), "Q", []))
        with self.assertRaises(ValueError):
            host.exchange(Link([status.replace(b"oom=2", b"oom=bad")]), "Q", [])

    def test_detector_status(self):
        status = (b"BV86 voice86-b57p 0123456789abcdef call=0 slot=1 mic=0"
                  b" vd=1 vh=512 vn=1300 vs=910 ve=2 vu=8123\n")
        self.assertTrue(host.exchange(Link([status]), "Q", []).endswith("vu=8123"))
        self.assertIn("vd=0", host.exchange(Link([status.replace(b"vd=1", b"vd=0")]), "Q", []))
        with self.assertRaises(ValueError):
            host.exchange(Link([status[:-5]]), "Q", [])

    def test_no_wrong_board(self):
        wire = Link([b"BV16 es3c28p unknown\n"])
        with self.assertRaises(ValueError):
            host.exchange(wire, "K", [b"fixture", b"fake"])
        self.assertEqual(wire.sent, [b"BV86Q\x0d\x00voice86-b57p\x00"])

    def test_no_raw_passphrase(self):
        wire = Link([b"BV86 voice86-b57p 0123456789abcdef ip=0 call=0\n", b"BV86 WAIT dhcp\n", b"BV86 OK wifi\n"])
        key = host.derive(b"IEEE", "password")
        self.assertEqual(key, hashlib.pbkdf2_hmac("sha1", b"password", b"IEEE", 4096, 32).hex().encode())
        self.assertEqual(host.exchange(wire, "K", [b"IEEE", key]), "OK wifi")
        self.assertNotIn(b"password", wire.sent[-1])
        self.assertIn(key, wire.sent[-1])

    def test_no_reply_echo(self):
        wire = Link([b"BV86 voice86-b57p 0123456789abcdef ip=1 call=0\n", b"BV86 OK token-do-not-echo\n"])
        with self.assertRaises(ValueError) as cm:
            host.exchange(wire, "T", [b"1800000000", b"fake"])
        self.assertNotIn("token-do-not-echo", str(cm.exception))

    def test_tickets_and_certificates(self):
        self.assertEqual(host.parse_ticket(io.BytesIO(b"ephemeral\n")), b"ephemeral")
        for data in (b"", b"abc\ndef", b"x"*513, b"a b"):
            with self.assertRaises(ValueError):
                host.parse_ticket(io.BytesIO(data))
        with self.assertRaises(ValueError):
            host.route("wss://unit.invalid/vfs", "abc", b"-----BEGIN PRIVATE KEY-----")
        with self.assertRaises(ValueError):
            host.route("wss://unit.invalid/vfs?ticket=secret", "abc", b"-----BEGIN CERTIFICATE-----\nAA==\n-----END CERTIFICATE-----")
        with self.assertRaises(ValueError):
            host.derive(b"IEEE", "short")


class HostWindow(unittest.TestCase):
    idle = dict(slot=1, ip=1, route=1, ticket=0, mic=0, call=0, cue=0, local=0)
    q = b"BV86 voice86-b57p 0123456789abcdef ip=1 call=0 mic=0 local=0\n"
    peer = b"BV86 peer c0000201\n"

    def test_automatic_tickets(self):
        provided = iter([b"first", b"renewed", b"second", b"after-reconnect"])
        lease = host.TicketWindow("192.0.2.1", lambda: next(provided))
        wire = Link([self.q, self.peer, self.q, b"BV86 OK ticket\n"] * 4)
        # A flag left in RAM by a previous sender cannot prove freshness.
        held = dict(self.idle, ticket=1)
        self.assertEqual(lease.update(wire, held, 0), "issued")
        self.assertIsNone(lease.update(wire, held, 224))
        self.assertEqual(lease.update(wire, held, 225), "issued")
        self.assertIsNone(lease.update(wire, dict(self.idle, call=1), 550))
        self.assertEqual(lease.update(wire, self.idle, 551), "issued")
        self.assertIsNone(lease.update(wire, dict(held, ip=0), 552))
        self.assertEqual(lease.update(wire, held, 553), "issued")
        self.assertEqual([b.split(b"\0")[-2] for b in wire.sent if b.startswith(b"BV86T")],
                         [b"first", b"renewed", b"second", b"after-reconnect"])

    def test_service_recovers_without_press_or_audio(self):
        answers = iter([None, b"one-use"])
        lease = host.TicketWindow("192.0.2.1", lambda: next(answers))
        wire = Link([self.q, self.peer]*2 + [self.q, b"BV86 OK ticket\n"])
        self.assertEqual(lease.update(wire, self.idle, 0), "service_unavailable")
        self.assertIsNone(lease.update(wire, self.idle, 1))
        self.assertEqual(lease.update(wire, self.idle, 4), "issued")
        self.assertEqual([b[4:5] for b in wire.sent if not b.startswith(b"BV86Q")], [b"P", b"P", b"T"])

    def test_peer_and_capture_boundaries(self):
        lease = host.TicketWindow("192.0.2.2", self.fail)
        wire = Link([self.q, self.peer])
        for change in (dict(call=1), dict(mic=1), dict(cue=1), dict(local=1), dict(ip=0), dict(route=0)):
            self.assertIsNone(lease.update(wire, dict(self.idle, **change), 0))
        self.assertFalse(wire.sent)
        with self.assertRaises(ValueError):
            lease.update(wire, self.idle, 0)

    def test_partial_or_busy_does_not_end_lease(self):
        reply = self.q.rstrip() + b" slot=1 cue=2 route=1 ticket=0\n"
        busy = reply.replace(b"call=0", b"call=1")
        wire = Link([b"", self.q, reply, reply, self.peer, busy, reply, reply, self.peer, reply, b"BV86 OK ticket\n"])
        called = []
        def ticket():
            called.append(1)
            return b"unused"
        window = host.TicketWindow("192.0.2.1", ticket)
        for now in (0, 3, 6):
            self.assertEqual(window.poll(wire, now), "waiting_for_idle_status")
        self.assertEqual(len(called), 1)
        self.assertEqual(window.poll(wire, 9), "issued")
        self.assertEqual(sum(b.startswith(b"BV86T") for b in wire.sent), 1)

    def test_partial_line_and_explicit_rejections(self):
        reply = self.q.rstrip() + b" slot=1 cue=2 route=1 ticket=0\n"
        for partial in (reply.rstrip(), reply[:-6], b"boot message\n", b"\xff\n", b"BV86 FAIL status\n"):
            wire = Link([partial, reply, reply, self.peer, reply, b"BV86 OK ticket\n"])
            window = host.TicketWindow("192.0.2.1", lambda: b"renewed")
            self.assertEqual(window.poll(wire, 0), "waiting_for_idle_status")
            self.assertEqual([v[4:5] for v in wire.sent], [b"Q"])
            self.assertEqual(window.poll(wire, 3), "issued")
        for stale in (b"BV86 FAIL busy\n", b"BV86 FAIL pending\n", b"BV86 FAIL peer\n"):
            wire = Link([reply, reply, stale, reply, reply, self.peer, reply, b"BV86 OK ticket\n"])
            window = host.TicketWindow("192.0.2.1", lambda: b"next")
            self.assertEqual(window.poll(wire, 0), "waiting_for_idle_status")
            self.assertEqual(window.poll(wire, 3), "issued")
        for reject in (b"BV16 es3c28p unknown\n", b"BV86 FAIL target\n", b"BV86 another-board up=1\n"):
            with self.assertRaises(ValueError):
                host.TicketWindow("192.0.2.1", self.fail).poll(Link([reject]), 0)

    def test_lost_or_rejected_ticket_ack_requires_a_fresh_ticket(self):
        reply = self.q.rstrip() + b" slot=1 cue=0 route=1 ticket=0\n"
        for ack in (b"BV86 FAIL route\n", b"BV86 FAIL busy\n", b"BV86 OK ticket"):
            wire = Link([reply, reply, self.peer, reply, ack, reply, reply, self.peer, reply, b"BV86 OK ticket\n"])
            tickets = iter([b"first", b"next"])
            window = host.TicketWindow("192.0.2.1", lambda: next(tickets))
            self.assertEqual(window.poll(wire, 0), "waiting_for_idle_status")
            self.assertEqual(window.poll(wire, 3), "issued")
            self.assertEqual([b.split(b"\0")[-2] for b in wire.sent if b.startswith(b"BV86T")],
                             [b"first", b"next"])

    def test_station_mismatch_stops_assist(self):
        reply = self.q.rstrip() + b" slot=1 cue=0 route=1 ticket=0\n"
        wire = Link([reply, reply, self.peer])
        with self.assertRaises(ValueError):
            host.TicketWindow("192.0.2.2", self.fail).poll(wire, 0)

if __name__ == "__main__":
    unittest.main()
