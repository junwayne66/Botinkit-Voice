"""Private gateway adapter. No direct model routes are given to clients."""
import asyncio,audioop,io,json,time,wave,os,re
from pathlib import Path
import httpx
from .board import TOOL, BoardCall

def now():
    return time.monotonic_ns()/1e6

def wav(data):
    buf=io.BytesIO()
    with wave.open(buf,'wb') as f:
        f.setparams((1,2,16000,0,'NONE',''))
        f.writeframes(data)
    return buf.getvalue()

def unpack(data):
    with wave.open(io.BytesIO(data)) as w:
        if w.getnchannels()!=1 or w.getsampwidth()!=2:
            raise ValueError('format')
        n,rate=w.getnframes(),w.getframerate()
        pcm=w.readframes(n)
    if len(pcm)!=2*n or not audioop.max(pcm,2):
        raise ValueError('not_audio')
    return audioop.ratecv(pcm,2,1,rate,24000,None)[0],rate

class Cascade:
    def __init__(self):
        self.models=[os.environ['MODEL_'+stage] for stage in ('ASR','LLM','TTS')]
        self.client=httpx.AsyncClient(base_url=os.environ['MODEL_BASE'],
            headers={'Authorization':'Bearer '+Path('/run/secrets/cascade').read_text().strip()},
            timeout=httpx.Timeout(25,connect=4),trust_env=False)

    async def ready(self):
        r=await self.client.get('models',timeout=3)
        return set(self.models)<={v['id'] for v in r.raise_for_status().json()['data']}

    async def generate(self,pcm,history,publish,metrics,request_id,*,board=False):
        a,l,v=self.models
        headers={'X-Request-ID':request_id}
        metrics['stage']='asr'
        start=now()
        r=await self.client.post('audio/transcriptions',headers=headers,
            files={'file':('turn.wav',wav(pcm),'audio/wav')},
            data={'model':a,'language':'zh','response_format':'json'})
        text=r.raise_for_status().json()['text'].strip()
        if not text:
            raise ValueError('empty_asr')
        metrics.update(asr_ms=round(now()-start,2),asr_http=r.status_code,stage='llm')
        await publish('conversation.item.input_audio_transcription.completed',text=text)
        messages=[dict(role='system',content='用一句简洁普通话回答。不能执行操作，绝不声称动作已完成。'),
                  *history,dict(role='user',content=text+'\n用一句不超过三十字的口语回答，不要列表或标题。')]
        options={}
        if board:
            messages[0]['content']+=('普通问答直接口述。用户需要展示表格、步骤或板书解释时，'
                '只调用一次 display_board，speech 给口述，markdown 给屏幕。')
            options=dict(tools=[TOOL],tool_choice='auto')
        display=BoardCall()
        finish=None
        start=now()
        parts=[]
        async with self.client.stream('POST','chat/completions',headers=headers,json=dict(
            model=l,stream=True,messages=messages,max_tokens=512 if board else 128,temperature=0,**options,
            reasoning_effort='none',chat_template_kwargs={'enable_thinking':False})) as r:
            r.raise_for_status()
            if 'text/event-stream' not in r.headers.get('content-type',''):
                raise ValueError('not_sse')
            async for line in r.aiter_lines():
                if not line.startswith('data:'): continue
                body=line[5:].strip()
                if body=='[DONE]': break
                event=json.loads(body)
                if event.get('error'): raise ValueError('sse_error')
                if not event.get('choices'): continue
                choice=event['choices'][0]
                finish=choice.get('finish_reason') or finish
                delta=choice.get('delta',{})
                for action in delta.get('tool_calls') or []:
                    if not board:raise ValueError('not_negotiated')
                    display.add(action)
                chunk=delta.get('content')
                if chunk:
                    if chunk.strip(): metrics.setdefault('first_text_ms',round(now()-start,2))
                    parts.append(chunk)
            else:
                raise ValueError('incomplete')
        answer=re.split(r'(?<=[。！？])|\n',''.join(parts).strip(),1)[0].replace('**','').strip()
        presentation=display.result(finish)
        if presentation:
            answer,markdown=presentation
            await publish('response.board.display',format='markdown',markdown=markdown)
        if not answer: raise ValueError('empty_answer')
        metrics.update(llm_ms=round(now()-start,2),llm_http=r.status_code,deltas=len(parts),stage='tts')
        await publish('response.output_audio_transcript.delta',delta=answer)
        start=now()
        data=bytearray()
        async with self.client.stream('POST','audio/speech',headers=headers,json=dict(
            model=v,voice='alloy',speed=1.0,input=answer,response_format='wav')) as r:
            r.raise_for_status()
            async for block in r.aiter_bytes():
                data.extend(block)
                if len(data)>8*1024*1024:raise ValueError('oversize')
        audio,rate=await asyncio.to_thread(unpack,data)
        metrics.update(tts_ms=round(now()-start,2),tts_http=r.status_code,native_rate=rate,
                       samples=len(audio)//2,stage='media')
        return text,answer,audio
