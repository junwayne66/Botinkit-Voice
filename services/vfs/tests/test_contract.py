import tempfile, unittest, asyncio, json
from pathlib import Path
from app.media import Capture, frame, Invalid
from app.dialog import Dialog
from app.ticket import issue, redeem
GOLD=Path(__file__).resolve().parents[3]/'sdks/protocol'

class Wire(unittest.TestCase):
    def test_vectors(self):
        for name,seq in [('downlink',0),('tail',1)]:
            b=(GOLD/(name+'.bin')).read_bytes()
            self.assertEqual(frame(1,seq,b[16:],1000),b)
        c=Capture(0,0)
        c.feed((GOLD/'uplink.bin').read_bytes())
        self.assertEqual(c.ts,320)
        c.feed((GOLD/'uplink.bin').read_bytes())
        self.assertEqual(c.ts,320)
    def test_gap(self):
        c=Capture(0,0)
        b=bytearray((GOLD/'uplink.bin').read_bytes())
        b[6]=1
        with self.assertRaises(Invalid): c.feed(b)
    def test_ticket(self):
        with tempfile.TemporaryDirectory() as d:
            token=issue('mac',Path(d))
            self.assertFalse(redeem('other',token,Path(d)))
            self.assertTrue(redeem('mac',token,Path(d)))
            self.assertFalse(redeem('mac',token,Path(d)))

class Control(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.sent=[]
        async def send(b): self.sent.append(json.loads(b) if isinstance(b,str) else b)
        self.d=Dialog(send,None)
        self.seq=0
        await self.control('conversation.start',trigger='call')
        await self.control('input_audio.started',epoch=0,first_ts=0)
    async def control(self,t,**kw):
        self.seq+=1
        m=dict(type=t,session_id=self.d.sid,conversation_id='demo',event_id=f'c-{self.seq}',**kw)
        await self.d.receive(json.dumps(m))
        return m
    async def test_mute(self):
        b=(GOLD/'uplink.bin').read_bytes()
        cmd=await self.control('input_audio_mute.commit')
        await self.d.receive(b)
        await self.control('input_audio_unmute.commit')
        await self.control('input_audio.started',epoch=1,first_ts=0)
        await self.d.receive(json.dumps(cmd))
        await self.d.receive(b)
        self.assertEqual(self.d.capture.ts,0)
        self.assertFalse(self.d.muted)
    async def test_duplicate_conflict(self):
        msg=await self.control('input_audio_mute.commit')
        msg['type']='input_audio_unmute.commit'
        with self.assertRaises(Invalid): await self.d.receive(json.dumps(msg))
    async def test_cancel(self):
        class Waiting:
            async def generate(self,*a):
                await asyncio.sleep(30)
        self.d.provider=Waiting()
        await self.d.receive((GOLD/'uplink.bin').read_bytes()[:16]+b'\x00\x30'*320)
        await self.control('input_audio_buffer.commit')
        task=self.d.job
        begin=next(e for e in self.sent if e['type']=='response.created')
        await self.control('response.cancel',response_id=begin['response_id'],epoch=begin['epoch'])
        await asyncio.sleep(0)
        self.assertTrue(task.cancelled())
        self.assertFalse(any(isinstance(x,bytes) for x in self.sent))
    async def test_hangup_after_completed_never_duplicates_done(self):
        class Short:
            async def generate(self,*a):
                return 'test','ok',bytes(960)
        self.d.provider=Short()
        await self.d.start((bytes(640),319))
        await self.d.job
        await self.control('conversation.end',reason='hangup')
        self.assertEqual([m['status'] for m in self.sent if isinstance(m,dict) and m['type']=='response.done'],['completed'])

    async def test_cancel_while_sending(self):
        for event in ('conversation.item.input_audio_transcription.completed','metrics.turn','response.done'):
            with self.subTest(event=event):
                hit,release=asyncio.Event(),asyncio.Event()
                sent=[]
                async def send(raw):
                    if isinstance(raw,bytes):return
                    msg=json.loads(raw)
                    if msg['type']==event:
                        hit.set()
                        await release.wait()
                    sent.append(msg)
                class Short:
                    async def generate(self,pcm,history,publish,*args):
                        await publish('conversation.item.input_audio_transcription.completed',text='test')
                        return 'test','ok',bytes(960)
                d=Dialog(send,Short())
                await d.start((bytes(640),319))
                await asyncio.wait_for(hit.wait(),1)
                cancel=asyncio.create_task(d.cancel())
                await asyncio.sleep(.01)
                release.set()
                await cancel
                seq=[m['server_event_seq'] for m in sent if 'server_event_seq' in m]
                self.assertEqual(seq,list(range(1,len(seq)+1)))
                self.assertEqual([m['status'] for m in sent if m['type']=='response.done'],
                                 ['completed' if event=='response.done' else 'cancelled'])

    async def test_playback_evidence(self):
        class Short:
            async def generate(self,*a):
                return 'test','ok',bytes(960)
        self.d.provider=Short()
        await self.d.start((bytes(640),319))
        await self.d.job
        r=self.d.reply
        await self.control('playback.ack',**r,ack_seq=8,played_ms=0,position_ms=0)
        end=dict(**r,ack_seq=9,played_ms=20,position_ms=20,reason='done')
        for diff in (dict(item_id='other'),dict(ack_seq=7),dict(position_ms=0)):
            await self.control('playback.stopped',**(end|diff))
            self.assertEqual(self.d.history,[])
        await self.control('playback.stopped',**end)
        self.assertEqual(len(self.d.history),2)

    async def test_input_limit(self):
        c=Capture(0,0)
        c.buf=bytearray(60*32000)
        with self.assertRaisesRegex(Invalid,'utterance_too_long'):
            c.feed((GOLD/'uplink.bin').read_bytes())

    async def test_golden_controls(self):
        self.sent.clear()
        d=Dialog(self.d.send,None)
        d.sid='s-gold'
        for msg in json.loads((GOLD/'controls.json').read_text()):
            await d.receive(json.dumps(msg))
            if msg.get('event_id') in ('c-3','c-5'):
                await d.receive((GOLD/'uplink.bin').read_bytes())
                self.assertTrue(d.capture is None or d.capture.ts==0)
        self.assertTrue(d.closed)
        self.assertEqual([e['ack_event_id'] for e in self.sent if e['type']=='control.ack'],
                         ['c-1','c-2','c-3','c-3','c-4','c-5','c-6','c-7','c-8'])
        self.assertFalse(d.history)
