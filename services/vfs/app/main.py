"""A dedicated LAN listener, outside the shared reverse proxy."""
import asyncio, json, logging, os, ssl, subprocess
from ipaddress import ip_address
from websockets.asyncio.server import serve
from websockets.exceptions import ConnectionClosed
from .dialog import Dialog, Invalid
from .ticket import redeem
from .provider import Cascade

VERSION='vfs-python-1'
PORT=38102

def address(raw):
    ip=ip_address(raw)
    if ip.version!=4 or not ip.is_private or ip.is_loopback or ip.is_unspecified:
        raise ValueError('private LAN address required')
    return str(ip)

def tls(host):
    crt,key='/tmp/vfs.crt','/tmp/vfs.key'
    subprocess.run(['openssl','req','-x509','-newkey','rsa:2048','-nodes','-days','30',
                    '-subj','/CN=vfs','-addext','subjectAltName=IP:'+host,
                    '-keyout',key,'-out',crt],check=True,stderr=subprocess.DEVNULL)
    ctx=ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.minimum_version=ssl.TLSVersion.TLSv1_2
    ctx.load_cert_chain(crt,key)
    return ctx

async def main():
    host=address(os.environ['VFS_BIND'])
    peers={address(x) for x in os.environ['VFS_PEERS'].split(',')}|{host}
    model=Cascade()
    calls=set()

    async def check(ws,req):
        if ws.remote_address[0] not in peers:return ws.respond(403,'forbidden')
        if req.path in ('/health','/ready'):
            if req.path=='/ready':
                try:
                    if not await model.ready():return ws.respond(503,'missing')
                except Exception:return ws.respond(503,'offline')
            return ws.respond(200,json.dumps(dict(version=VERSION,calls=len(calls))))
        if req.path!='/vfs':return ws.respond(404,'not found')
        if req.headers.get_all('Sec-WebSocket-Protocol')!=['vfs.v1']:
            return ws.respond(400,'protocol required')
        ids=req.headers.get_all('Device-Id')
        auth=req.headers.get_all('Authorization')
        if len(ids)!=1 or len(auth)!=1 or not auth[0].startswith('Bearer ') or not redeem(ids[0],auth[0][7:]):
            return ws.respond(401,'unauthorized')
        return None

    async def handle(ws):
        call=Dialog(ws.send,model)
        calls.add(call)
        try:
            await call.hello()
            async with asyncio.timeout(3600):
                while True:
                    message=await asyncio.wait_for(ws.recv(),20)
                    try:
                        await call.receive(message)
                    except (Invalid,ValueError,TypeError) as exc:
                        await call.emit('error',code=str(exc) if isinstance(exc,Invalid) else 'malformed',
                                        message='invalid event',fatal=True,retryable=False)
                        await ws.close(code=1008)
                        return
                    if call.closed: return
        except (ConnectionClosed,TimeoutError):
            pass
        finally:
            await call.shutdown()
            calls.discard(call)

    logging.getLogger('websockets').setLevel(logging.CRITICAL)
    async with model.client,serve(handle,host,PORT,ssl=tls(host),subprotocols=['vfs.v1'],
                process_request=check,max_size=4096,max_queue=(10,2),write_limit=4880,
                compression=None,ping_interval=None,close_timeout=3):
        print(json.dumps({'version':VERSION,'status':'ready'}),flush=True)
        await asyncio.Future()

if __name__=='__main__':
    asyncio.run(main())
