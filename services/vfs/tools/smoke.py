"""Run only with non-private synthetic mono WAV input. All WSS traffic goes directly to the LAN."""
import asyncio,audioop,base64,hashlib,json,os,ssl,struct,sys,time,wave
from lan import DEVICE,credentials
from wsproto import Connection,_accept_value

def ms():return time.monotonic_ns()/1e6

async def dial(host,ctx,token,protocol='vfs.v1',device=DEVICE):
    reader,writer=await asyncio.open_connection(host,38102,ssl=ctx,server_hostname=host)
    key=base64.b64encode(os.urandom(16)).decode()
    h=['GET /vfs HTTP/1.1','Host: '+host+':38102','Upgrade: websocket','Connection: Upgrade',
       'Sec-WebSocket-Key: '+key,'Sec-WebSocket-Version: 13','Sec-WebSocket-Protocol: '+protocol,
       'Device-Id: '+device,'Authorization: Bearer '+token]
    writer.write(('\r\n'.join(h)+'\r\n\r\n').encode())
    raw=await reader.readuntil(b'\r\n\r\n')
    code=int(raw.split()[1])
    if code!=101:
        writer.close()
        return code
    assert ('Sec-WebSocket-Accept: '+_accept_value(key)).encode() in raw
    assert b'Sec-WebSocket-Protocol: vfs.v1' in raw
    return Connection(reader,writer,mask_outgoing=True)

def packet(epoch,i,chunk):
    return struct.pack('<BBBBHHII',17,0,int(not i)|(2 if len(chunk)<640 else 0),0,epoch,i,i*320,int(ms())&0xffffffff)+chunk

async def verify(source,out):
    host,token,cert=credentials()
    ctx=ssl.create_default_context(cadata=cert)
    ctx.minimum_version=ssl.TLSVersion.TLSv1_2
    result={'auth':{},'subprotocol':'vfs.v1'}
    for name,args,code in [('wrong_ticket',('invalid',),401),('wrong_device',(token,'vfs.v1','wrong'),401),
                           ('wrong_protocol',(token,'other'),400)]:
        result['auth'][name]=await dial(host,ctx,*args)
        assert result['auth'][name]==code
    ws=await dial(host,ctx,token)
    result['tls']=ws._writer.get_extra_info('ssl_object').version()
    result['direct_peer']=ws._writer.get_extra_info('peername')[0]==host
    assert result['direct_peer']
    result['auth']['reused']=await dial(host,ctx,token)
    assert result['auth']['reused']==401
    with wave.open(source) as w:
        assert (w.getframerate(),w.getnchannels(),w.getsampwidth())==(16000,1,2)
        data=w.readframes(w.getnframes())
    seq=last_event=0
    async def read():
        nonlocal last_event
        text,payload=await ws.recv()
        if not text: return payload
        msg=json.loads(payload)
        if 'server_event_seq' in msg:
            last_event+=1
            assert msg['server_event_seq']==last_event
        if msg['type']=='error':
            print(json.dumps({'code':msg['code'],'stage':msg.get('stage'),'failure':msg.get('failure')}))
            raise RuntimeError('remote failure')
        return msg
    async def expect(kind):
        while True:
            m=await read()
            assert isinstance(m,dict)
            if m['type']==kind:return m
            assert m['type'] not in ('response.created','turn.committed','response.done')
    hello=await expect('session.created')
    assert hello['capabilities']['input_audio']['sample_rates']==[16000]
    assert hello['capabilities']['output_audio']['sample_rate']==24000
    async def command(kind,**fields):
        nonlocal seq
        seq+=1
        m=dict(type=kind,event_id=f'c-{seq}',conversation_id='lan-smoke',session_id=hello['session_id'],**fields)
        raw=json.dumps(m)
        await ws.send_text(raw)
        return raw
    async def ack():
        m=await expect('control.ack')
        assert m['ack_event_id']==f'c-{seq}'
    await command('conversation.start',trigger='call')
    assert (await expect('conversation.started'))['conversation_id']=='lan-smoke'
    await ack()
    await command('input_audio.started',epoch=0,first_ts=0)
    await ack()
    mute=await command('input_audio_mute.commit')
    await ack()
    await ws.send_text(mute)
    await ack()
    result['duplicate_ack']=True
    await ws.send_bytes(packet(0,0,b'\x00\x40'*320))
    await command('input_audio_buffer.commit')
    await ack()
    await command('input_audio_unmute.commit')
    await ack()
    await command('input_audio.started',epoch=1,first_ts=0)
    await ack()
    await ws.send_bytes(packet(0,0,b'\x00\x40'*320))
    await command('input_audio_buffer.commit')
    await ack()
    result['muted_and_stale_no_turn']=True
    await ws.send_text('{"type":"session.heartbeat","t":101}')
    assert (await expect('session.heartbeat_ack'))['t']==101
    start=ms()
    for i,offset in enumerate(range(0,len(data),640)):
        await asyncio.sleep(max(0,(start+20*i-ms())/1000))
        await ws.send_bytes(packet(1,i,data[offset:offset+640]))
    await command('input_audio_buffer.commit')
    await expect('turn.committed')
    old=await expect('response.created')
    await ack()
    while not isinstance(await read(),bytes):
        pass
    await command('response.cancel',response_id=old['response_id'],epoch=old['epoch'],reason='button')
    inflight=0
    while True:
        ev=await read()
        if isinstance(ev,bytes):
            inflight+=1
            continue
        assert ev['type']=='output_audio_buffer.clear' and ev['epoch']==old['epoch']
        break
    result['in_flight_until_clear']=inflight
    assert (await expect('response.done'))['status']=='cancelled'
    await ack()
    result['cancel_confirmed']=True
    await command('input_audio.started',epoch=2,first_ts=0)
    await ack()
    start=ms()
    for i,offset in enumerate(range(0,len(data),640)):
        await asyncio.sleep(max(0,(start+20*i-ms())/1000))
        await ws.send_bytes(packet(2,i,data[offset:offset+640]))
    await command('input_audio_buffer.commit')
    await expect('turn.committed')
    t0=ms()
    r=await expect('response.created')
    assert r['epoch']>old['epoch']
    result['output_epochs']=[old['epoch'],r['epoch']]
    await command('response.cancel',response_id=old['response_id'],epoch=old['epoch'],reason='late')
    payload=bytearray()
    n=0
    while True:
        m=await read()
        if isinstance(m,bytes):
            kind,codec,flags,pad,epoch,k,ts,_=struct.unpack_from('<BBBBHHII',m)
            assert (kind,codec,pad,epoch,k,ts)==(18,0,0,r['epoch'],n,len(payload)//2)
            assert epoch!=old['epoch'] and 18<=len(m)<=976 and (len(m)==976 or flags&2)
            n+=1
            if audioop.max(m[16:],2) and 'first_pcm_ms' not in result:result['first_pcm_ms']=round(ms()-t0,2)
            payload.extend(m[16:])
        elif m['type']=='metrics.turn':
            result['stages']={k:v for k,v in m.items() if k.endswith(('_ms','_http')) and k!='ts_ms' or k in ('samples','native_rate','deltas')}
        elif m['type']=='response.done':
            assert m['status']=='completed'
            break
    result['stale_cancel_ignored']=True
    stats=result['stages']
    assert len(payload)==stats['samples']*2 and 'first_pcm_ms' in result
    assert all(stats[k+'_http']==200 for k in ('asr','llm','tts'))
    result.update(packets=n,rate=24000,duration_ms=round(len(payload)/48,2),
                  rms=audioop.rms(payload,2),pcm_sha256=hashlib.sha256(payload).hexdigest())
    with wave.open(out,'wb') as w:
        w.setparams((1,2,24000,0,'NONE',''))
        w.writeframes(payload)
    await command('conversation.end',reason='hangup')
    await expect('conversation.ended')
    await ack()
    result["ordered_controls"]=last_event
    await ws.close()
    print(json.dumps(result,indent=2))

if __name__=='__main__':
    try: asyncio.run(asyncio.wait_for(verify(*sys.argv[1:]),65))
    except Exception as exc:
        import traceback
        print('failed',type(exc).__name__,[(x.name,x.lineno) for x in traceback.extract_tb(exc.__traceback__)])
        sys.exit(1)
