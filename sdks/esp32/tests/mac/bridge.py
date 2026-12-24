"""Display the C++ framebuffer and play PCM on loopback. No browser capture."""
import argparse
import asyncio as aio
import hashlib
import json
import os
from pathlib import Path
import re
import signal
import ssl
import subprocess
import tempfile
import time
from urllib.parse import urlparse

from websockets.asyncio.client import connect
from websockets.asyncio.server import serve
from websockets.exceptions import ConnectionClosed
from websockets.http11 import Response
from websockets.datastructures import Headers

HERE = Path(__file__).resolve().parent
DEMO = ['我想去', '北京，怎么走？', '嗯', '为什么', '先听我说', '今天下午我准备去公园']
PAIR = {'1.pcm': '17306fefda5ccf8da9222433960b506a86af47a4eb28a4bd9eb76f3d69bde371',
        'q2.pcm': 'e8f78f9dc391d0873fcf9ff72cf84fe195f2cfdac345c64b35a787d5455d406c'}
DELTA = 'conversation.item.input_audio_transcription.'
FILES = {'/': ('index.html', 'text/html'), '/app.js': ('app.js', 'text/javascript'),
         '/speaker.js': ('speaker.js', 'text/javascript')}


def fixtures(folder, fixed):
    if fixed:
        values = []
        for name, digest in PAIR.items():
            data = (fixed / name).read_bytes()
            if hashlib.sha256(data).hexdigest() != digest:
                raise ValueError('expected the approved synthetic pair')
            values.append(data)
        return values
    values = []
    for phrase in DEMO:
        out = folder / 'sample.aiff'
        subprocess.run(['say', '-v', 'Tingting', '-o', out, phrase], check=True)
        data = subprocess.check_output(['ffmpeg', '-v', 'error', '-i', out, '-ac', '1',
                                        '-ar', '16000', '-f', 's16le', '-'])
        out.unlink()
        if len(data) < 3200:
            raise ValueError('empty speech fixture')
        values.append(data)
    return values


async def wait_file(path):
    async with aio.timeout(6):
        while not path.exists():
            await aio.sleep(.01)
    return path.read_text()


class Console:
    def __init__(self, browser, folder, args, samples):
        self.browser, self.folder, self.args, self.samples = browser, folder, args, samples
        self.queue = aio.Queue(64)
        self.net = self.reader = self.host = None
        self.origin = time.monotonic()
        # Epoch and block size can both repeat. Never reuse an audio receipt on this socket.
        self.serial = 0

    async def notify(self, kind, **data):
        await self.browser.send(json.dumps(dict(kind=kind, **data)))

    async def read_socket(self, source):
        try:
            async for packet in source:
                await self.queue.put((source, packet))
        except ConnectionClosed:
            pass
        await self.queue.put((source, None))

    async def dial(self, resume=False):
        info = json.loads(await wait_file(self.folder / 'connect.json'))
        if urlparse(info['url']).hostname != '127.0.0.1' or info['live'] != bool(self.args.pair):
            raise ValueError('unexpected test target')
        (self.folder / ('resume' if resume else 'issue')).touch()
        ticket = self.folder / 'ticket'
        head = {'Device-Id': info['device'], 'Authorization': 'Bearer ' + await wait_file(ticket)}
        ticket.unlink()
        self.net = await connect(info['url'], subprotocols=['vfs.v1'], additional_headers=head,
                                 ssl=ssl.create_default_context(cafile=info['ca']), proxy=None,
                                 open_timeout=4, close_timeout=1, compression=None, max_size=4096)
        if self.net.subprotocol != 'vfs.v1':
            raise ValueError('unexpected subprotocol')
        self.reader = aio.create_task(self.read_socket(self.net))
        await self.command('open')

    async def disconnect(self):
        if self.reader:
            self.reader.cancel()
            await aio.gather(self.reader, return_exceptions=True)
            self.reader = None
        if self.net:
            await self.net.close()
            self.net = None

    async def reset(self):
        await self.disconnect()
        if self.host:
            self.host.stdin.close()
            await self.host.wait()
            self.host = None
        self.capture = self.muted = self.active = False
        self.flush = self.index = self.uplink = 0
        self.feed = b''
        self.allow_at = 0
        self.pending = []
        self.host = await aio.create_subprocess_exec(
            self.args.host, stdin=aio.subprocess.PIPE, stdout=aio.subprocess.PIPE,
            limit=262144, env={'LANG': 'C'})
        await self.notify('idle', samples=['合成样本 A · 第一轮', '合成样本 A · 第二轮']
                          if self.args.pair else DEMO, live=bool(self.args.pair))
        await self.command('step')

    async def command(self, instruction):
        now = int(1000 * (time.monotonic() - self.origin))
        self.host.stdin.write(f'{now} {instruction}\n'.encode())
        await self.host.stdin.drain()
        button = None
        while True:
            line = (await self.host.stdout.readline()).split()
            if not line or line[0] == b'err':
                raise RuntimeError('C++ session ended')
            op = line[0]
            if op == b'ok':
                flush, cap, muted = map(int, line[1:])
                if flush != self.flush:
                    self.flush = flush
                    self.pending.clear()
                    await self.notify('flush')
                if (bool(cap), bool(muted)) != (self.capture, self.muted):
                    self.capture, self.muted = bool(cap), bool(muted)
                    await self.notify('capture', on=self.capture, muted=self.muted, frames=self.uplink)
                return button
            if op == b'button':
                button = line[1].decode()
            elif op == b'screen':
                await self.browser.send(bytes.fromhex(line[1].decode()))
            elif op == b'play':
                epoch = int(line[1])
                pcm = bytes.fromhex(line[2].decode())
                if len(self.pending) >= 40:
                    raise RuntimeError('audio sink stalled')
                self.serial += 1
                self.pending.append((self.serial, epoch, len(pcm)//2))
                await self.browser.send(self.serial.to_bytes(4, 'little') + pcm)
            elif op in (b'audio', b'text'):
                data = bytes.fromhex(line[1].decode())
                if op == b'audio':
                    self.uplink += 1
                    await self.net.send(data)
                else:
                    msg = json.loads(data)
                    if msg['type'] == 'playback.stopped':
                        await self.notify('stop', reason=msg['reason'], played=msg['played_ms'])
                    await self.net.send(data.decode())

    async def server_event(self, packet):
        if isinstance(packet, bytes):
            await self.command('audio ' + packet.hex())
            return
        e = json.loads(packet)
        kind = e['type']
        await self.command('text ' + packet.encode().hex())
        if kind in ('session.ready', 'conversation.started'):
            self.active = True
        if kind.startswith(DELTA) or kind in (
            'session.ready', 'conversation.started', 'turn.committed', 'response.created',
            'conversation.response_policy', 'response.done', 'output_audio_buffer.clear',
            'response.output_audio_transcript.delta', 'barge_in.decision', 'error'):
            keys = ('text', 'delta', 'purpose', 'status', 'policy', 'revision', 'turn_id',
                    'trigger_silence_ms', 'action', 'epoch', 'code')
            await self.notify(kind.removeprefix(DELTA), **{k:e[k] for k in keys if k in e})

    async def control(self, message):
        if not isinstance(message, str):
            return
        if re.fullmatch(r'(down|up) (?:[0-9]{1,2}|1[0-9]{2}|2[0-3][0-9]) (?:[0-9]{1,2}|1[0-9]{2}|2[0-3][0-9])', message):
            click = await self.command(message)
            if click:
                await self.notify('button', name=click, frames=self.uplink)
            if click == 'accept':
                await self.dial()
            elif click == 'hangup':
                await self.command('bye')
                await self.reset()
            elif click == 'mute' and self.feed:
                # A partial scripted utterance can't be continued on a new input epoch.
                self.feed = b''
                await self.notify('partial-muted')
        elif message == 'next' and self.capture and self.index < len(self.samples):
            if not self.feed and time.monotonic() >= self.allow_at:
                self.feed = self.samples[self.index]
                self.index += 1
                await self.notify('input', index=self.index)
        elif message == 'resume' and self.active and not self.feed:
            self.active = False
            await self.command('lost')
            await self.disconnect()
            await self.notify('offline')
            await aio.sleep(.25)
            await self.dial(True)
        elif message.startswith('drain ') and self.pending:
            serial, epoch, n = self.pending[0]
            if message == f'drain {serial}':
                self.pending.pop(0)
                await self.command(f'drain {epoch} {n}')

    async def run(self):
        client = aio.create_task(self.read_socket(self.browser))
        try:
            await self.reset()
            tick = time.monotonic()
            while True:
                if time.monotonic() >= tick:
                    await self.command('step')
                    if self.capture:
                        frame = self.feed[:640].ljust(640,b'\0')
                        await self.command('pcm ' + frame.hex())
                        if self.feed:
                            self.feed = self.feed[640:]
                            if not self.feed:
                                self.allow_at = time.monotonic() + .8
                    if self.allow_at and time.monotonic() >= self.allow_at:
                        self.allow_at = 0
                        await self.notify('available')
                    tick = max(tick + .020, time.monotonic() + .002)
                try:
                    async with aio.timeout(max(.001,tick-time.monotonic())):
                        source, item = await self.queue.get()
                except TimeoutError:
                    continue
                if source is self.browser:
                    if item is None:
                        break
                    await self.control(item)
                elif source is self.net:
                    if item is None:
                        raise RuntimeError('connection closed')
                    await self.server_event(item)
        finally:
            client.cancel()
            await aio.gather(client, return_exceptions=True)
            await self.disconnect()
            if self.host:
                self.host.stdin.close()
                await self.host.wait()


async def main(args):
    authority = f'127.0.0.1:{args.port}'
    origin = 'http://' + authority
    busy = False
    stop = aio.Event()
    for sig in (signal.SIGINT, signal.SIGTERM):
        aio.get_running_loop().add_signal_handler(sig, stop.set)

    async def request(conn, req):
        if req.headers.get('Host') != authority:
            return conn.respond(403, 'forbidden')
        if req.path == '/panel' and req.headers.get('Upgrade','').lower() == 'websocket':
            return None
        if req.path == '/favicon.ico':
            return Response(204, 'No Content', Headers({'Connection':'close'}))
        if req.path not in FILES:
            return conn.respond(404, 'not found')
        name, mime = FILES[req.path]
        data = (HERE / name).read_bytes()
        headers = Headers({'Content-Type':mime+'; charset=utf-8', 'Content-Length':str(len(data)),
                           'Connection':'close','Cache-Control':'no-store',
                           'Permissions-Policy':'microphone=(), camera=()',
                           'Content-Security-Policy':"default-src 'self'; connect-src ws://"+authority+"; style-src 'unsafe-inline'; frame-ancestors 'none'"})
        return Response(200, 'OK', headers, data)

    async def handle(browser):
        nonlocal busy
        if busy:
            await browser.send('{"kind":"busy"}')
            return
        busy = True
        try:
            await Console(browser, folder, args, samples).run()
        except ConnectionClosed:
            pass
        except Exception as exc:
            print('session:', type(exc).__name__, flush=True)
            await browser.send('{"kind":"failure"}')
        finally:
            busy = False

    with tempfile.TemporaryDirectory(prefix='vfs-sim-') as d:
        folder = Path(d)
        samples = fixtures(folder, args.pair)
        env = {k:os.environ[k] for k in ('PATH','HOME','LANG','TMPDIR') if k in os.environ}
        if args.pair:
            env.update({k:os.environ[k] for k in ('VOICE_BASE_URL','VOICE_API_KEY','VFS_ZIP_WS','VFS_QWEN_POST')})
            env['VFS_TEST_ESP32_SIM_LIVE'] = '1'
        env['VFS_TEST_ESP32_SIM_DIR'] = d
        gw = await aio.create_subprocess_exec(args.vfs, '-test.run=^TestESP32Simulator$',
                                              '-test.timeout=0', env=env, cwd=d)
        try:
            await wait_file(folder/'connect.json')
            async with serve(handle,'127.0.0.1',args.port,origins=[origin],process_request=request,
                             compression=None,max_size=128,close_timeout=1,server_header=None):
                print(origin, flush=True)
                await stop.wait()
        finally:
            (folder/'stop').touch()
            await gw.wait()


if __name__ == '__main__':
    p = argparse.ArgumentParser()
    p.add_argument('--host', type=Path, required=True)
    p.add_argument('--vfs', type=Path, required=True)
    p.add_argument('--port', type=int, default=18984)
    p.add_argument('--pair', type=Path, help='explicit live test with two digest-pinned synthetic files')
    aio.run(main(p.parse_args()))
