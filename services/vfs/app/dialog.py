"""A bounded call-mode profile. A new connection always gets a fresh session."""
import asyncio, json, re, secrets, time
from collections import OrderedDict
from .media import Capture, Invalid, frame

CAPS=dict(input_audio=dict(codecs=['pcm16'],sample_rates=[16000],chunk_period_ms=20),
          output_audio=dict(codecs=['pcm16'],sample_rate=24000,chunk_period_ms=20),
          turn_modes=['FRONT'],interaction_modes=['call'],response_policies=['normal'],
          requires_continuous_uplink=False, supports=dict(board_markdown=True,session_resume=False,playback_ack=True,
          tools=False,barge_in=True,truncate=False,text_input=False),max_session_s=3600)

def clock():
    return int(time.monotonic()*1000)

class Dialog:
    def __init__(self,send,provider):
        self.send,self.provider=send,provider
        self.sid='s-'+secrets.token_hex(12)
        self.cid=self.capture=self.job=self.reply=self.pending=None
        self.epoch=self.high=self.serial=self.event_seq=0
        self.origin=-1
        self.cache=OrderedDict()
        self.muted=self.closed=self.board=False
        self.history=[]
        self.writer=asyncio.Lock()
        self.terminal=False
        self.last_ack=-1

    async def emit(self,kind,**fields):
        async with self.writer:
            self.serial+=1
            obj=dict(type=kind,session_id=self.sid,event_id=f's-{self.serial}',ts_ms=clock(),**fields)
            if kind not in ('session.created','control.ack','session.heartbeat_ack','metrics.turn','response.output_audio_transcript.delta','error'):
                self.event_seq+=1
                obj['server_event_seq']=self.event_seq
            if self.cid: obj['conversation_id']=self.cid
            # A numbered event must finish before a later clear can take its place.
            write=asyncio.create_task(asyncio.wait_for(self.send(json.dumps(obj,ensure_ascii=False)),.25))
            try:
                await asyncio.shield(write)
            except asyncio.CancelledError:
                await write
                raise
            finally:
                if kind=='response.done' and not write.cancelled() and write.exception() is None:
                    self.terminal=True

    async def hello(self):
        await self.emit('session.created',capabilities=CAPS,profile=dict(id='voice-call',version=1),resumed=False)

    async def receive(self,b):
        if isinstance(b,bytes):
            if self.muted or self.capture is None: return
            try:
                seg=self.capture.feed(b)
            except Invalid:
                self.capture=None
                raise
            if seg: await self.start(seg)
            return
        m=json.loads(b)
        if not isinstance(m,dict) or not isinstance(m.get('type'),str):
            raise Invalid('invalid_event')
        kind=m['type']
        if kind=='session.heartbeat':
            await self.emit('session.heartbeat_ack',t=m.get('t'))
            return
        if kind=='control.ack':return
        if m.get('session_id')!=self.sid or (self.cid and m.get('conversation_id')!=self.cid):
            raise Invalid('wrong_session')
        if kind=='playback.ack':
            self.progress(m)
            return
        eid=m.get('event_id')
        if not isinstance(eid,str) or not re.fullmatch(r'c-[0-9]{1,16}',eid):
            raise Invalid('invalid_id')
        number=int(eid[2:])
        if number<=self.high:
            if self.cache.get(eid)!=m: raise Invalid('conflict_or_expired')
        else:
            await self.control(kind,m)
            self.cache[eid]=m
            self.high=number
            if len(self.cache)>64:self.cache.popitem(last=False)
        await self.emit('control.ack',ack_event_id=eid,result='ok')

    def progress(self,m):
        if not self.reply or any(m.get(k)!=self.reply[k] for k in ('epoch','response_id','item_id')):
            return False
        ack=m.get('ack_seq')
        if type(ack)!=int or ack<=self.last_ack:
            return False
        if any(type(m.get(k))!=int or m[k]<0 for k in ('position_ms','played_ms')):
            return False
        if m.get('reason')=='done':
            if not self.pending or any(not self.pending[2]//24<=m[k]<=self.pending[2]/24+1
                                       for k in ('position_ms','played_ms')):
                return False
        self.last_ack=ack
        return True

    async def control(self,k,m):
        if k=='conversation.start':
            cid=m.get('conversation_id')
            if self.cid or m.get('trigger')!='call' or not isinstance(cid,str) or not 1<=len(cid)<=100:
                raise Invalid('invalid_start')
            self.cid=cid
            self.board=m.get("board_format")=="markdown"
            await self.emit('conversation.started',mode='call',policy='normal',idle_timeout_s=0,config_version=1)
        elif k in ('conversation.end','session.close'):
            await self.cancel()
            self.closed=True
            self.capture=None
            await self.emit('conversation.ended',reason='hangup')
        elif not self.cid:
            raise Invalid('start_required')
        elif k=='input_audio.started':
            epoch,ts=m.get('epoch'),m.get('first_ts')
            if self.muted or type(epoch)!=int or not self.origin<epoch<=65535 or type(ts)!=int or not 0<=ts<=0xffffffff:
                raise Invalid('invalid_epoch')
            self.origin=epoch
            self.capture=Capture(epoch,ts)
        elif k in ('input_audio_mute.commit','input_audio_unmute.commit'):
            self.muted=k=='input_audio_mute.commit'
            self.capture=None
        elif k in ('input_audio.gap','input_audio_buffer.clear'):
            self.capture=None
        elif k=='input_audio_buffer.commit':
            if self.capture and self.capture.buf:
                await self.start(self.capture.take())
        elif k in ('response.cancel','playback.stopped'):
            if self.reply and (m.get('epoch'),m.get('response_id'))==(self.epoch,self.reply['response_id']):
                if k=='response.cancel':
                    await self.cancel()
                elif self.pending and self.progress(m):
                    text,answer,_=self.pending
                    if m.get('reason')=='done':
                        self.history=(self.history+[dict(role='user',content=text),dict(role='assistant',content=answer)])[-12:]
                    self.pending=self.reply=None
        elif k!='playback.started':
            raise Invalid('unsupported')

    async def cancel(self):
        if not self.reply:return
        old=self.reply
        self.reply=self.pending=None
        if self.job and not self.job.done():
            self.job.cancel()
            await asyncio.gather(self.job,return_exceptions=True)
        await self.emit('output_audio_buffer.clear',**old)
        if not self.terminal:
            await self.emit('response.done',**old,status='cancelled')

    async def start(self,seg):
        await self.cancel()
        self.epoch+=1
        if self.epoch>65535:raise Invalid('rotate_session')
        pcm,last=seg
        tag=secrets.token_hex(8)
        r=dict(turn_id='t-'+tag,revision=1,response_id='r-'+tag,item_id='i-'+tag,epoch=self.epoch)
        self.reply=r
        self.terminal=False
        self.last_ack=-1
        await self.emit('turn.committed',turn_id=r['turn_id'],revision=1,input_epoch=self.origin,
                        last_speech_ts=last,server_eot_ms=clock())
        await self.emit('response.created',**r)
        self.job=asyncio.create_task(self.run(pcm,r))

    async def run(self,pcm,r):
        stats={}
        async def publish(kind,**kwargs):
            if self.reply is r:await self.emit(kind,**r,**kwargs)
        try:
            text,answer,data=await asyncio.wait_for(
                self.provider.generate(pcm,self.history,publish,stats,r['turn_id'],
                                       **({'board': True} if self.board else {})),35)
            t=clock()
            for offset in range(0,len(data),960):
                seq=offset//960
                delay=t+seq*20-clock()
                if delay < -100:raise TimeoutError()
                await asyncio.sleep(max(0,delay)/1000)
                if self.reply is not r:return
                await asyncio.wait_for(self.send(frame(r['epoch'],seq,data[offset:offset+960],clock())),.10)
            self.pending=(text,answer,len(data)//2)
            await publish('response.output_audio.done',status='completed')
            await publish('metrics.turn',**stats)
            await publish('response.done',status='completed')
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            await publish('error',code='stage_failed',stage=stats.get('stage'),failure=type(exc).__name__,
                          message='request failed',retryable=False,fatal=False)
            await publish('output_audio_buffer.clear')
            await publish('response.done',status='failed')
            self.reply=self.pending=None

    async def shutdown(self):
        self.closed=True
        self.reply=self.pending=self.capture=None
        if self.job:
            self.job.cancel()
            await asyncio.gather(self.job,return_exceptions=True)
