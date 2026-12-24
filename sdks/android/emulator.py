"""Provision an isolated, synthetic Android Emulator app against the Go simulator test binary."""
import argparse
import hmac
import json
import os
from pathlib import Path
import secrets
import socketserver
import subprocess
import tempfile
import time
from urllib.parse import urlsplit


def adb(*args, data=None):
    return subprocess.run(['adb','-s',serial,*args], input=data, capture_output=True, timeout=8, check=True).stdout


def push_private(name, data):
    adb('shell','-T',f"run-as dev.vfs.demo sh -c 'umask 077; mkdir -p files; cat >files/{name}'",data=data)


class Ticket(socketserver.StreamRequestHandler):
    def handle(self):
        self.request.settimeout(2)
        cap, _, action=self.rfile.readline(100).strip().partition(b' ')
        if not hmac.compare_digest(cap,secret) or action not in (b'issue',b'resume'):
            return
        path=folder/'ticket'
        path.unlink(missing_ok=True)
        (folder/action.decode()).touch()
        for _ in range(90):
            if path.exists():
                ticket=path.read_bytes()
                path.unlink()
                self.wfile.write(ticket+b'\n')
                return
            time.sleep(.02)


def connect(broker):
    info=folder/'connect.json'
    for _ in range(200):
        if info.exists():
            break
        if vfs.poll() is not None:
            raise RuntimeError("Go VFS not running")
        time.sleep(.05)
    cfg=json.loads(info.read_bytes())
    url=urlsplit(cfg['url'])
    assert url.hostname=='127.0.0.1' and url.scheme=='wss' and cfg['live']==bool(opts.pair)
    adb('reverse','tcp:19445',f'tcp:{url.port}')
    adb('reverse','tcp:19446',f'tcp:{broker.server_address[1]}')
    push_private('ca',(folder/'ca.pem').read_bytes())
    if opts.pair:
        for name in ('1.pcm','q2.pcm'):
            push_private(name,(opts.pair/name).read_bytes())
    mode='live' if opts.pair else ('native' if opts.native_clock else 'offline')
    push_private('local',f"{mode}\n{cfg['device']}\n".encode()+secret+b'\n')
    print("AVD ready",mode,flush=True)
    broker.timeout=1
    while vfs.poll() is None:
        broker.handle_request()


if __name__=='__main__':
    os.umask(0o077)
    parser=argparse.ArgumentParser()
    parser.add_argument('vfs',type=Path)
    parser.add_argument('--pair',type=Path,help='approved synthetic PCM directory for an isolated live test')
    parser.add_argument('--native-clock',action='store_true',help='pace synthetic PCM by virtual AudioRecord (always on for live)')
    opts=parser.parse_args()
    serial=os.environ['ANDROID_SERIAL']
    if not serial.startswith('emulator-') or adb('shell','getprop','ro.kernel.qemu').strip()!=b'1':
        raise SystemExit("Emulator only")
    secret=secrets.token_hex(32).encode()
    with tempfile.TemporaryDirectory() as tmp, socketserver.TCPServer(('127.0.0.1',0),Ticket) as broker:
        folder=Path(tmp)
        env=dict(os.environ,VFS_TEST_ESP32_SIM_DIR=tmp,VFS_TEST_ESP32_SIM_LIVE=str(int(bool(opts.pair))))
        vfs=subprocess.Popen([opts.vfs.absolute(),'-test.run=^TestESP32Simulator$','-test.timeout=0','-test.v'],env=env)
        try:
            connect(broker)
        except KeyboardInterrupt:
            pass
        finally:
            (folder/'stop').touch()
            vfs.wait(timeout=10)
