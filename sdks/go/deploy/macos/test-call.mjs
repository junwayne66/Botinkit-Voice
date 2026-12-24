// Read-only digital check of the installed companion. No device, recording,
// profile selection, task acceptance or playback through the system speaker.
import {spawn,execFileSync} from 'node:child_process'
import {existsSync,mkdtempSync,rmSync,readFileSync} from 'node:fs'
import {tmpdir} from 'node:os'
import {once} from 'node:events'
import {join} from 'node:path'
import {pathToFileURL} from 'node:url'
import {createRequire} from 'node:module'
import {setTimeout as wait} from 'node:timers/promises'
import assert from 'node:assert/strict'

const bundle=join(process.argv[2],'Contents')
const web=join(bundle,'Resources/web')
const {Session}=await import(pathToFileURL(join(web,'protocol.mjs')))
const runtime=join(web,'../workspace/runtime.json')
assert(existsSync(runtime),'请先安装本机工具并重建客户端')
const {modules,chrome}=JSON.parse(readFileSync(runtime))
const option=process.argv[3]
assert(process.argv.length===3 || process.argv.length===4 && ['--web','--listen','--search'].includes(option),'支持 --web、--listen 或 --search')
const {ws:Socket}=createRequire(import.meta.url)(join(modules,'playwright-core/lib/utilsBundle'))
const ordinary=['九点半出门，路上四十分钟，几点能到？',/十点十|10[:：]10|10点10|10点十/]
const cases=option==='--listen'?[
  ['小婷，开始旁听。',null],
  ['我建议周六去森林公园。',null],
  ['我想带上雨伞，最好坐地铁去。',null],
  ['你怎么看？',null],
  ['他说小婷你怎么看？',null],
  ['小婷，帮我们总结一下。',/(?=.*公园)(?=.*(?:伞|地铁))/s],
  ['我同意，咱们带上雨伞。',null],
  ['小婷，结束旁听。',null],
  ordinary,
]:[
  ordinary,
  ['请读一下行李单，里面有没有眼镜盒？',/眼镜盒/,'read_text_file'],
]

// Opening the visible browser is opt-in for the synthetic check.
if (option==='--web' || option==='--search') assert(chrome && existsSync(chrome),'请先安装 Chrome')
if (option==='--search') {
  cases.push(['打开浏览器，搜索西红柿炒鸡蛋。',/搜索|搜到|西红柿|番茄/,'browser_search'])
}
if (option==='--web') {
  cases.push(['用浏览器打开上海博物馆的百鹿尊展览页面，帮我核实到底在哪个馆。',/东馆/,'browser_navigate'])
}

function synthesize(text) {
  const tmp=mkdtempSync(join(tmpdir(),'voice-check-'))
  try {
    const file=join(tmp,'input.wav')
    execFileSync('/usr/bin/say',['-v','Tingting','-o',file,'--file-format=WAVE','--data-format=LEI16@16000',text])
    const wav=readFileSync(file)
    const offset=wav.indexOf('data')
    assert(offset>0)
    return wav.subarray(offset+8,offset+8+wav.readUInt32LE(offset+4))
  } finally { rmSync(tmp,{recursive:true,force:true}) }
}

async function verify() {
  let n=0,samples=0,ready=false,failed,first=0,done=0
  const completed=[],reads=[],turns=[],policies=[]
  const session=new Session({
    speakers:{tags:false,timeline:true,spokenListen:true},selectVoice:()=> 'alloy',
    audio:()=>{ if(!session.reply.started) { samples=0; session.started(); first++ } },
    fail:reason=>{failed=reason},
    clear:reason=>{failed=reason},
    event:m=>{
      if (m.type==='conversation.started') ready=m.workspace_v1===true
      if (m.type==='conversation.response_policy') policies.push([m.policy,m.in_call_context_v1,m.history_active])
      if (m.type==='turn.committed') turns.push(m.asr_correction)
      if (m.type==='tool.finished') reads.push(m.ok && m.name)
      if (m.type==='response.created') completed.push('')
      if (m.type==='response.output_audio_transcript.delta') completed[completed.length-1]+=m.delta
      if (m.type==='error' || m.type==='task.proposed' || m.failure) failed=m.type
    }
  })
  let frames=Buffer.alloc(0)
  const timer=setInterval(()=>{
    if (!ready || failed) return
    const chunk=new Uint8Array(640)
    const speech=frames.length>0 // Known input interval, not a VAD test.
    chunk.set(frames.subarray(0,640))
    frames=frames.subarray(640)
    if (!session.upload(chunk.buffer,Math.floor(performance.now()),speech)) failed='capture'
    if (session.reply?.started) {
      const r=session.reply
      samples=Math.min(r.samples,samples+480)
      const end=r.done && samples===r.samples
      if (end || ++n%6===0) session.playback({
        rendered_samples:samples,buffered_ms:Math.ceil((r.samples-samples)/24),
        position_ms:Math.floor(samples/24),played_ms:Math.floor(samples/24)
      },end?'done':undefined)
      if (end) done++
    }
  },20)
  async function finish() {
    const stop=performance.now()+45000
    const before=done
    while (!failed && before===done && performance.now()<stop) await wait(30)
    assert(!failed && done===before+1,failed||'未完成回复')
    await wait(450)
  }
  try {
    await finish()
    for (const [text,expected,read,input] of inputs) {
      const before=reads.length, replies=completed.length, commits=turns.length
      frames=input
      if (expected===null) {
        const deadline=performance.now()+15000
        while (!failed && turns.length===commits && performance.now()<deadline) await wait(40)
        await wait(1400)
        assert(!failed && turns.length===commits+1,failed||'未收到终稿')
        assert.equal(completed.length,replies,'旁听时插话')
      } else {
        await finish()
        assert.match(completed.at(-1),expected)
      }
      assert.equal(turns.at(-1),'accepted')
      assert.deepEqual(reads.slice(before),read?[read]:[])
      console.log('✓',text,expected===null?'静听':completed.at(-1),read||'')
    }
    assert.equal(turns.length,cases.length)
    assert.equal(first,cases.filter(([,reply])=>reply!==null).length+1)
    if (option==='--listen') assert.deepEqual(policies,[['listen_only',true,false],['normal',false,false]])
  } finally {
    clearInterval(timer)
    session.close()
    await wait(600)
  }
}

const inputs=cases.map(([text,match,tool])=>[text,match,tool,synthesize(text)])
const child=spawn(join(bundle,'MacOS/h5-agent'),['-mac-docker','-root',web],{stdio:['pipe','pipe','ignore']})
try {
  let base=''
  for await(const buf of child.stdout) base+=buf
  globalThis.location=new URL(base.trim())
  assert.equal(location.hostname,'127.0.0.1')
  const r=await fetch(location,{headers:{'Sec-Fetch-Mode':'navigate','Sec-Fetch-Dest':'document'}})
  assert(r.ok && r.headers.has('set-cookie'))
  const cookie=r.headers.get('set-cookie').split(';')[0]
  globalThis.WebSocket=class extends Socket {
    constructor(url,protocol) {
      super(url,protocol,{origin:location.origin,headers:{cookie,'Sec-Fetch-Site':'same-origin'}})
      this.on('error',()=>{})
    }
  }
  await verify()
  console.log('完成 · 合成输入和数字播放回执')
} finally {
  child.stdin.end()
  if (child.exitCode===null) await once(child,'exit')
}
