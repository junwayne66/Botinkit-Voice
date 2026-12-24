"""极简 WebSocket 协议层（RFC 6455），仅依赖 Python 标准库。

用途：让后台服务在没有任何第三方依赖的机器上也能直接运行。
只实现本项目需要的部分：文本/二进制帧、分片、掩码、ping/pong、关闭握手。
"""

from __future__ import annotations

import asyncio
import base64
import contextlib
import hashlib
import os
import ssl
import struct
from urllib.parse import urlsplit

GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

OP_CONT = 0x0
OP_TEXT = 0x1
OP_BINARY = 0x2
OP_CLOSE = 0x8
OP_PING = 0x9
OP_PONG = 0xA

MAX_PAYLOAD = 4 * 1024 * 1024  # 单帧上限，防止异常载荷耗尽内存
MAX_MESSAGE = 8 * 1024 * 1024  # 分片消息总上限


class WSError(Exception):
    """协议错误。"""


class WSHandshakeError(WSError):
    """上游拒绝握手（HTTP 状态非 101），保留状态码与响应头便于分类提示。"""

    def __init__(self, status: int, reason: str = "", headers: dict | None = None):
        self.status = status
        self.reason = reason
        self.headers = headers or {}
        super().__init__(f"上游握手失败：HTTP {status} {reason}".strip())


class WSClosed(Exception):
    """对端已关闭连接。"""

    def __init__(self, code: int = 1000, reason: str = ""):
        super().__init__(f"closed {code} {reason}".strip())
        self.code = code
        self.reason = reason


def _mask(payload: bytes, key: bytes) -> bytes:
    if not payload:
        return b""
    repeated = key * (len(payload) // 4 + 1)
    return bytes(a ^ b for a, b in zip(payload, repeated))


class Connection:
    """一条已完成握手的 WebSocket 连接。"""

    def __init__(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter, *, mask_outgoing: bool):
        self._reader = reader
        self._writer = writer
        self._mask_outgoing = mask_outgoing
        self._send_lock = asyncio.Lock()
        self._closed = False

    @property
    def closed(self) -> bool:
        return self._closed

    # ---------------- 收 ----------------
    async def _read_frame(self):
        head = await self._reader.readexactly(2)
        b1, b2 = head[0], head[1]
        fin = bool(b1 & 0x80)
        if b1 & 0x70:
            raise WSError("RSV 位必须为 0")
        opcode = b1 & 0x0F
        masked = bool(b2 & 0x80)
        length = b2 & 0x7F
        if length == 126:
            length = struct.unpack("!H", await self._reader.readexactly(2))[0]
        elif length == 127:
            length = struct.unpack("!Q", await self._reader.readexactly(8))[0]
        if length > MAX_PAYLOAD:
            raise WSError("帧载荷过大")
        # 服务端收到的帧必须带掩码；客户端收到的帧不应带掩码
        if masked == self._mask_outgoing:
            raise WSError("掩码方向不合法")
        key = await self._reader.readexactly(4) if masked else b""
        payload = await self._reader.readexactly(length) if length else b""
        if masked:
            payload = _mask(payload, key)
        return fin, opcode, payload

    async def recv(self):
        """读取一条完整消息，返回 (is_text, payload)。对端关闭时抛 WSClosed。"""
        buffer = bytearray()
        message_op = None
        while True:
            try:
                fin, opcode, payload = await self._read_frame()
            except (asyncio.IncompleteReadError, ConnectionResetError) as exc:
                self._closed = True
                raise WSClosed(1006, "连接中断") from exc

            if opcode == OP_CLOSE:
                code, reason = 1000, ""
                if len(payload) >= 2:
                    code = struct.unpack("!H", payload[:2])[0]
                    reason = payload[2:].decode("utf-8", "replace")
                await self.close(code, reason)
                raise WSClosed(code, reason)
            if opcode == OP_PING:
                await self._send(OP_PONG, payload)
                continue
            if opcode == OP_PONG:
                continue

            if opcode in (OP_TEXT, OP_BINARY):
                if message_op is not None:
                    raise WSError("未完成的消息中出现了新的操作码")
                message_op = opcode
            elif opcode == OP_CONT:
                if message_op is None:
                    raise WSError("孤立的续帧")
            else:
                raise WSError(f"未知的操作码 {opcode}")

            buffer += payload
            if len(buffer) > MAX_MESSAGE:
                raise WSError("消息过大")
            if fin:
                data = bytes(buffer)
                if message_op == OP_TEXT:
                    try:
                        return True, data.decode("utf-8")
                    except UnicodeDecodeError as exc:
                        raise WSError("文本帧不是合法 UTF-8") from exc
                return False, data

    # ---------------- 发 ----------------
    async def _send(self, opcode: int, payload: bytes):
        if self._closed:
            raise WSClosed()
        header = bytearray()
        header.append(0x80 | opcode)
        size = len(payload)
        mask_bit = 0x80 if self._mask_outgoing else 0x00
        if size < 126:
            header.append(mask_bit | size)
        elif size < 65536:
            header.append(mask_bit | 126)
            header += struct.pack("!H", size)
        else:
            header.append(mask_bit | 127)
            header += struct.pack("!Q", size)
        if self._mask_outgoing:
            key = os.urandom(4)
            header += key
            payload = _mask(payload, key)
        async with self._send_lock:
            try:
                self._writer.write(bytes(header) + payload)
                await self._writer.drain()
            except (ConnectionResetError, BrokenPipeError, RuntimeError) as exc:
                self._closed = True
                raise WSClosed(1006, "写入失败") from exc

    async def send_text(self, text: str):
        await self._send(OP_TEXT, text.encode("utf-8"))

    async def send_bytes(self, data: bytes):
        await self._send(OP_BINARY, data)

    async def ping(self, payload: bytes = b""):
        await self._send(OP_PING, payload)

    async def close(self, code: int = 1000, reason: str = ""):
        if self._closed:
            return
        self._closed = True
        body = struct.pack("!H", code) + reason.encode("utf-8")[:120]
        try:
            await self._send(OP_CLOSE, body)
        except (WSClosed, OSError):
            pass
        try:
            self._writer.close()
        except OSError:
            pass


# ---------------- 握手 ----------------
def _accept_value(key: str) -> str:
    return base64.b64encode(hashlib.sha1((key + GUID).encode("ascii")).digest()).decode("ascii")


async def accept_server(reader: asyncio.StreamReader, writer: asyncio.StreamWriter, headers: dict) -> Connection:
    """服务端握手。headers 为小写键的请求头字典。"""
    key = headers.get("sec-websocket-key")
    version = headers.get("sec-websocket-version")
    if not key or version != "13":
        writer.write(b"HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n")
        await writer.drain()
        raise WSError("握手参数不完整")
    response = (
        "HTTP/1.1 101 Switching Protocols\r\n"
        "Upgrade: websocket\r\n"
        "Connection: Upgrade\r\n"
        f"Sec-WebSocket-Accept: {_accept_value(key)}\r\n"
        "\r\n"
    )
    writer.write(response.encode("ascii"))
    await writer.drain()
    return Connection(reader, writer, mask_outgoing=False)


async def connect_client(
    url: str,
    *,
    origin: str = "",
    headers: dict | None = None,
    connect_host: str | None = None,
    connect_port: int | None = None,
    timeout: float = 10.0,
    insecure: bool = False,
) -> Connection:
    """客户端握手。connect_host/connect_port 用于本机端口转发（SSH -L）场景。

    ``insecure=True`` 时跳过 TLS 证书校验（仅用于自签名证书的联调环境）。
    """
    parts = urlsplit(url)
    if parts.scheme not in ("ws", "wss"):
        raise WSError("上游地址必须以 ws:// 或 wss:// 开头")
    secure = parts.scheme == "wss"
    host = parts.hostname
    if not host:
        raise WSError("上游地址缺少主机名")
    port = parts.port or (443 if secure else 80)
    path = parts.path or "/"
    if parts.query:
        path += "?" + parts.query

    context = None
    if secure:
        context = ssl.create_default_context()
        if insecure:
            context.check_hostname = False
            context.verify_mode = ssl.CERT_NONE

    target_host = connect_host or host
    target_port = connect_port or port

    async def _open():
        return await asyncio.open_connection(
            target_host, target_port, ssl=context, server_hostname=host if secure else None
        )

    reader, writer = await asyncio.wait_for(_open(), timeout)

    key = base64.b64encode(os.urandom(16)).decode("ascii")
    lines = [
        f"GET {path} HTTP/1.1",
        f"Host: {host}:{port}" if parts.port else f"Host: {host}",
        "Upgrade: websocket",
        "Connection: Upgrade",
        f"Sec-WebSocket-Key: {key}",
        "Sec-WebSocket-Version: 13",
    ]
    if origin:
        lines.append(f"Origin: {origin}")
    for name, value in (headers or {}).items():
        lines.append(f"{name}: {value}")
    writer.write(("\r\n".join(lines) + "\r\n\r\n").encode("utf-8"))
    await writer.drain()

    status_line = await asyncio.wait_for(reader.readline(), timeout)
    if not status_line.startswith(b"HTTP/1.1 101"):
        line = status_line.decode("latin-1", "replace").strip()
        fields = line.split(" ", 2)
        status = int(fields[1]) if len(fields) > 1 and fields[1].isdigit() else 0
        reason = fields[2].strip() if len(fields) > 2 else ""
        rejected_headers = {}
        with contextlib.suppress(asyncio.TimeoutError, OSError):
            for _ in range(64):
                raw = await asyncio.wait_for(reader.readline(), timeout)
                if raw in (b"\r\n", b"\n", b""):
                    break
                name, _, value = raw.decode("latin-1").partition(":")
                rejected_headers[name.strip().lower()] = value.strip()
            await asyncio.wait_for(reader.read(1024), min(timeout, 2.0))
        writer.close()
        raise WSHandshakeError(status, reason, rejected_headers)

    response_headers = {}
    while True:
        line = await asyncio.wait_for(reader.readline(), timeout)
        if line in (b"\r\n", b"\n", b""):
            break
        name, _, value = line.decode("latin-1").partition(":")
        response_headers[name.strip().lower()] = value.strip()

    expected = _accept_value(key)
    if response_headers.get("sec-websocket-accept") != expected:
        writer.close()
        raise WSError("上游握手校验失败")

    connection = Connection(reader, writer, mask_outgoing=True)
    connection.response_headers = response_headers
    return connection
