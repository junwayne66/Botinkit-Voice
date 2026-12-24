// Isolated, synthetic-only Chrome. No CDP trace, browser log, raw message or media is persisted.
import {spawn} from 'node:child_process';
import {existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync} from 'node:fs';
import {homedir, tmpdir} from 'node:os';
import {join, resolve} from 'node:path';
import {setTimeout as delay} from 'node:timers/promises';

const target = 'http://127.0.0.1:18968/';
const out = process.argv[2] && resolve(process.argv[2]);
const auto=process.argv[3]==='auto', fileMode=process.argv[3]==='file', ui=process.argv[3]==='ui';
const boardFile = fileMode && process.env.BOARD_WAV;
const fixture = boardFile || new URL('../../fixtures/audio/input.wav', import.meta.url);
if (!out || process.argv.length>4 || (process.argv.length===4 && !auto && !fileMode && !ui)) {
  console.error('Usage: node web/app/test-browser.mjs <output-directory> [auto|file|ui]');
  process.exit(2);
}

// Only the isolated UI scenario replaces fetch and WebSocket. Real test modes
// retain the live origin, health check, handshake, remote controls and audio.
function installUIFixture() {
  const fetch=window.fetch.bind(window);
  const ready=sessionStorage.getItem('fixtureOffline')!=='1';
  window.fetch=(request,options)=>{
    const url=new URL(request.url||request,location.href);
    if (url.origin!==location.origin || url.pathname!=='/ready') return fetch(request,options);
    return Promise.resolve(Response.json({ready},{status:ready?200:503}));
  };
  let socket;
  window.WebSocket=class extends EventTarget {
    static OPEN=1;
    static CLOSED=3;
    readyState=0;
    bufferedAmount=0;
    constructor(url,protocol) {
      super();
      socket=this;
      this.url=String(url);
      this.protocol=protocol;
      queueMicrotask(()=>{
        this.readyState=1;
        this.dispatchEvent(new Event('open'));
        const format={codecs:['pcm16'],chunk_period_ms:20};
        this.receive('session.created',{capabilities:{
          input_audio:{...format,sample_rates:[16000]}, output_audio:{...format,sample_rate:24000},
          interaction_modes:['call'],supports:{board_markdown:true,playback_ack:true},
        }});
      });
    }
    send(data) {
      if (typeof data!=='string') return;
      const m=JSON.parse(data);
      if(m.type==='conversation.start'){
        this.cid=m.conversation_id;
        queueMicrotask(()=>this.receive('conversation.started',{mode:'call'}));
      }
      if(m.type==='session.heartbeat') this.receive('session.heartbeat_ack',{t:m.t});
    }
    receive(type,fields) {
      const data=JSON.stringify({type,session_id:'ui',conversation_id:this.cid,
        event_id:'s-'+(++this.serial),ts_ms:Math.floor(performance.now()),...fields});
      const event=new MessageEvent('message',{data});
      this.dispatchEvent(event);
      this.onmessage?.(event);
    }
    serial=0;
    close() {
      this.readyState=3;
      this.onclose?.(new CloseEvent('close',{code:1000}));
    }
  };
  window.__emit=(type,fields)=>socket.receive(type,fields);
}

// File mode exercises browser getUserMedia with Chrome's isolated virtual input.
function install(fileMode) {
  const devices = navigator.mediaDevices;
  if (!devices || !window.AudioContext) return;
  const Native = window.AudioContext;
  const contexts = [], tracks = [], inputs = [], sockets = [];
  let source, dest, mode = 'denied';
  const $ = id => document.getElementById(id);
  const counts = {
    requests:0, denied:0, missing:0, opened:0, negotiated:0, invalid:0,
    up:0, down:0, voiceUp:0, voiceDown:0, mutedFrames:0, outputStarts:0,
    starts:0, cancels:0, clears:0, interrupted:0, completed:0, playedMs:0,
    stoppedMs:0, mute:0, unmute:0, hangups:0, replies:0, errors:0, acks:0,
    receivedMs:0, drained:false, localStops:0, voiceWhilePlaying:0,
    boardCap:false, boardNegotiated:false, boardEvents:0, renderedBoard:false,
  };
  let responseEpoch, responseSamples=0, responseEnergy=0, committedAt, firstPCM=null, metrics=null;
  let peakLevel=0;
  let uplinkMuted=false, observedVoice=false, resumedEpoch=false, priorEpoch=-1;
  const current = () => tracks.at(-1);
  const enumerate = async () => mode === 'missing' ? [] : [{
    kind:'audioinput', deviceId:'synthetic', groupId:'fixture', label:'Synthetic microphone',
  }];
  async function gum(options) {
    ++counts.requests;
    if (!options?.audio || mode === 'denied') {
      ++counts.denied;
      throw new DOMException('', 'NotAllowedError');
    }
    if (mode === 'missing') {
      ++counts.missing;
      throw new DOMException('', 'NotFoundError');
    }
    source = new Native({sampleRate:48000});
    inputs.push(source);
    await source.resume();
    dest = source.createMediaStreamDestination();
    const silence = source.createConstantSource();
    silence.offset.value=0;
    silence.connect(dest);
    silence.start();
    const track = dest.stream.getAudioTracks()[0];
    const settings = track.getSettings.bind(track);
    Object.defineProperties(track, {
      label:{value:'Synthetic microphone'},
      getSettings:{value:()=>({...settings(),deviceId:'synthetic'})},
    });
    tracks.push(track);
    return dest.stream;
  }
  if (!fileMode) {
    Object.defineProperties(MediaDevices.prototype, {
      getUserMedia:{value:gum},
      enumerateDevices:{value:enumerate},
    });
    for (const key of ['getUserMedia','webkitGetUserMedia']) {
      Object.defineProperty(navigator,key,{value:(opts,ok,fail)=>gum(opts).then(ok,fail)});
    }

  }
  window.AudioContext = class extends Native {
    constructor(...args) { super(...args); contexts.push(this); }
    createMediaStreamSource(stream) {
      if (fileMode) tracks.push(...stream.getAudioTracks());
      return super.createMediaStreamSource(stream);
    }
    createBufferSource() {
      const node = super.createBufferSource();
      const start = node.start.bind(node);
      const stop = node.stop.bind(node);
      node.stop = (...args) => { stop(...args); ++counts.localStops; };
      node.start = (...args) => {
        if (node.buffer?.getChannelData(0).some(v=>Math.abs(v)>0.001)) ++counts.outputStarts;
        return start(...args);
      };
      return node;
    }
  };

  function observe(frame, up) {
    if (typeof frame==='string') {
      let msg;
      try { msg=JSON.parse(frame); } catch { ++counts.invalid; return; }
      if (up) {
        switch (msg.type) {
          case 'conversation.start': counts.boardNegotiated=msg.board_format==='markdown'; break;
          case 'input_audio.started':
            ++counts.starts;
            if (priorEpoch>=0 && msg.epoch!==priorEpoch) resumedEpoch=true;
            priorEpoch=msg.epoch;
            break;
          case 'input_audio_mute.commit': ++counts.mute; uplinkMuted=true; break;
          case 'input_audio_unmute.commit': ++counts.unmute; uplinkMuted=false; break;
          case 'response.cancel': ++counts.cancels; break;
          case 'conversation.end': ++counts.hangups; break;
          case 'playback.ack': ++counts.acks; break;
          case 'playback.stopped':
            if (msg.reason==='done' && Number.isFinite(msg.played_ms) && msg.played_ms>0) {
              ++counts.completed;
              counts.playedMs=msg.played_ms;
              counts.receivedMs=Math.floor(responseSamples/24);
              counts.drained=msg.epoch===responseEpoch && counts.receivedMs===msg.played_ms &&
                msg.position_ms===msg.played_ms && msg.buffered_ms===0;
            } else if (msg.reason==='interrupt') {
              ++counts.interrupted;
              counts.stoppedMs=Number.isFinite(msg.played_ms) ? msg.played_ms : 0;
            }
            break;
        }
      } else {
        switch (msg.type) {
          case 'session.created': counts.boardCap=msg.capabilities?.supports?.board_markdown===true; break;
          case 'response.board.display':
            if (msg.epoch===responseEpoch && msg.format==='markdown' && msg.markdown?.trim()) ++counts.boardEvents;
            break;
          case 'turn.committed': committedAt=performance.now(); break;
          case 'response.created':
            ++counts.replies;
            responseEpoch=msg.epoch;
            responseSamples=responseEnergy=0;
            firstPCM=metrics=null;
            break;
          case 'metrics.turn': {
            const {asr_http,llm_http,tts_http,deltas,samples}=msg;
            if (msg.epoch!==responseEpoch ||
                ![asr_http,llm_http,tts_http,deltas,samples].every(Number.isSafeInteger)) {
              ++counts.invalid;
              break;
            }
            metrics={asr_http,llm_http,tts_http,deltas,samples,firstPCM};
            break;
          }
          case 'output_audio_buffer.clear': ++counts.clears; break;
          case 'error': ++counts.errors; break;
        }
      }
      return;
    }
    if (frame instanceof Blob) {
      frame.arrayBuffer().then(bytes=>observe(bytes,up));
      return;
    }
    const data = ArrayBuffer.isView(frame)
      ? new DataView(frame.buffer,frame.byteOffset,frame.byteLength) : new DataView(frame);
    if (data.byteLength<18 || data.byteLength%2 || data.byteLength>(up?656:976) ||
        data.getUint8(0)!==(up?0x11:0x12) || data.getUint8(1)!==0 ||
        (data.byteLength<(up?656:976) && !(data.getUint8(2)&2))) {
      ++counts.invalid;
      return;
    }
    let signal=false, energy=0;
    for(let i=16;i<data.byteLength;i+=2) {
      const sample=data.getInt16(i,true);
      if (Math.abs(sample)>32) signal=true;
      energy+=sample*sample;
    }
    if (up) {
      ++counts.up;
      if (signal) ++counts.voiceUp;
      if (signal && $('status').dataset.state==='playing') ++counts.voiceWhilePlaying;
      if (uplinkMuted) ++counts.mutedFrames;
    } else {
      ++counts.down;
      if (data.getUint16(4,true)===responseEpoch) {
        if (energy && firstPCM===null && committedAt!==undefined)
          firstPCM=Math.round((performance.now()-committedAt)*100)/100;
        responseSamples+=(data.byteLength-16)/2;
        responseEnergy+=energy;
      }
      if (signal) ++counts.voiceDown;
    }
  }
  const OriginalSocket = window.WebSocket;
  window.WebSocket = class extends OriginalSocket {
    constructor(...args) {
      super(...args);
      sockets.push(this);
      ++counts.opened;
      this.addEventListener('open',()=>{
        if (new URL(this.url).pathname==='/vfs' && this.protocol==='vfs.v1') ++counts.negotiated;
        else ++counts.invalid;
      });
      this.addEventListener('message',e=>observe(e.data,false));
    }
    send(data) { super.send(data); observe(data,true); }
  };
  const visible = el => !!el?.checkVisibility({opacityProperty:true,visibilityProperty:true});
  const seen={user:new Set(),bot:new Set()};
  const boardPainted=()=>visible($('board')) && !!$('board').childElementCount && !!$('board').textContent.trim();
  const waveLevel=()=>Number($('wave')?.dataset.level);
  new MutationObserver(()=>{
    // Interrupted or aged-out captions disappear. Count each turn once when
    // first visible, not by summing partials or rows remaining at hangup.
    for(const role of ['user','bot']){
      for(const row of document.querySelectorAll('#subtitles .'+role+'[data-turn]')){
        const caption=row.querySelector('p');
        if (visible(caption) && caption.textContent.trim()) seen[role].add(row.dataset.turn);
      }
    }
    if (boardPainted()) counts.renderedBoard=true;
    if ($('signal')?.dataset.state==='voice' && visible($('wave'))) {
      observedVoice=true;
      const level=waveLevel();
      if (level>0 && level<=1) peakLevel=Math.max(peakLevel,level);
    }
  }).observe(document,{subtree:true,childList:true,attributes:true,characterData:true,
    attributeFilter:['data-state','data-level','hidden','data-turn']});

  window.__lab = {
    mode(value) { mode=value; },
    async speak(b64) {
      const src=source.createBufferSource();
      src.buffer=await source.decodeAudioData(Uint8Array.from(atob(b64),c=>c.charCodeAt(0)).buffer);
      src.connect(dest);
      src.start(source.currentTime+0.15);
    },
    block() {
      const track=current();
      Object.defineProperty(track,'muted',{value:true,configurable:true});
      track.dispatchEvent(new Event('mute'));
    },
    end() {
      const track=current();
      track.stop();
      track.dispatchEvent(new Event('ended'));
    },
    async dispose() { await Promise.all(inputs.map(c=>c.state==='closed'?undefined:c.close())); },
    snapshot() {
      const state=$('status')?.dataset.state;
      const signal=$('signal')?.dataset.state;
      const transcripts=seen.user.size, repliesShown=seen.bot.size;
      const health=$('health')?.dataset.state;
      const visibleText=document.body?.innerText||'';
      const reason=['回复音频积压超过上限','音频中断','上行积压','麦克风已断开','连接超时',
        '下行音频不连续','与语音服务的连接已断开','控制序号中断','采播失败'].find(s=>visibleText.includes(s));
      return {
        noSignalWarning:$('status')?.textContent==='尚未检测到有效声音',
        connectedTitle:$('status')?.textContent==='通话已连接',
        ...counts, observedVoice, resumedEpoch, peakLevel, metrics, responseSamples, reason,
        health:['ready','unavailable','checking'].includes(health)?health:'other',
        boardVisible:boardPainted(),boardEmpty:$('board')?.childElementCount===0,
        wave:waveLevel(),
        noDebug:!document.querySelector('#rms,#frames,#up,#down,#cuts,#output,.footnote') &&
          !/dBFS|浏览器采播|本页不保存录音|上行\s*\d|下行\s*\d|环境声也可能触发|你说的话和语音回复/.test(visibleText),
        downRmsDbfs:responseEnergy?Math.round(1000*Math.log10(responseEnergy/responseSamples/32768**2))/100:null,
        state:['idle','permission','connecting','connected','playing','thinking','muted','denied','missing','ended','error'].includes(state)?state:'other',
        signal:['idle','waiting','zero','weak','voice','muted','blocked','ended'].includes(signal)?signal:'other',
        live:tracks.filter(t=>t.readyState==='live').length,
        openContexts:contexts.filter(c=>c.state!=='closed').length,
        contexts:contexts.length, tracks:tracks.length,
        openSockets:sockets.filter(s=>s.readyState!==OriginalSocket.CLOSED).length,
        device:!!$('device')?.options.length && $('deviceName')?.textContent==='Synthetic microphone',
        transcripts, repliesShown, messages:transcripts>0 && repliesShown>0,
        enabled:!!$('start') && !$('start').disabled && !$('start').hidden,
        interruptible:!!$('interrupt') && !$('interrupt').disabled,
        clipped:document.documentElement.scrollWidth>innerWidth+1,
      };
    },
  };
}

mkdirSync(out,{recursive:true});
const profile=mkdtempSync(join(tmpdir(),'vfs-ui-'));
// In file mode leave MediaDevices unmodified. Drive Chrome's own virtual
// microphone with the same PCM and enough lead-in to finish the WSS handshake.
const mediaFlags=['--use-fake-device-for-media-stream'];
if (fileMode) {
  const wav=readFileSync(fixture);
  const n=wav.indexOf('data',36);
  if(n<0 || wav.readUInt32LE(24)!==16000) throw Error('unexpected test input');
  const speech=wav.subarray(n+8,n+8+wav.readUInt32LE(n+4));
  const padded=Buffer.concat([wav.subarray(0,36),Buffer.from('data'),Buffer.alloc(4),
    Buffer.alloc(4*32000),speech,Buffer.alloc(25*32000)]);
  padded.writeUInt32LE(padded.length-8,4);
  padded.writeUInt32LE(padded.length-44,40);
  const audio=join(profile,'synthetic.wav');
  writeFileSync(audio,padded);
  mediaFlags.push('--disable-features=AudioServiceOutOfProcess','--use-fake-ui-for-media-stream','--use-file-for-fake-audio-capture='+audio);
} else mediaFlags.push('--deny-permission-prompts');
const browser = process.env.CHROME || (process.platform === 'darwin' &&
  ['/Applications', join(homedir(), 'Applications')].map(base =>
    join(base, 'Google Chrome.app/Contents/MacOS/Google Chrome')).find(existsSync)) || 'google-chrome';
const chrome=spawn(browser,[
  '--user-data-dir='+profile, '--no-first-run','--no-default-browser-check','--disable-extensions',
  '--disable-sync','--disable-background-networking','--headless=new','--mute-audio',
  ...mediaFlags,'--remote-debugging-pipe','about:blank',
],{stdio:['ignore','ignore','ignore','pipe','pipe']});

const result={ok:false,mode:ui?'ui':boardFile?'board-file':fileMode?'file':auto?'auto':'button'};
let phase='launch', last, pendingId=0, inbox='', session, disconnected=false;
const waiting=new Map();
function shut() {
  disconnected=true;
  for (const pending of waiting.values()) pending.reject(new Error());
  waiting.clear();
}
chrome.on('error',shut);
chrome.on('exit',shut);
chrome.stdio[3].on('error',shut);
chrome.stdio[4].setEncoding('utf8').on('data',chunk=>{
  const entries=(inbox+chunk).split('\0');
  inbox=entries.pop();
  for(const line of entries) {
    if (!line) continue;
    const msg=JSON.parse(line);
    const entry=waiting.get(msg.id);
    if (!entry) continue;
    waiting.delete(msg.id);
    if (msg.error) entry.reject(new Error());
    else entry.resolve(msg.result);
  }
});
async function call(method,params={},sessionId=session) {
  if (disconnected) throw new Error();
  const id=++pendingId;
  let timer;
  try {
    return await new Promise((resolve,reject)=>{
      waiting.set(id,{resolve,reject});
      timer=setTimeout(()=>reject(new Error()),12000);
      chrome.stdio[3].write(JSON.stringify({method,params,id,sessionId})+'\0');
    });
  } finally {
    waiting.delete(id);
    clearTimeout(timer);
  }
}
async function evaluate(expression) {
  const response=await call('Runtime.evaluate',{expression,awaitPromise:true,returnByValue:true});
  if(response.exceptionDetails) throw new Error();
  return response.result.value;
}
function check(condition) { if(!condition) throw new Error(); }
async function sample() {
  last=await evaluate('window.__lab?.snapshot()');
  return last;
}
async function until(name,test,ms=8000) {
  phase=name;
  const deadline=Date.now()+ms;
  while (Date.now()<deadline) {
    const state=await sample();
    if (state && test(state)) return state;
    if (state && (state.state==='error' || state.invalid || state.errors)) break;
    await delay(45);
  }
  throw new Error();
}
async function click(id) {
  phase='click-'+id;
  const point=await evaluate('('+((id)=>{
    const el=document.getElementById(id);
    if(!el || el.disabled) return null;
    const target=el.labels?.[0] && !el.offsetWidth ? el.labels[0] : el;
    target.scrollIntoView({behavior:'instant',block:'center'});
    const r=target.getBoundingClientRect();
    if(!r.width || !r.height) return null;
    return {x:r.x+r.width/2,y:r.y+r.height/2};
  }).toString()+')('+JSON.stringify(id)+')');
  check(point);
  for(const type of ['mousePressed','mouseReleased'])
    await call('Input.dispatchMouseEvent',{type,...point,button:'left',clickCount:1});
}
async function viewport(mobile) {
  await call('Emulation.setDeviceMetricsOverride',{
    width:mobile?390:1440,height:mobile?844:940,deviceScaleFactor:1,mobile,
  });
  await evaluate('window.scrollTo({top:0,behavior:"instant"})');
  await delay(180);
}
async function screenshots(label) {
  phase='screenshots-'+label;
  // Only the UI scenario uses fixed, public text; hide live subtitle/board
  // containers rather than individual rows so that late events stay hidden.
  const scrub=syntheticUI=> {
    const privateNodes=new Set(document.querySelectorAll(syntheticUI ?
      'input[type=password],[data-private]' : '#subtitles,#board,input[type=password],[data-private]'));
    const nodes=document.createTreeWalker(document.body,NodeFilter.SHOW_TEXT);
    for(let node=nodes.nextNode();node;node=nodes.nextNode()){
      if (/https?:\/\/|wss?:\/\/|(?:\d{1,3}\.){3}\d{1,3}|Bearer\s|\b[A-Za-z0-9_-]{30,}\b/i.test(node.nodeValue))
        privateNodes.add(node.parentElement);
    }
    for (const el of privateNodes) {
      el.dataset.scrubbed=el.style.visibility;
      el.style.setProperty('visibility','hidden','important');
    }
    return [...privateNodes].every(el=>getComputedStyle(el).visibility==='hidden');
  };
  for (const mobile of [false,true]) {
    await viewport(mobile);
    await sample();
    if (label === 'idle') {
      check(await evaluate(`document.title === 'Botinkit-Voice · 语音通话' &&
        document.querySelector('.brand').innerText.trim() === 'Botinkit-Voice' &&
        document.querySelector('.brand').getBoundingClientRect().right <=
          document.getElementById('health').getBoundingClientRect().left`));
    }
    check(await evaluate('('+scrub.toString()+')('+ui+')'));
    const {data}=await call('Page.captureScreenshot',{format:'png',captureBeyondViewport:false});
    writeFileSync(join(out,(mobile?'mobile-':'desktop-')+label+'.png'),Buffer.from(data,'base64'));
    await evaluate('document.querySelectorAll("[data-scrubbed]").forEach(el=>{el.style.visibility=el.dataset.scrubbed;delete el.dataset.scrubbed})');
    check(!last.clipped && last.noDebug);
  }
  await viewport(false);
}
const clean = s => !s.live && !s.openContexts && !s.openSockets;
const inject = ()=>evaluate('__lab.speak('+JSON.stringify(readFileSync(fixture).toString('base64'))+')');

async function healthIcon(expected) {
  const s=await until('health-'+expected,s=>s.health===expected,12000);
  check(s.noDebug && s.boardEmpty);
  const icon=await evaluate('('+(()=>{
    const el=document.getElementById('health');
    const colors=[el,...el.querySelectorAll('svg,svg *')].flatMap(n=>{
      const css=getComputedStyle(n);
      return [css.color,css.fill,css.stroke,css.backgroundColor];
    }).map(c=>c.match(/^rgb\((\d+), (\d+), (\d+)\)$/)).filter(Boolean);
    return {
      icon:!!el.querySelector('svg') && !!el.getAttribute('aria-label') &&
        !el.innerText.trim() && el.checkVisibility({opacityProperty:true,visibilityProperty:true}),
      green:colors.some(([,r,g,b])=>Number(g)>Number(r)+20 && +g>+b),
      red:colors.some(([,r,g,b])=>Number(r)>Number(g)+20 && +r>+b),
    };
  }).toString()+')()');
  check(icon.icon && (expected==='ready'?icon.green:icon.red));
  result[expected]=true;
}

async function exerciseUI() {
  await evaluate('__lab.mode("synthetic")');
  await click('start');
  const silent=await until('ui-zero',s=>s.signal==='zero' && s.up>=10);
  check(silent.boardCap && silent.boardNegotiated && silent.wave===0 && silent.boardEmpty && silent.negotiated===1);
  const id={turn_id:'turn-1',revision:1,epoch:1,response_id:'r-1',item_id:'i-1'};
  const send=(type,fields={})=>evaluate('__emit('+JSON.stringify(type)+','+JSON.stringify({...id,...fields})+')');
  await send('turn.committed');
  await send('response.created');
  const speech='conversation.item.input_audio_transcription.';
  async function caption(text,partial){
    const visibleCaption=await evaluate('('+(()=>{
      const users=document.querySelectorAll('#subtitles .user');
      const p=users[0]?.querySelector('p');
      return {count:users.length,text:p?.textContent,partial:users[0]?.classList.contains('partial'),
        visible:p?.checkVisibility({opacityProperty:true,visibilityProperty:true})};
    }).toString()+')()');
    check(visibleCaption.count===1 && visibleCaption.visible && visibleCaption.text===text &&
      visibleCaption.partial===partial);
  }
  phase='partial-replacement';
  await send(speech+'delta',{text:'解释'});
  await caption('解释',true);
  await send(speech+'delta',{text:'解释一下光伏',revision:2});
  await caption('解释一下光伏',true);
  await send(speech+'delta',{text:'过期片段',revision:1});
  await caption('解释一下光伏',true);
  await send(speech+'completed',{text:'请解释光伏发电',revision:3});
  await send(speech+'completed',{text:'请解释光伏发电',revision:3});
  await send(speech+'delta',{text:'迟到片段',revision:2});
  await caption('请解释光伏发电',false);
  result.partialReplaced=result.staleIgnored=result.oneFinal=true;
  phase='subtitle-isolation';
  await send('response.output_audio_transcript.delta',{delta:'还未播放的普通回复'});
  await send('response.text',{text:'普通消息'});
  await send('tool.log',{text:'工具日志'});
  await delay(150);
  const ordinary=await sample();
  check(!ordinary.renderedBoard && ordinary.boardEmpty && !ordinary.repliesShown && !ordinary.down &&
    !ordinary.outputStarts && ordinary.wave===0);
  result.noBoardOnSpeech=result.noSubtitleBeforePlayback=true;
  await screenshots('subtitles');

  phase='board-rejection';
  const display='response.board.display';
  await send(display,{format:'html',markdown:'<b>不是 Markdown</b>'});
  await send(display,{format:'markdown',response_id:'unknown',markdown:'旧的展示请求'});
  check((await sample()).boardEmpty);
  const example=['## 光伏发电','- **吸收**阳光','- 将光能转化为电能',
    '| 单元 | 作用 |','| --- | --- |','| 电池片 | 发电 |','| 逆变器 | 转换 |',
    '```text','阳光 → 电能','```','[进一步阅读](https://example.org/solar)'].join('\n');
  await send(display,{format:'markdown',markdown:example});
  await until('board-display',s=>s.boardVisible);
  check(await evaluate('('+(()=>{
    const board=document.getElementById('board');
    const a=board.querySelector('a');
    return board.querySelector('h2')?.textContent==='光伏发电' &&
      board.querySelector('ul strong') && board.querySelectorAll('table tbody tr').length===2 &&
      board.querySelector('pre code')?.textContent==='阳光 → 电能' &&
      a?.href==='https://example.org/solar' && a.relList.contains('noopener') &&
      a.relList.contains('noreferrer') && !board.innerText.includes('普通回复');
  }).toString()+')()'));
  result.markdown=true;
  await screenshots('board');
  phase='duplicate-display';
  await send(display,{format:'markdown',markdown:'## 重复展示'});
  check(await evaluate(`document.querySelector('#board h2')?.textContent==='光伏发电'`));
  result.duplicateIgnored=true;

  await click('interrupt');
  await until('ui-interrupted',s=>s.interrupted===1 && s.cancels===1);
  await send(display,{format:'markdown',revision:4,markdown:'## 迟到展示'});
  await send(speech+'completed',{text:'迟到识别',revision:4});
  await send('response.output_audio_transcript.delta',{delta:'迟到回答'});
  await delay(160);
  check(await evaluate(`!document.querySelector('#board').textContent.includes('迟到') &&
    !document.querySelector('#subtitles').textContent.includes('迟到')`));
  check(!(await sample()).repliesShown);
  result.lateAfterInterruptRejected=true;

  phase='board-security';
  const second={turn_id:'turn-2',epoch:2,response_id:'r-2',item_id:'i-2'};
  await send('turn.committed',second);
  await send('response.created',second);
  await send(display,{format:'markdown',markdown:'## 迟到展示'});
  check(await evaluate(`!document.querySelector('#board').textContent.includes('迟到')`));
  const hostile=['## 安全测试','<img src=x onerror=alert(1)>','<iframe srcdoc=unsafe>',
    '[链接](javascript:alert(1)) [数据](data:text/html,x) [外部](//example.org)',
    '![隐式图片](https://example.invalid/disabled.png)'].join('\n');
  await send(display,{...second,format:'markdown',markdown:hostile});
  check(await evaluate(`document.querySelector('#board h2')?.textContent==='安全测试' &&
    !document.querySelector('#board :is(a,img,script,style,iframe,object,embed,svg,link,form,[src],[onerror])')`));
  result.hostileRejected=true;
  await click('hangup');
  await until('ui-released',s=>s.state==='ended' && clean(s));
  result.released=true;
  await evaluate('sessionStorage.setItem("fixtureOffline","1")');
  await call('Page.navigate',{url:target});
  await healthIcon('unavailable');
  check(!last.opened && !last.requests && clean(last));
  await screenshots('unavailable');
}

try {
  const {targetId}=await call('Target.createTarget',{url:'about:blank'});
  session=(await call('Target.attachToTarget',{targetId,flatten:true})).sessionId;
  phase='install';
  await call('Page.enable');
  const bootstrap=ui?'('+installUIFixture.toString()+')();':'';
  await call('Page.addScriptToEvaluateOnNewDocument',{source:bootstrap+'('+install.toString()+')('+fileMode+')'});
  await call('Page.navigate',{url:target});
  await until('idle',s=>s.state==='idle' && s.enabled);
  await healthIcon('ready');
  await screenshots('idle');
  result.brand=true;
  check(last.requests===0 && last.opened===0 && clean(last));
  result.idleNoAccess=true;
  if (ui) {
    await exerciseUI();
  } else if (fileMode) {
    await click('start');
    const complete=await until('chrome-virtual-input',s=>s.completed===1 && s.drained && s.messages,35000);
    check(complete.live===1 && complete.negotiated===1 && !complete.errors && !complete.invalid &&
      complete.voiceUp>0 && complete.voiceDown>0 && complete.observedVoice && complete.outputStarts>0 &&
      complete.metrics?.asr_http===200 && complete.metrics.llm_http===200 && complete.metrics.tts_http===200);
    result.metrics=complete.metrics;
    check(complete.peakLevel>0 && complete.noDebug);
    if (boardFile) {
      check(complete.boardCap && complete.boardNegotiated && complete.boardEvents>0 && complete.boardVisible);
      result.explicitBoardEvents=complete.boardEvents;
    } else {
      check(!complete.boardEvents && complete.boardEmpty && !complete.renderedBoard);
      result.noBoardOnSpeech=true;
    }
    result.dom={peakLevel:complete.peakLevel, transcripts:complete.transcripts, replies:complete.repliesShown};
    result.audio={up:complete.up,voiced:complete.voiceUp,down:complete.down,playedMs:complete.playedMs,receivedMs:complete.receivedMs};
    await click('hangup');
    await until('released',s=>s.state==='ended' && clean(s));
    result.released=true;
  } else {
    for (const mode of ['denied','missing']) {
      await evaluate('__lab.mode('+JSON.stringify(mode)+')');
      await click('start');
      await until(mode,s=>s.state===mode && s.enabled && clean(s));
      check(last.up===0 && last.opened===0 && last[mode]===1);
      result[mode]=true;
    }
    await evaluate('__lab.mode("synthetic")');
    const autoChecked=()=>evaluate('document.getElementById("auto").checked');
    if(!auto && await autoChecked()) await click('auto');
    check(await autoChecked()===auto);
    await click('start');
    const silent=await until('zero',s=>s.state==='connected' && s.signal==='zero' && s.up>=12,26000);
    check(silent.device && silent.wave===0 && !silent.observedVoice && silent.voiceUp===0 &&
      silent.negotiated===1 && silent.replies===0);
    result.zeroFrames=silent.up;
    await until('initial-no-sound',s=>s.noSignalWarning && s.signal==='zero' && !s.observedVoice,5000);
    result.initialNoSound=true;
    await screenshots('active');
    await click('mute');
    const muted=await until('muted',s=>s.mute===1 && s.state==='muted' && s.signal==='muted');
    await delay(750);
    const held=await sample();
    check(held.up===muted.up && !held.mutedFrames && !held.observedVoice && !held.voiceUp && held.wave===0);
    result.mutedExtraFrames=held.up-muted.up;
    await click('mute');
    await until('resumed',s=>s.unmute===1 && s.resumedEpoch && s.up>=held.up+5);
    phase='first-injection';
    await inject();
    await until('voice',s=>s.signal==='voice' && s.observedVoice && s.peakLevel>0 && s.wave>0);
    await screenshots('voice');
    const playing=await until('first-response',s=>s.state==='playing' && s.interruptible &&
      s.voiceUp>0 && s.observedVoice && s.voiceDown>=5 && s.replies===1,60000);
    if (auto) {
      phase='speech-over-playback';
      check(await autoChecked());
      await inject();
    } else await click('interrupt');
    await until('interrupted',s=>s.cancels===1 && s.interrupted===1 && s.state!=='playing');
    check(last.completed===0 && last.mutedFrames===0 && last.stoppedMs>0);
    result.interrupted=true;
    const stopped=last;
    if (auto) {
      check(stopped.localStops>playing.localStops && stopped.voiceWhilePlaying>playing.voiceWhilePlaying);
      result.voiceDuringPlayback=stopped.voiceWhilePlaying-playing.voiceWhilePlaying;
      result.localStops=stopped.localStops-playing.localStops;
    } else {
      phase='second-injection';
      await inject();
    }
    // Automatic interruption itself supplies turn two. Never inject a third utterance.
    await until('continued-upload',s=>s.up>=stopped.up+5 && s.voiceUp>stopped.voiceUp && s.starts===stopped.starts);
    const completed=await until('complete-response',s=>s.replies===2 && s.completed===1 && s.playedMs>0 &&
      s.voiceDown>playing.voiceDown && s.voiceUp>stopped.voiceUp && s.down>playing.down && s.messages,90000);
    check(completed.cancels===1 && completed.invalid===0 && completed.errors===0 && completed.contexts>0 &&
      completed.outputStarts>playing.outputStarts && completed.acks>0 && completed.drained);
    await until('quiet-after-response',s=>s.state==='connected' && s.signal==='zero');
    check(last.connectedTitle && !last.noSignalWarning && last.wave===0);
    result.quietAfterSpeech=true;
    const m=completed.metrics;
    phase='turn-metrics';
    check(m && m.asr_http===200 && m.llm_http===200 && m.tts_http===200 && m.deltas>0 &&
      m.samples===completed.responseSamples && Number.isFinite(m.firstPCM) && m.firstPCM>=0);
    check(completed.transcripts>=2 && completed.repliesShown>=2 && Number.isFinite(completed.downRmsDbfs));
    result.metrics=m;
    check(!completed.boardEvents && completed.boardEmpty && !completed.renderedBoard && completed.noDebug);
    result.noBoardOnSpeech=true;
    result.dom={voice:completed.observedVoice,peakLevel:completed.peakLevel,
      transcripts:completed.transcripts,replies:completed.repliesShown};
    result.voicedAfterStop=completed.voiceUp-stopped.voiceUp;
    result.audio={up:completed.up,down:completed.down,voiced:completed.voiceUp,
      responses:completed.replies,cancel:completed.cancels,stoppedMs:completed.stoppedMs,
      done:completed.completed,playedMs:completed.playedMs,receivedMs:completed.receivedMs,
      scheduled:completed.outputStarts,acks:completed.acks,downRmsDbfs:completed.downRmsDbfs};
    await click('hangup');
    const released=await until('released',s=>s.state==='ended' && s.enabled && s.hangups===1 && clean(s));
    await delay(220);
    check((await sample()).up===released.up);
    result.released=true;
    await click('start');
    const again=await until('redial',s=>s.state==='connected' && s.negotiated===2 &&
      s.tracks>released.tracks && s.up>=released.up+5,24000);
    check(again.live===1 && again.openContexts>0);
    result.redial=true;
    await evaluate('__lab.block()');
    const blocked=await until('track-muted',s=>s.signal==='blocked' && s.mute===2);
    await delay(250);
    check((await sample()).up===blocked.up);
    result.systemBlocked=true;
    await evaluate('__lab.end()');
    const final=await until('track-ended',s=>s.state==='ended' && clean(s));
    check(final.errors===0 && final.invalid===0 && !final.mutedFrames);
    result.closed={sockets:final.opened,contexts:final.contexts,tracks:final.tracks};
  }
  result.ok=true;
} catch {
  result.phase=phase;
  if (last) result.stats=last;
  process.exitCode=1;
} finally {
  if (session && !disconnected) await evaluate('window.__lab?.dispose()').catch(()=>{});
  if (!disconnected) {
    const stopped=new Promise(resolve=>chrome.once('exit',resolve));
    chrome.kill();
    const force=setTimeout(()=>chrome.kill('SIGKILL'),2500);
    await stopped;
    clearTimeout(force);
  }
  rmSync(profile,{recursive:true,force:true,maxRetries:3});
  const json=JSON.stringify(result);
  writeFileSync(join(out,'result.json'),json+'\n');
  console.log(json);
}
