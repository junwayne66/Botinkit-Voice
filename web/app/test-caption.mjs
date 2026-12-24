import test from 'node:test'
import assert from 'node:assert/strict'
import {MacMedia} from './mac-media.mjs'
import {Session,downlink,uplink} from './protocol.mjs'
import {Subtitles} from './subtitles.mjs'
import {initTasks} from './tasks.mjs'

test('a late page result stays in tool history without masking the saved note', async t=>{
  const nodes={}, rows=[]
  globalThis.document={
    getElementById:id=>nodes[id]??={},
    createElement:()=>({append(name,label){this.text=name+' '+label.textContent}})
  }
  t.after(()=>delete globalThis.document)
  const tasks=initTasks({postMessage:async()=>({tasks:[]})})
  await Promise.resolve()
  nodes.toolActivity.prepend=line=>rows.push(line.text)
  const page={name:'browser_navigate'}
  tasks.tool({...page,type:'tool.started'})
  nodes.tasks.textContent='笔记已存'
  document.getElementById('taskStatus').textContent='任务暂不可用'
  tasks.tool({...page,type:'tool.finished',background:true,ok:false,code:'focus_timeout',duration_ms:910})
  assert.equal(nodes.tasks.textContent,'笔记已存')
  assert.equal(nodes.taskStatus.textContent,'任务暂不可用')
  assert.deepEqual(rows,['浏览网页 窗口未前置 · 910 ms'])
  tasks.tool({...page,type:'tool.started'})
  tasks.tool({...page,type:'tool.finished',background:true,ok:true,duration_ms:300})
  assert.equal(nodes.tasks.textContent,'任务')
  tasks.tool({...page,type:'tool.started'})
  tasks.tool({...page,type:'tool.finished',ok:false,code:'untrusted text',duration_ms:20})
  assert.equal(nodes.tasks.textContent,'查询未完成')
  assert.equal(rows.at(-1),'浏览网页 未完成 · 20 ms')
  tasks.tool({name:'browser_search',type:'tool.started'})
  assert.equal(nodes.tasks.textContent,'网页搜索…')
  tasks.tool({name:'browser_search',type:'tool.finished',ok:false,code:'verification_failed',duration_ms:705})
  assert.equal(rows.at(-1),'网页搜索 需要验证 · 705 ms')
  tasks.tool({name:'browser_search',type:'tool.finished',ok:true,duration_ms:301})
  assert.equal(rows.at(-1),'网页搜索 已完成 · 301 ms')
})

test('snapshots require support and acceptance, board negotiation stays independent', t => {
  for (const [transcription,advertised,accepted] of [
    ['streaming',undefined,undefined], ['streaming',false,true], ['streaming',true,false], ['streaming',true,true],
    ['rolling',true,true], ['rolling',false,true], ['rolling',true,false], ['other',true,true]
  ]) {
    const sent=[]
    const s=Object.assign(Object.create(Session.prototype),{
      ws:{protocol:'vfs.v1'}, handlers:{event(){}}, send:(type,m)=>sent.push({type,...m})
    })
    t.after(()=>clearInterval(s.timer))
    const format={codecs:['pcm16'],chunk_period_ms:20}
    s.receive({type:'session.created',session_id:'sid',capabilities:{
      input_audio:{...format,sample_rates:[16000],transcription},output_audio:{...format,sample_rate:24000},
      interaction_modes:['call'],supports:{board_markdown:true,input_snapshots_v1:advertised}
    }})
    assert.equal(sent[0].board_format,'markdown')
    const offered=advertised && transcription!=='other'
    assert.equal(sent[0].input_snapshots_v1,offered?true:undefined)
    s.receive({type:'conversation.started',session_id:'sid',input_snapshots_v1:accepted})
    assert.equal(s.snapshots,!!(offered&&accepted))
  }
})

test('a targeted stop followed by clear yields just one stopped cursor, without a second cancel', () => {
  const sent=[]
  const r={response_id:'r',epoch:2,item_id:'i',ack:0}
  const s=Object.assign(Object.create(Session.prototype),{
    sid:'s',snapshots:true,reply:r,send:(type,m)=>sent.push({type,...m}),
    handlers:{clear:reason=>s.playback({position_ms:400,played_ms:400},reason)}
  })
  const stop={session_id:'s',...r,type:'barge_in.decision',action:'stop'}
  s.receive({...stop,action:'duck'})
  s.receive({...stop,epoch:1})
  s.receive({...stop,type:'output_audio_buffer.clear',item_id:'other'})
  assert.equal(sent.length,0)
  s.receive(stop)
  s.receive({...stop,type:'output_audio_buffer.clear'})
  assert.deepEqual(sent.map(m=>m.type),['playback.stopped'])
  assert.equal(sent[0].played_ms,400)
  assert.equal(sent[0].alignment,'estimated')
  s.reply={...r,epoch:3,response_id:'next',serverStop:false}
  s.receive({...stop,type:'output_audio_buffer.clear'})
  assert.equal(sent.length,1)
  s.receive({...stop,type:'output_audio_buffer.clear',epoch:3,response_id:'next'})
  assert.equal(sent[1].reason,'flush')
})

test('draft revisions, follow-up, correction and late draft share one user line', t => {
  class Node {
    children=[]
    dataset={}
    addEventListener(){}
    append(...nodes){this.children.push(...nodes)}
    prepend(node){this.children.unshift(node)}
    replaceChildren(){this.children=[]}
    remove(){}
    get lastElementChild(){return this.children.at(-1)}
  }
  globalThis.document={createElement:()=>new Node()}
  t.after(()=>delete globalThis.document)
  const root=new Node(), subs=new Subtitles(root,'小婷')
  subs.reset()
  const input=(revision,text,kind='delta',label)=>subs.input({
    type:'conversation.item.input_audio_transcription.'+kind,turn_id:'one',text,revision
  },label)
  assert.deepEqual(input(1,'我想'),{revision:1,final:false,corrected:false})
  const user=root.children[0].children[0]
  input(2,'我想去')
  input(2,'重复的旧版本')
  assert.equal(user.lastElementChild.textContent,'我想去')
  subs.start({turn_id:'one',purpose:'follow_up'})
  subs.stop('done')
  input(3,'我想去西胡')
  assert.deepEqual(input(4,'我想去西湖','completed','小林'),{revision:4,final:true,corrected:true})
  input(3,'我想去西胡')
  assert.equal(input(5,'迟到的预览','delta','陌生人'),undefined)
  assert.equal(user.children[0].textContent,'小林')
  assert.equal(user.children[0].className,'speaker')
  assert.equal(user.lastElementChild.textContent,'我想去西湖')
  assert.equal(root.children.length,1)
  assert.deepEqual(root.children[0].children,[user])
  subs.start({turn_id:'hello',purpose:'greeting'})
  subs.transcript({type:'response.output_audio_transcript.delta',delta:'你好，我是小婷。'})
  subs.advance(20)
  const lines=root.children[1].children
  assert.equal(lines.length,1)
  assert.equal(lines[0].children[0].textContent,'小婷')
  assert.equal(lines[0].lastElementChild.textContent,'你好，我是小婷。')
  const split={turn_id:'split',revision:2,type:'input.completed',text:'周一🌞。周二。',speaker_spans:[
    {from:0,to:4,speaker:'A',speaker_name:'小林'}, {from:4,to:7,speaker:'B'}]}
  subs.input({...split,type:'input.delta',revision:1,text:'周一'},'…')
  subs.input(split,'多人',true)
  const pair=root.children.at(-1).children[0]
  assert.deepEqual(pair.children.map(line=>[line.children[0].textContent,line.lastElementChild.textContent]),
    [['小林','周一🌞。'],['发言人 B','周二。']])
  assert.equal(subs.input({...split,type:'input.delta',revision:3},'…'),undefined)
  subs.input({...split,turn_id:'other'},'多人',false)
  assert.equal(root.children.at(-1).children[0].children[0].children[0].textContent,'发言人 A')
  subs.input({...split,turn_id:'ambiguous',speaker_spans:[split.speaker_spans[0],
    {from:4,to:7,speaker:'mixed',speaker_name:'不可用'}]},'多人',true)
  const mixed=root.children.at(-1).children[0]
  assert.deepEqual(mixed.children.map(line=>line.children[0].textContent),['小林','未归属'])
  subs.reset()
  subs.discussion=true
  for (let i=1;i<=13;i++) subs.input({...split,turn_id:'part'+i},'多人',false)
  assert.equal(subs.rows.length,12)
  assert.equal(subs.rows[0].id,'part2')
  subs.end(false)
  assert.equal(root.children.length,0)
  assert.equal(subs.discussion,false)
})


test('Mac negotiates model flags, voice and a native rendering estimate per call', t=>{
  const sent=[]
  const s=Object.assign(Object.create(Session.prototype),{
    ws:{protocol:'vfs.v1'},handlers:{event(){},selectVoice:voices=>voices[0]},
    send:(type,m)=>sent.push({type,...m})})
  t.after(()=>clearInterval(s.timer))
  const form={codecs:['pcm16'],chunk_period_ms:20}
  const hello={type:'session.created',session_id:'sid',capabilities:{
    input_audio:{...form,sample_rates:[16000],transcription:'streaming'},
    output_audio:{...form,sample_rate:24000,voices:['alloy','Tingting']},
    supports:{input_snapshots_v1:true,input_vad_v1:true},interaction_modes:['call']}}
  s.receive(hello)
  assert.equal(sent[0].input_vad_v1,true)
  assert.equal(sent[0].voice,'alloy')
  s.receive({type:'conversation.started',session_id:'sid',input_vad_v1:true,input_snapshots_v1:true,voice:'alloy'})
  s.setVoice('Tingting')
  s.setVoice('unavailable')
  s.setVoice('Tingting')
  assert.equal(sent.filter(m=>m.type==='output_audio.voice').length,1)
  s.reply={response_id:'a',epoch:3,item_id:'b',ack:0}
  s.started()
  assert.equal(sent.at(-1).method,'native_render')
  assert.equal(sent.at(-1).alignment,'estimated')
  const zeros=new ArrayBuffer(640)
  assert.equal(new DataView(uplink(zeros,0,0,0,true)).getUint8(2),0x41)
  assert.equal(new DataView(uplink(zeros,0,1,0)).getUint8(2),0)
  const stale=new ArrayBuffer(976)
  const h=new DataView(stale)
  h.setUint8(0,18);h.setUint16(4,2,true)
  assert.equal(downlink(stale,s.reply),undefined)
})

test('Mac flush never loses the microphone, unmute rejects old frames, stale cursor cannot start playback',async()=>{
  const commands=[],played=[],heard=[]
  const m=new MacMedia({onPlay:v=>played.push(v),onError:e=>assert.fail(e),onFrame:(p,r,l,ms,v)=>heard.push(v)},
    {postMessage:async msg=>{commands.push(msg);return msg.op==='flush'?240:true}})
  await m.start()
  m.resetCapture()
  const pcm=new ArrayBuffer(960),frame={pcm:btoa('\0'.repeat(640)),speech:true}
  const firstGeneration=m.micGeneration
  m.play(pcm)
  m.receive(0,{generation:firstGeneration,frames:[frame],rendered:240})
  assert.equal((await m.flush()).position_ms,10)
  m.play(pcm)
  m.receive(0,{generation:firstGeneration,frames:[frame],rendered:480})
  assert.deepEqual(played,[true])
  assert.equal(m.progress().position_ms,0)
  assert.deepEqual(heard,[true,true])
  m.setMuted(true)
  m.setMuted(false)
  m.receive(1,{generation:firstGeneration,frames:[frame],rendered:0})
  assert.equal(heard.length,2)
  m.receive(1,{generation:m.micGeneration,frames:[frame],rendered:480})
  m.finish()
  assert.deepEqual(played,[true,true,false])
  assert.equal(m.progress().position_ms,20)
  assert.equal(heard.length,3)
  await m.close()
  assert.equal(commands.filter(c=>c.op==='flush').length,1)
  assert.equal(commands.at(-1).op,'close')
  assert.equal(globalThis.__voiceTick,undefined)
})

test('native host keeps quiet onset packets once authorized and never replays a past mic generation',async()=>{
  const sent=[],heard=[],m=new MacMedia({onFrame:p=>heard.push(new Int16Array(p)[0]),onError:e=>assert.fail(e)},
    {postMessage:async msg=>{sent.push(msg);return true}})
  await m.start()
  assert.deepEqual(sent.map(m=>m.op),['open'])
  m.resetCapture()
  const frame=i=>({generation:m.micGeneration,frames:[{pcm:btoa(String.fromCharCode(i)+'\0'.repeat(639)),speech:false}]})
  for(let i=1;i<=12;i++) m.receive(0,frame(i))
  const old=frame(13)
  m.setMuted(true)
  m.setMuted(false)
  m.receive(0,old)
  m.receive(0,frame(14))
  assert.deepEqual(heard,[1,2,3,4,5,6,7,8,9,10,11,12,14])
  await m.close()
})

test('Mac accounts for newer captured frames across a delayed WebKit handoff',async t=>{
  let now=1250
  t.mock.method(performance,'now',()=>now)
  let gaps=0
  const stamps=[],m=new MacMedia({onFrame:(_p,_r,_k,t)=>stamps.push(t),onGap:()=>gaps++,onError:e=>assert.fail(e)},
    {postMessage:async()=>true})
  await m.start()
  m.resetCapture()
  const frame={pcm:btoa('\0'.repeat(640)),speech:false}
  for (const pending of [6,4,2,0]) {
    m.receive(0,{generation:m.micGeneration,pending,frames:[frame,frame]})
    now+=10
  }
  assert.equal(stamps[0],1250-140)
  // The callback preceding a stall can be delivered late as well. The
  // next batch must still follow its last sample on the microphone clock.
  now+=760
  m.receive(0,{generation:m.micGeneration,pending:36,frames:Array(2).fill(frame)})
  assert.equal(stamps.length,10)
  for (let i=1;i<stamps.length;i++) assert.ok(Math.abs(stamps[i]-stamps[i-1]-20)<.001)
  now+=1520
  const old=m.micGeneration
  m.receive(0,{generation:old,gap:true})
  m.receive(0,{generation:old,frames:[frame]})
  m.receive(0,{generation:m.micGeneration,frames:[frame]})
  assert.equal(gaps,1)
  assert.equal(stamps.length,11)
  assert.equal(stamps.at(-1),now)
  await m.close()
})

test('a delayed native flush reports only the retired epoch and never acknowledges a replacement', async()=>{
  const sent=[]
  const previous={response_id:'a',item_id:'i',epoch:1,ack:3,serverStop:true}
  const s=Object.assign(Object.create(Session.prototype),{
    snapshots:true,deviceVAD:true,reply:previous,send:(type,m)=>sent.push({type,...m})})
  let confirm
  s.playback(new Promise(resolve=>{confirm=resolve}),'interrupt')
  assert.equal(s.reply,null)
  assert.equal(sent.length,0)
  s.reply={response_id:'b',item_id:'j',epoch:2,ack:0}
  confirm({position_ms:360,played_ms:360,buffered_ms:0})
  await s.flushed
  assert.equal(sent.length,1)
  assert.equal(sent[0].type,'playback.stopped')
  assert.equal(sent[0].epoch,1)
  assert.equal(sent[0].ack_seq,4)
  assert.equal(sent[0].played_ms,360)
  assert.equal(s.reply.epoch,2)
})

test('Mac capture overrun declares one gap and restarts input without stopping the reply', async()=>{
  const sent=[],heard=[],played=[],reply={epoch:7}
  const s=Object.assign(Object.create(Session.prototype),{
    ready:true,deviceVAD:true,epoch:2,index:42,reply,send:(type,m)=>sent.push({type,...m})})
  const m=new MacMedia({
    onPlay:v=>played.push(v),onError:e=>assert.fail(e),onFrame:()=>heard.push(true),
    onGap:()=>s.captureGap()
  },{postMessage:async()=>true})
  await m.start()
  m.resetCapture()
  const frame={pcm:btoa('\0'.repeat(640)),speech:true}
  m.play(new ArrayBuffer(960))
  m.receive(0,{generation:1,gap:true,frames:[],rendered:240})
  assert.equal(m.micGeneration,2)
  m.receive(0,{generation:1,gap:true,frames:[frame],rendered:240})
  m.receive(0,{generation:2,frames:[frame],rendered:480})
  assert.deepEqual(sent,[
    {type:'input_audio.gap',epoch:2,first_ts:13440,unknown:true,reason:'capture_overrun'},
    {type:'input_audio.started',epoch:3,first_ts:0}])
  assert.equal(s.index,0)
  assert.equal(s.reply,reply)
  assert.deepEqual(heard,[true])
  assert.deepEqual(played,[true])
  assert.equal(m.progress().played_ms,20)
  await m.close()
})

test('Mac playback bridge only receives bounded vfs.v1 payloads',()=>{
  const r={epoch:1,next:0,samples:0}
  assert.throws(()=>downlink(new ArrayBuffer(978),r))
  const pkt=new ArrayBuffer(976), h=new DataView(pkt)
  h.setUint8(0,18);h.setUint16(4,1,true)
  assert.equal(downlink(pkt,r).byteLength,960)
})

test('Mac returns a sample-bound anonymous speaker, never the local name; stale generation suppressed',async t=>{
  const sent=[]
  let resolveTag
  const s=Object.assign(Object.create(Session.prototype),{
    ws:{protocol:'vfs.v1'},epoch:5,index:220,
    handlers:{event(){},selectVoice:voices=>voices[0],speakers:{tags:true,context:true},
      identify:m=>new Promise(res=>{resolveTag=res})},
    send:(type,m)=>sent.push({type,...m})})
  t.after(()=>clearInterval(s.timer))
  const format={codecs:['pcm16'],chunk_period_ms:20}
  s.receive({type:'session.created',session_id:'s',capabilities:{
    input_audio:{...format,sample_rates:[16000],transcription:'streaming'},output_audio:{...format,sample_rate:24000,voices:['alloy']},
    interaction_modes:['call'],supports:{input_snapshots_v1:true,input_vad_v1:true,speaker_segments_v1:true,in_call_context_v1:true,greeting_v1:true,local_name_v1:true}
  }})
  assert.equal(sent[0].in_call_context_v1,true)
  assert.equal(Object.hasOwn(sent[0],'discussion_consent'),false)
  assert.equal(sent[0].greeting_v1,true)
  assert.equal(sent[0].local_name_v1,true)
  s.receive({type:'conversation.started',session_id:'s',input_snapshots_v1:true,input_vad_v1:true,voice:'alloy',speaker_segments_v1:true,local_name_v1:true})
  assert.equal(s.localName,true)
  s.index=220
  const request={type:'input_audio.speaker_request',session_id:'s',turn_id:'t',piece:1,input_epoch:5,first_ts:320,last_ts:63999}
  s.receive(request)
  resolveTag({tag:'A',name:'local-only',feature:[1,2]})
  await new Promise(r=>setImmediate(r))
  assert.deepEqual(sent.at(-1),{type:'input_audio.speaker',turn_id:'t',piece:1,input_epoch:5,first_ts:320,last_ts:63999,speaker:'A'})
  const count=sent.length
  s.receive(request)
  s.epoch++
  resolveTag({tag:'A'})
  await new Promise(r=>setImmediate(r))
  assert.equal(sent.length,count)
})

test('local name requires a complete current registered match; a guest or one uncertain piece cannot inherit it',async()=>{
  const member={tag:'A',name:'test-private'}, guest={tag:'A'}, unknown={tag:'unknown'}
  for (const [pieces,expected] of [[[member,member],'A'],[[guest],'unknown'],[[member,unknown],'unknown'],[[],'unknown']]) {
    const sent=[],events=[]
    const s=Object.assign(Object.create(Session.prototype),{
      ready:true,segments:true,snapshots:true,sid:'s',epoch:3,index:250,localName:true,
      handlers:{event:m=>events.push(m),identify:async({piece})=>pieces[piece-1]},
      send:(type,m)=>sent.push({type,...m})})
    const key={session_id:'s',turn_id:'t',revision:6,input_epoch:3,speaker:'A'}
    for (let i=0;i<pieces.length;i++) await s.returnSpeaker({...key,piece:i+1,first_ts:i*16000,last_ts:(i+1)*16000-1})
    const final={...key,type:'conversation.item.input_audio_transcription.completed'}
    s.receive(final)
    const request={...key,type:'response.created',purpose:'local_name',response_id:'r',item_id:'i',epoch:7}
    for (const change of [{speaker:'B'},{input_epoch:2},{revision:5},{turn_id:'old'}]) {
      s.receive({...request,...change})
      assert.equal(sent.at(-1).type,'response.cancel')
      assert.equal(s.reply,undefined)
    }
    s.receive(request)
    assert.equal(events.at(-1).speaker,expected)
    s.reply.localSamples=24240
    s.started()
    assert.equal(sent.at(-1).local_samples,24240)
    assert.doesNotMatch(JSON.stringify(sent),/test-private/)
    s.playback({position_ms:1010},'done')
    s.receive({...request,epoch:8})
    assert.equal(sent.at(-1).type,'response.cancel')
    s.receive(final)
    s.beginInput()
    s.receive({...request,epoch:9})
    assert.equal(sent.at(-1).type,'response.cancel')
  }
})

test('name playback follows the native clock, can be interrupted and cannot refill after a flush',async()=>{
  const ops=[],heard=[]
  const media=new MacMedia({onPlay(){},onFrame:()=>heard.push(1),onError:e=>assert.fail(e)},
    {postMessage:async msg=>{ops.push(msg.op);return msg.op==='flush'?480:true}})
  media.localPCM=new Uint8Array(96000)
  media.feedLocal()
  assert.equal(media.total,4800)
  media.receive(0,{generation:0,rendered:480})
  assert.equal(media.total,5280)
  await media.flush()
  media.receive(0,{generation:0,rendered:960,frames:[{pcm:btoa('\0'.repeat(640))}]})
  assert.equal(media.total,0)
  assert.equal(heard.length,1)
  assert.equal(ops.at(-1),'flush')
  media.localPCM=new Uint8Array(1222)
  media.feedLocal()
  assert.equal(media.total,611)
  assert.equal(ops.at(-1),'finish')
})

test('no enrolled profiles and no temporary grouping keeps voice processing off',async()=>{
  const media=new MacMedia({},{postMessage:async({op})=>op==='open'?'no-speakers':true})
  media.profileOptions={segments:true,match:true,temporary:false}
  await media.start()
  assert.equal(media.profileOptions.segments,false)
  await media.close()
})

test('partial speaker is local and never claims unassigned words',async()=>{
  const sent=[], events=[], parts=[]
  const known={tag:'A',name:'local-only'}, anonymous={tag:'unknown'}
  let labels
  const s=Object.assign(Object.create(Session.prototype),{
    epoch:3,index:300,segments:true,sid:'s',ready:true,
    handlers:{event:(m,partial)=>events.push(partial),speakers:{tags:true},identify:async part=>{
      parts.push(part)
      return labels.shift()
    }},
    send:(type,m)=>sent.push({type,...m})})
  const request={type:'input_audio.speaker_request',session_id:'s',turn_id:'t',piece:1,input_epoch:3,first_ts:0,last_ts:47999}
  const final={type:'conversation.item.input_audio_transcription.completed',session_id:'s',turn_id:'t',revision:7,input_epoch:3,speaker:'unknown'}
  async function pair(a,b) {
    s.captionParts=null
    labels=[a,b]
    s.receive(request)
    s.receive({...request,piece:2,first_ts:52480,last_ts:71999})
    await new Promise(r=>setImmediate(r))
    s.receive(final)
    return events.at(-1)
  }
  assert.equal(await pair(known,anonymous),'A')
  assert.deepEqual(parts[1],{first:52480,last:71999,piece:2})
  assert.deepEqual(sent.map(x=>x.speaker),['A','unknown'])
  assert.doesNotMatch(JSON.stringify(sent),/local-only|name/)
  assert.equal(final.speaker,'unknown')
  for (const change of [{turn_id:'other'},{speaker:'mixed'},{speaker:'A'},
      {type:'conversation.item.input_audio_transcription.delta'}]) {
    s.receive({...final,...change})
    assert.equal(events.at(-1),undefined)
  }
  assert.equal(await pair(anonymous,known),'A')
  labels=[{tag:'B',name:'other'}]
  s.receive({...request,piece:3,first_ts:76480,last_ts:95999})
  await new Promise(r=>setImmediate(r))
  s.receive(final)
  assert.equal(events.at(-1),undefined)
  for (const other of [undefined,{tag:'mixed'},{tag:'B'},anonymous]) {
    assert.equal(await pair(other,anonymous),undefined)
  }
  assert.equal(await pair(known,undefined),undefined)
  let release
  const pending=new Promise(resolve=>{release=resolve})
  assert.equal(await pair(known,pending),undefined)
  const count=sent.length
  s.epoch++
  s.beginInput()
  release(anonymous)
  await new Promise(r=>setImmediate(r))
  assert.equal(sent.length,count+1)
  s.receive({...final,input_epoch:s.epoch})
  assert.equal(events.at(-1),undefined)
})

test('Mac can negotiate the semantic floor without requesting speaker labels', t=>{
  const sent=[]
  const s=Object.assign(Object.create(Session.prototype),{
    ws:{protocol:'vfs.v1'},epoch:1,index:10,
    handlers:{event(){},selectVoice:voices=>voices[0],speakers:{tags:false,context:false},
      identify:()=>assert.fail('unexpected local processing')},
    send:(type,m)=>sent.push({type,...m})})
  t.after(()=>clearInterval(s.timer))
  const fmt={codecs:['pcm16'],chunk_period_ms:20}
  s.receive({type:'session.created',session_id:'sid',capabilities:{
    input_audio:{...fmt,sample_rates:[16000],transcription:'streaming'},
    output_audio:{...fmt,sample_rate:24000,voices:['alloy']},
    interaction_modes:['call'],supports:{input_snapshots_v1:true,input_vad_v1:true,speaker_segments_v1:true}
  }})
  assert.equal(sent[0].speaker_segments_v1,true)
  assert.equal(sent[0].speaker_tags,false)
  assert.equal(Object.hasOwn(sent[0],'discussion_consent'),false)
  assert.equal(Object.hasOwn(sent[0],'in_call_context_v1'),false)
  s.receive({session_id:'sid',type:'input_audio.speaker_request',input_epoch:1,first_ts:0,last_ts:319})
  assert.equal(sent.length,1)
})

test('a locked local profile never prevents audio or creates an identity',async()=>{
  for (const result of ['profiles-locked','guests-only']) {
    const media=new MacMedia({},{postMessage:async({op})=>op==='open'?result:true})
    media.profileOptions={match:true,segments:true,temporary:result==='guests-only'}
    const input=await media.start()
    assert.equal(input.rate,16000)
    assert.equal(media.profileOptions.locked,true)
    assert.equal(media.profileOptions.segments,result==='guests-only')
    await media.close()
  }
})

test('Mac recovers one input generation after transient WebKit backpressure without hanging up or replaying PCM',async()=>{
  const controls=[],wire=[],events=[],fail=[],reply={epoch:9}
  const ws={readyState:WebSocket.OPEN,bufferedAmount:5*656, send:b=>wire.push(new DataView(b))}
  const s=Object.assign(Object.create(Session.prototype),{
    ready:true,deviceVAD:true,epoch:2,index:42,reply,ws,send:(type,m)=>controls.push({type,...m}),
    handlers:{fail:msg=>fail.push(msg),congestion:bytes=>events.push(bytes),resetCapture:()=>m.resetCapture()}
  })
  const m=new MacMedia({
    onFrame:(pcm,rms,peak,at,voice)=>s.upload(pcm,at,voice),
    onError:e=>assert.fail(e),onPlay:v=>events.push(v)
  },{postMessage:async()=>true})
  await m.start()
  m.resetCapture()
  m.play(new ArrayBuffer(960))
  const frame={pcm:btoa('\x03'.repeat(640)),speech:true}
  m.receive(0,{generation:1,frames:[frame,frame],rendered:120})
  m.receive(0,{generation:1,frames:[frame],rendered:240})
  assert.deepEqual(fail,[])
  assert.deepEqual(controls,[
    {type:'input_audio.gap',epoch:2,first_ts:13440,unknown:true,reason:'congestion'},
    {type:'input_audio.started',epoch:3,first_ts:0}])
  assert.deepEqual(events,[3280,true])
  assert.equal(s.reply,reply)
  ws.bufferedAmount=0
  m.receive(0,{generation:1,frames:[frame,frame],rendered:360})
  assert.equal(m.micGeneration,2)
  m.receive(0,{generation:1,frames:[frame],rendered:360})
  assert.equal(wire.length,0)
  m.receive(0,{generation:2,frames:[frame],rendered:480})
  assert.equal(wire.length,1)
  assert.equal(wire[0].getUint16(4,true),3)
  assert.equal(wire[0].getUint16(6,true),0)
  assert.equal(wire[0].getUint32(8,true),0)
  assert.equal(m.progress().played_ms,20)
  await m.close()
})

test('congestion cannot reopen a muted mic, queue unlimited gaps, or suppress persistent failure',()=>{
  const sent=[],errors=[]
  const s=Object.assign(Object.create(Session.prototype),{
    ready:true,deviceVAD:true,epoch:2,index:42,
    ws:{readyState:WebSocket.OPEN,bufferedAmount:5*656,send:()=>assert.fail('queued media')},
    handlers:{fail:msg=>errors.push(msg),congestion:()=>{},resetCapture:()=>assert.fail('reopened')},
    send:type=>sent.push(type)
  })
  const capture=()=>s.upload(new ArrayBuffer(640),0,false)
  capture()
  s.mute(true)
  s.ws.bufferedAmount=0
  assert.equal(capture(),false)
  assert.deepEqual(errors,[])
  s.mute(false)
  s.ws.bufferedAmount=6*656
  capture()
  s.captureGap()
  for(let i=0;i<40;i++) capture()
  assert.equal(sent.filter(t=>t==='input_audio.gap').length,2)
  assert.deepEqual(errors,[])
  s.backedUpAt=performance.now()-3100
  capture()
  assert.match(errors[0],/积压/)
})

test('Mac only sends transient probes for a bound VFS call, never a name, and rejects obsolete readbacks',async t=>{
  for(const [match,bound] of [[true,true],[true,false],[false,false]]) {
    const sent=[], events=[]
    const s=Object.assign(Object.create(Session.prototype),{
      ws:{protocol:'vfs.v1'},epoch:5,index:0,lastReply:0,
      handlers:{event:m=>events.push(m),selectVoice:voices=>voices[0],speakers:{tags:true,voiceprints:true,match},
        identify:async()=>({tag:'unknown',name:'private',intro:'private',feature:'probe',core:'crop',ms:'1520',focused:'0'})},
      send:(type,m)=>sent.push({type,...m})})
    t.after(()=>clearInterval(s.timer))
    const format={codecs:['pcm16'],chunk_period_ms:20}
    s.receive({type:'session.created',session_id:'s',capabilities:{
      input_audio:{...format,sample_rates:[16000],transcription:'streaming'},output_audio:{...format,sample_rate:24000,voices:['alloy']},
      interaction_modes:['call'],supports:{input_snapshots_v1:true,input_vad_v1:true,speaker_segments_v1:true,local_name_v1:true,voiceprints_v1:true}
    }})
    assert.equal(sent[0].voiceprints_v1,true)
    assert.equal(sent[0].match_profiles,match)
    assert.equal(Object.hasOwn(sent[0],'local_name_v1'),false)
    s.receive({type:'conversation.started',session_id:'s',input_snapshots_v1:true,input_vad_v1:true,voice:'alloy',
      speaker_segments_v1:true,voiceprints_v1:true,match_profiles:bound})
    const key={session_id:'s',turn_id:'turn-1',revision:2,input_epoch:5}
    const sample={...key,piece:1,first_ts:320,last_ts:31999}
    s.index=200
    await s.returnSpeaker(sample)
    assert.deepEqual(sent.at(-1),{type:'input_audio.speaker',turn_id:key.turn_id,piece:1,input_epoch:5,
      first_ts:320,last_ts:31999,speaker:'unknown',...(bound?{feature:'probe',core:'crop',voice_ms:1520,focused:false}:{})})
    const speaker=bound?'A':'unknown'
    s.receive({...key,type:'conversation.item.input_audio_transcription.completed',speaker,...(bound?{speaker_name:'private'}:{})})
    const want={...key,type:'response.created',purpose:'profile_name',speaker,response_id:'r',item_id:'i',epoch:7}
    for(const patch of [{turn_id:'stale'},{revision:1},{input_epoch:4},{speaker:'B'},{purpose:'local_name'}]){
      s.receive({...want,...patch})
      assert.equal(sent.at(-1).type,'response.cancel')
      assert.equal(s.reply,undefined)
    }
    s.receive(want)
    assert.equal(s.reply.local,false)
    assert.equal(events.at(-1).purpose,'profile_name')
    assert.doesNotMatch(JSON.stringify(sent),/private/)
    const count=sent.length
    const pending=s.returnSpeaker(sample)
    s.epoch++
    await pending
    assert.equal(sent.length,count)
  }
})

test('a VFS without profile support still accepts a public call and gets no probe or local name',async t=>{
  for(const advertise of [false,true]){
    const sent=[]
    const s=Object.assign(Object.create(Session.prototype),{
      ws:{protocol:'vfs.v1'},epoch:1,index:0,
      handlers:{event(){},selectVoice:voices=>voices[0],speakers:{tags:true,voiceprints:true,match:true},
        identify:async()=>({tag:'unknown',feature:'probe',core:'crop',ms:'1340'})},
      send:(type,m)=>sent.push({type,...m})})
    t.after(()=>clearInterval(s.timer))
    const format={codecs:['pcm16'],chunk_period_ms:20}
    s.receive({type:'session.created',session_id:'s',capabilities:{
      input_audio:{...format,sample_rates:[16000],transcription:'streaming'},output_audio:{...format,sample_rate:24000,voices:['alloy']},
      interaction_modes:['call'],supports:{input_snapshots_v1:true,input_vad_v1:true,speaker_segments_v1:true,local_name_v1:true,voiceprints_v1:advertise}
    }})
    assert.equal(sent[0].voiceprints_v1,advertise?true:undefined)
    assert.equal(sent[0].local_name_v1,undefined)
    s.receive({type:'conversation.started',session_id:'s',input_snapshots_v1:true,input_vad_v1:true,voice:'alloy',
      speaker_segments_v1:true,local_name_v1:true,match_profiles:true})
    assert.equal(s.ready,true)
    assert.equal(s.matchedProfiles,false)
    assert.equal(s.localName,false)
    await s.returnSpeaker({turn_id:'t',piece:1,input_epoch:1,first_ts:0,last_ts:23999})
    assert.doesNotMatch(JSON.stringify(sent),/probe|crop/)
  }
})

test('a split timeline sends independent contiguous probes, in scope and never after withdrawal',async()=>{
  const sent=[]
  const spans=[{tag:'A',start:0,end:16000,feature:'first',ms:920,name:'hidden'},
               {tag:'B',start:16000,end:35520,feature:'second',ms:1080}]
  const s=Object.assign(Object.create(Session.prototype),{epoch:1,sid:'s',timeline:true,scope:2,matchedProfiles:true,
    handlers:{identify:async()=>({tag:'mixed',spans}),speakers:{tags:true},event(){}},send:(type,m)=>sent.push({type,...m})})
  const key={turn_id:'t',piece:1,input_epoch:1,first_ts:0,last_ts:35519,speaker_scope:2}
  await s.returnSpeaker(key)
  assert.deepEqual(sent.map(m=>[m.speaker_scope,m.span_index,m.span_count,m.start,m.end,m.speaker,m.feature]),
    [[2,0,2,0,16000,'A','first'],[2,1,2,16000,35520,'B','second']])
  assert.doesNotMatch(JSON.stringify(sent),/hidden/)
  const pending=s.returnSpeaker(key)
  s.receive({type:'conversation.response_policy',policy:'listen_only',session_id:'s',speaker_scope:3,withdrawn:true})
  await pending
  await s.returnSpeaker(key)
  assert.equal(sent.length,2)
  assert.equal(s.matchedProfiles,false)
})
test('rendered cursor includes the last partial millisecond',async()=>{
  const media=new MacMedia({}, {postMessage:async()=>48013})
  media.rendered=media.total=48013
  assert.equal(media.progress().rendered_samples,48013)
  assert.equal((await media.flush()).rendered_samples,48013)
})

test('manual hangup stops input immediately and drains only the matching end receipt',async t=>{
  const sent=[]
  const ws={readyState:WebSocket.OPEN,send:m=>sent.push(JSON.parse(m)),close:code=>sent.push(code)}
  const s=Object.assign(Object.create(Session.prototype),{
    sid:'s',cid:'c',serial:0,ready:true,ws,reply:{response_id:'reply',epoch:2,item_id:'i',ack:0}
  })
  let flush
  s.playback(new Promise(resolve=>{flush=resolve}),'hangup')
  const notices=[]
  s.close(true,reason=>notices.push(reason))
  assert.equal(s.upload(new ArrayBuffer(640),0,false),false)
  assert.deepEqual(sent,[])
  flush({played_ms:180,position_ms:180,rendered_samples:4320,buffered_ms:0})
  await s.flushed
  assert.deepEqual(sent.map(m=>m.type),['playback.stopped','conversation.end'])
  assert.equal(sent[1].reason,'hangup')
  ws.onmessage({data:new ArrayBuffer(640)})
  const ended={type:'conversation.ended',session_id:'s',conversation_id:'c',reason:'hangup'}
  for (const other of [{session_id:'old'},{conversation_id:'old'},{type:'control.ack'}]) {
    ws.onmessage({data:JSON.stringify({...ended,...other})})
  }
  s.close(true)
  assert.equal(sent.length,2)
  ws.onmessage({data:JSON.stringify(ended)})
  assert.deepEqual(sent.slice(2),[1000])
  assert.deepEqual(notices,[])
})

test('hangup cannot wait forever for either the renderer or server; a disconnect stays a disconnect',async t=>{
  t.mock.timers.enable({apis:['setTimeout']})
  for (const manual of [true,false]) {
    const sent=[]
    const ws={readyState:WebSocket.OPEN,send:m=>sent.push(JSON.parse(m).reason),close:code=>sent.push(code)}
    const s=Object.assign(Object.create(Session.prototype),{sid:'s',cid:'c',ready:true,ws,serial:0})
    let flush
    if(manual) {
      s.reply={response_id:'reply',epoch:1,item_id:'i',ack:0}
      s.playback(new Promise(resolve=>{flush=resolve}),'hangup')
    }
    s.close(manual)
    if(manual) {
      t.mock.timers.tick(1000)
      assert.deepEqual(sent,['hangup'])
      flush({played_ms:20})
      await s.flushed
      t.mock.timers.tick(3000)
    }
    assert.deepEqual(sent,[manual?'hangup':'disconnect',1000])
  }
})

test('manual hangup exposes a missing receipt and a storage failure, exactly once',t=>{
  t.mock.timers.enable({apis:['setTimeout']})
  for (const why of ['task_storage_unavailable','closed','timeout','ended','disconnect']) {
    const errors=[], closed=[]
    const ws={readyState:WebSocket.OPEN,send(){},close:c=>closed.push(c)}
    const s=Object.assign(Object.create(Session.prototype),{sid:'s',cid:'c',ready:true,ws,serial:0})
    s.close(true,reason=>errors.push(reason))
    const data={session_id:'s',conversation_id:'c',type:'error',fatal:true,code:'task_storage_unavailable'}
    ws.onmessage({data:JSON.stringify({...data,session_id:'stale'})})
    assert.equal(errors.length,0)
    if (why==='task_storage_unavailable') ws.onmessage({data:JSON.stringify(data)})
    if (why==='ended'||why==='disconnect') ws.onmessage({data:JSON.stringify({...data,type:'conversation.ended',reason:why==='ended'?'hangup':why})})
    if (why==='closed') ws.onclose()
    t.mock.timers.tick(3000)
    ws.onclose()
    assert.deepEqual(errors,why==='ended'?[]:[why==='task_storage_unavailable'?why:'unconfirmed'])
    assert.equal(closed.length,1)
  }
})

test('only timers open the confirmation panel; waiting notes need no click',async t=>{
  const nodes={},sent=[]
  globalThis.document={getElementById:id=>nodes[id]??={hidden:true}}
  t.after(()=>delete globalThis.document)
  const tasks=initTasks({postMessage:async()=>({tasks:[]})})
  const socket={send:(type,body)=>sent.push({type,...body})}
  const event={type:'task.proposed',turn_id:'turn',proposal_id:'id',ttl_ms:10000}
  tasks.event(socket,{...event,draft:{kind:'save_note',after_hangup:true,text:'周末散步'}})
  assert.equal(nodes.taskOffer.hidden,true)
  tasks.event(socket,{type:'task.accepted',task:{id:'one',kind:'save_note',state:'waiting'}})
  assert.equal(nodes.taskOffer.hidden,true)
  assert.equal(nodes.tasks.textContent,'等待挂断')
  assert.deepEqual(sent,[])
  tasks.event(socket,{...event,draft:{kind:'set_timer',seconds:10}})
  assert.equal(nodes.taskOffer.hidden,false)
  assert.equal(nodes.confirmTask.textContent,'开始计时 · 10 秒')
  nodes.confirmTask.onclick()
  assert.deepEqual(sent,[{type:'task.confirm',turn_id:'turn',proposal_id:'id',accept:true}])
  tasks.end()
})

test('voice-initiated listening negotiates support without starting a meeting or collecting voiceprints',()=>{
  for (const [timeline,advertised,enabled] of [[true,true,true],[false,true,true],[true,false,true],[true,true,false]]){
    const sent=[]
    const s=Object.assign(Object.create(Session.prototype),{
      ws:{protocol:'vfs.v1'},handlers:{event(){},selectVoice:voices=>voices[0],
        speakers:{timeline,tags:false,spokenListen:enabled}},send:(type,m)=>sent.push({type,...m})})
    const format={codecs:['pcm16'],chunk_period_ms:20}
    s.receive({type:'session.created',session_id:'s',capabilities:{
      input_audio:{...format,sample_rates:[16000],transcription:'streaming'},output_audio:{...format,sample_rate:24000,voices:['alloy']},
      interaction_modes:['call'],supports:{input_snapshots_v1:true,input_vad_v1:true,speaker_segments_v1:true,
        speaker_timeline_v1:true,spoken_listen_v1:advertised,discussion_history_v1:true,in_call_context_v1:true,voiceprints_v1:true}
    }})
    const start=sent[0]
    assert.equal(start.spoken_listen_v1,timeline && advertised && enabled?true:undefined)
    assert.equal(start.speaker_tags,false)
    for(const key of ['in_call_context_v1','discussion_history_v1','match_profiles','voiceprints_v1']) assert.equal(start[key],undefined)
  }
})

test('anonymous groups start on the policy receipt and never send voiceprints',async()=>{
  const changes=[],sent=[]
  const s=Object.assign(Object.create(Session.prototype),{epoch:1,sid:'s',timeline:true,scope:0,index:100,
    control:true,roomGroups:true,handlers:{scope:(...fields)=>changes.push(fields),speakers:{tags:false},
      identify:async()=>({tag:'A',feature:'private',name:'private'}),event(){}},
    send:(type,m)=>sent.push({type,...m})})
  const state=(scope,active,policy='listen_only')=>s.receive({type:'conversation.response_policy',
    session_id:'s',speaker_scope:scope,policy,in_call_context_v1:active,room_groups_active:active})
  const request=scope=>s.returnSpeaker({turn_id:'t',piece:1,input_epoch:1,first_ts:0,last_ts:24479,speaker_scope:scope})
  state(1,false)
  await request(1)
  assert.equal(sent.length,0)
  state(2,true)
  await request(2)
  assert.equal(sent.length,1)
  assert.equal(sent[0].speaker,'A')
  assert.doesNotMatch(JSON.stringify(sent),/private/)
  const pending=request(2)
  state(3,false,'normal')
  state(2,true)
  await pending
  await request(3)
  assert.equal(sent.length,1)
  assert.deepEqual(changes,[[1,false,false],[2,false,true],[3,false,false]])
  s.baseTags=s.matchedProfiles=true
  state(4,true)
  const late=request(4)
  s.withdrawDiscussion()
  state(5,true)
  await late
  await request(5)
  assert.equal(s.handlers.speakers.tags,false)
  assert.equal(s.matchedProfiles,false)
  assert.equal(sent.length,2)
})
