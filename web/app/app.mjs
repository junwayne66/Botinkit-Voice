import {renderBoard} from './board.mjs'
import {Subtitles} from './subtitles.mjs'
import {watchService} from './readiness.mjs'
import {CallMedia} from './media.mjs'
import {MacMedia,nativeAudio} from './mac-media.mjs'
import {initPeople} from './people.mjs'
import {initTasks} from './tasks.mjs'
import {Session} from './protocol.mjs'

const $ = id => document.getElementById(id)
const show = (id,text) => { if ($(id).textContent!==text) $(id).textContent=text }
function state(id, value, text) {
  $(id).dataset.state=value
  show(id,text)
}
function status(value,text) { state('status',value,text) }
const people=nativeAudio?initPeople(nativeAudio):null
const tasks=nativeAudio?initTasks(nativeAudio):null
const captions=new Subtitles($('subtitles'),nativeAudio?'小婷':'助手')
function clearBoard() {
  $('panel').hidden=true
  $('board').replaceChildren()
}
function notice(text='') {
  show('notice',text)
  $('notice').hidden=!text
}
watchService($('health'))
const wave = [10,18,30,48,26,58,82,44,70,100,65,39,77,54,29,49,30,18,10]
for (const height of wave) {
  const bar=document.createElement('i')
  bar.style.height=height+'%'
  $('wave').append(bar)
}

const AudioHost=nativeAudio?MacMedia:CallMedia
const voiceNames={alloy:'在线默认',Tingting:'婷婷 · Mac',Meijia:'美嘉 · Mac'}
function selectVoice(voices) {
  const picker=$('voice'), previous=picker.value
  picker.replaceChildren(...voices.map(v=>new Option(voiceNames[v],v)))
  if (voices.includes(previous)) picker.value=previous
  $('voiceRow').hidden=voices.length<2
  return picker.value
}
if (nativeAudio) {
  $('auto').parentElement.hidden=true
  $('device').hidden=true
  $('deviceName').hidden=false
  show('deviceName','系统默认设备')
  fetch('/vfs/voices',{cache:'no-store',redirect:'error'}).then(r=>r.ok?r.json():null).then(voices=>{
    if (!call && voices) selectVoice(voices)
  }).catch(()=>{}) // The negotiated live list is authoritative.
  $('voice').onchange=()=>{
    call?.socket?.setVoice($('voice').value)
    call?.media.observe?.('voice',{index:$('voice').selectedIndex})
  }
}
async function devices() {
  if (nativeAudio) return
  if (!navigator.mediaDevices?.enumerateDevices) return
  try {
    const list=await navigator.mediaDevices.enumerateDevices()
    const select=$('device'), selected=select.value
    const names=list.filter(d=>d.kind==='audioinput' && d.deviceId && d.deviceId!=='default')
    select.replaceChildren(new Option('系统默认设备',''), ...names.map((d,i)=>new Option(d.label||'麦克风 '+(i+1),d.deviceId)))
    if (names.some(d=>d.deviceId===selected)) select.value=selected
  } catch { /* Permission may be required before labels are available. */ }
}

const errors={
  NotAllowedError:['denied','请允许使用麦克风'],
  NotFoundError:['missing','未找到麦克风'],
  OverconstrainedError:['missing','请更换麦克风'],
  NotReadableError:['error','无法读取麦克风'],
  SecurityError:['denied','麦克风需要安全连接']
}
let call=null,lastEnd
function level(rms) {
  const v=rms<.003?0:Math.min(1,Math.sqrt(rms*4))
  $('wave').dataset.level=v.toFixed(3)
  $('wave').style.transform='scaleY('+(0.32+v*.85)+')'
}
// A bounded set of numeric diagnostics, never transcript text, device names or audio.
function trace(kind,data={}) { console.debug('vfs',kind,Math.round(performance.now()),JSON.stringify(data)) }

class Call {
  constructor() {
    this.listening=false
    this.listenStatus='旁听中'
    this.speech=0
    this.peak=this.power=this.lastFrame=this.voicedAt=0
    this.muted=this.blocked=this.playing=false
    this.media=new AudioHost({
      onFrame:(...args)=>this.frame(...args),
      onTrack:kind=>this.track(kind),
      onPlay:yes=>this.playingNow(yes),
      onCursor:()=>this.reportProgress(),
      onGap:()=>{
        this.socket.captureGap()
        captions.discardDraft()
        this.resetLevel()
        notice('收音中断，请重说')
        trace('capture_gap',{epoch:this.socket.epoch})
      },
      onError:err=>this.error(err)
    })
  }

  async start() {
    this.profileOptions=people?.begin()
    this.media.profileOptions=this.profileOptions
    this.labels=new Map()
    captions.reset()
    clearBoard()
    notice()
    $('start').hidden=true
    $('incall').hidden=false
    $('voice').disabled=true
    $('mute').disabled=$('interrupt').disabled=true
    $('device').disabled=true
    $('mute').querySelector('span').textContent='闭麦'
    $('mute').querySelector('use').setAttribute('href','#i-off')
    show('time','00:00')
    state('signal','waiting','')
    status('permission','请求麦克风权限')
    try {
      if (!isSecureContext || (!nativeAudio && !navigator.mediaDevices?.getUserMedia)) throw new DOMException('','SecurityError')
      const input=await this.media.start($('device').value)
      if (call!==this) return
      this.input=input
      this.boundAt=performance.now()
      $('device').hidden=true
      $('deviceName').hidden=false
      show('deviceName',input.device||'系统默认麦克风')
      $('permission').hidden=false
      $('deviceName').title=(input.rate/1000)+' kHz · '+(input.aec ? '回声消除已请求':'回声消除未确认')
      devices()
      status('connecting','正在连接')
      this.socket=new Session({
        ...(nativeAudio?{
          selectVoice,
          congestion:queued=>{
            captions.discardDraft()
            this.resetLevel()
            notice('收音中断，请重说')
            this.media.observe('uplink',{queued})
          },
          resetCapture:()=>this.media.resetCapture(),
          scope:(scope,withdrawn,groups)=>{
            this.labels.clear()
            this.media.send('scope',{scope,withdrawn,groups}).catch(()=>this.end('error','发言人状态异常'))
          },
          speakers:{tags:this.profileOptions.segments,context:this.profileOptions.context,
            control:true,roomGroups:this.profileOptions.roomGroups,
            timeline:true,spokenListen:true,history:this.profileOptions.history,
            voiceprints:true,match:this.profileOptions.match,call:this.media.id},
          identify:async m=>{
            const label=await this.media.identify(m)
            if (call===this && label?.name) this.labels.set(label.tag,label.name)
            return label
          }
        }:{}),
        event:(m,partial)=>this.event(m,partial),
        audio:pcm=>{
          if (!this.hadAudio) {
            this.hadAudio=true
            trace('first_pcm',{epoch:this.socket.reply.epoch})
          }
          this.media.play(pcm)
        },
        clear:(reason='flush')=>this.stopReply(reason),
        fail:text=>this.end('error','连接中断',text)
      })
      if (this.blocked) this.socket.mute(true)
      this.timer=setInterval(()=>this.refresh(),100)
      if (!nativeAudio) this.progress=setInterval(()=>this.reportProgress(),40)
    } catch (err) {this.error(err)}
  }

  reportProgress() {
    if (!this.playing || call!==this) return
    const progress=this.media.progress()
    this.socket.playback(progress)
    captions.advance(progress.position_ms)
  }
  error(err) {
    if (call!==this) return
    if (err?.name==='AudioInterrupted') return this.end('error','音频中断')
    this.end(...(errors[err?.name] || ['error','采播失败']))
  }
  track(kind) {
    if (call!==this) return
    trace('track',{kind})
    if (kind==='ended') { this.end('ended','麦克风已断开'); return }
    this.blocked=kind==='muted'
    this.resetLevel()
    this.socket?.mute(this.blocked||this.muted)
    this.refresh()
  }
  mute() {
    this.hideName()
    this.muted=!this.muted
    this.media.setMuted(this.muted)
    this.socket.mute(this.muted||this.blocked)
    this.resetLevel()
    $('mute').querySelector('span').textContent=this.muted?'开麦':'闭麦'
    $('mute').querySelector('use').setAttribute('href',this.muted?'#i-mic':'#i-off')
    this.refresh()
  }
  resetLevel() {
    this.speech=this.power=this.peak=this.lastFrame=this.voicedAt=0
    this.boundAt=performance.now()
    level(0)
  }
  frame(pcm,rms,peak,capMs,speech) {
    if (call!==this || this.muted || this.blocked) return
    this.lastFrame=performance.now()
    this.peak=Math.max(this.peak,peak)
    this.power=Math.max(this.power,rms)
    if (speech ?? rms>=500/32768) this.voicedAt=this.lastFrame
    this.socket?.upload(pcm,capMs??this.lastFrame,speech)
    // In snapshot mode, only VFS can distinguish an interruption from a backchannel.
    if (!nativeAudio && !this.socket?.snapshots && $('auto').checked && this.playing) {
      this.speech=rms>0.024?this.speech+1:Math.max(0,this.speech-2)
      if (this.speech>=10) this.interrupt('level')
    } else this.speech=0
  }
  refresh() {
    if (call!==this) return
    const now=performance.now()
    if (this.began) {
      const sec=Math.floor((now-this.began)/1000)
      show('time',[Math.floor(sec/60),sec%60].map(n=>String(n).padStart(2,'0')).join(':'))
    }
    const silent=!this.lastFrame || now-this.lastFrame>450
    const heard=this.voicedAt && now-this.voicedAt<750
    const signal=this.muted?'muted':this.blocked?'blocked':silent?'waiting':heard?'voice':this.peak?'weak':'zero'
    $('signal').dataset.state=signal
    level(this.muted || this.blocked || silent?0:this.power)
    this.peak=this.power=0
    if (!this.socket?.ready) return
    if (this.muted) status('muted','已闭麦')
    else if (this.blocked) status('connected','系统已暂停麦克风')
    else if (this.playing) status('playing','正在播放')
    else if (this.socket.reply) status('thinking','正在处理')
    else if (this.listening) status('listening',this.listenStatus)
    else if (heard) status('connected','已检测到声音')
    else if (silent) status('connected','等待麦克风输入')
    else if (!this.voicedAt && now-this.boundAt>3200) status('connected','尚未检测到有效声音')
    else status('connected','通话已连接')
  }

  hideName() {
    clearTimeout(this.nameTimer)
    $('nameOffer').hidden=true
    $('confirmName').onclick=$('declineName').onclick=null
  }

  event(m,partial) {
    if (call!==this) return
    if (m.type.startsWith('task.')) return tasks?.event(this.socket,m)
    if (m.type.startsWith('tool.')) {
      trace(m.type,{name:m.name,ok:m.ok,ms:m.duration_ms,code:m.code,background:m.background})
      tasks?.tool(m)
      return
    }
    switch (m.type) {
      case 'conversation.started':
        tasks?.begin()
        this.media.resetCapture()
        this.resetLevel()
        if (this.profileOptions?.unavailable || (this.profileOptions?.match && !m.match_profiles))
          notice('VFS 声纹匹配不可用')
        if (this.profileOptions?.requestedHistory && !m.discussion_history_v1) notice('讨论记录未启用')
        $('withdraw').hidden=!this.socket.timeline || !(this.profileOptions?.segments || this.profileOptions?.context)
        $('withdraw').disabled=false
        this.discussionControls(m)
        this.began=performance.now()
        $('mute').disabled=false
        $('voice').disabled=false
        $('auto').parentElement.hidden=this.socket.snapshots
        this.refresh()
        break
      case 'profile_name.offer': {
        if (!this.profileOptions?.onlineName || !this.socket.matchedProfiles || this.socket.muted ||
            m.turn_id!==this.socket.nameTarget?.turn || m.input_epoch!==this.socket.epoch ||
            m.speaker_scope!==this.socket.scope) break
        this.hideName()
        const confirm=accept=>{
          this.hideName()
          if (call===this && m.turn_id===this.socket.nameTarget?.turn)
            this.socket.send('profile_name.confirm',{turn_id:m.turn_id,accept})
        }
        $('confirmName').onclick=()=>confirm(true)
        $('declineName').onclick=()=>confirm(false)
        $('nameOffer').hidden=false
        this.nameTimer=setTimeout(()=>confirm(false),14000)
        break
      }
      case 'conversation.response_policy':
        this.hideName()
        if (m.withdrawn || this.listening && (m.policy!=='listen_only' || !m.in_call_context_v1)) captions.reset()
        this.listening=m.policy==='listen_only'
        captions.discussion=this.listening && m.in_call_context_v1===true
        this.listenStatus=m.in_call_context_v1?'旁听中':'仅旁听中'
        if (m.room_groups_active && this.socket.handlers.speakers.tags) this.listenStatus='旁听中 · 临时分组'
        if (m.history_active) this.listenStatus='旁听中 · 记录中'
        if (m.strict) this.listenStatus='静默中'
        $('withdraw').hidden=!this.socket.timeline || !(this.profileOptions?.segments || m.in_call_context_v1)
        if (m.withdrawn) {
          $('withdraw').hidden=true
          this.profileOptions.segments=false
          notice('已撤回')
        }
        this.discussionControls(m)
        this.refresh()
        break
      case 'discussion.history_error':
        notice('本场记录未保存')
        break
      case 'response.created':
        this.hideName()
        trace('created',{epoch:m.epoch,endGap:this.voicedAt?Math.round(performance.now()-this.voicedAt):null})
        captions.start(m)
        notice()
        this.hadAudio=false
        $('interrupt').disabled=false
        if (m.purpose==='local_name') this.answerName(m)
        break
      case 'conversation.item.input_audio_transcription.delta':
      case 'conversation.item.input_audio_transcription.completed': {
        this.hideName()
        const who=m.speaker || (m.type.endsWith('.completed')?'unknown':null)
        const name=partial && this.labels.get(partial)
        const member=this.socket.matchedProfiles && m.type.endsWith('.completed') && m.speaker_name
        const label=member?(who==='unknown'?'部分 · '+member:member):name?'部分 · '+name:who==='mixed'?'多人':who==='unknown'?'未归属':
          /^[A-Z]$/.test(who)?(this.labels.get(who)||'发言人 '+who):'…'
        const update=captions.input(m,this.socket.handlers.speakers?.tags?label:this.profileOptions?.locked?'声纹已锁定':nativeAudio?'未分组':undefined,
          this.socket.matchedProfiles===true)
        if (update) this.media.observe?.('caption',update)
        break
      }
      case 'response.output_audio_transcript.delta':
      case 'response.output_audio_transcript.done':
        captions.transcript(m)
        break
      case 'response.board.display':
        if (renderBoard($('board'),m.markdown)) {
          $('panel').hidden=false
          $('board').scrollTop=0
        }
        break
      case 'metrics.turn':
        trace('metrics',{epoch:m.epoch,asr:m.asr_ms,llm:m.llm_ms,first:m.first_text_ms,tts:m.tts_ms,samples:m.samples})
        break
      case 'response.done':
        if (m.status!=='completed') this.stopReply('flush')
        else if (this.media.finish) this.media.finish()
        else if (this.hadAudio && !this.playing && this.media.progress().buffered_ms===0) this.stopReply('done')
        break
      case 'error':
        if (!this.socket.snapshots || m.response_id) this.stopReply('flush')
        trace('turn_error',{asr:m.stage==='asr'})
        notice(m.stage==='asr'?'未能识别，请重说':'本轮失败，请重试')
        break
      case 'conversation.ended': this.end(); break
    }
  }

  async answerName(m) {
    const reply=this.socket.reply
    const result=await this.media.send('localName',{speaker:m.speaker,voice:this.socket.voice,
      locked:this.profileOptions.locked}).catch(()=>null)
    if (call!==this || reply!==this.socket.reply) return
    if (this.muted || this.listening || m.input_epoch!==this.socket.epoch) return this.interrupt('stale')
    if (!result?.pcm) {
      this.interrupt('voice')
      notice('本机语音不可用')
      return
    }
    captions.transcript({type:'response.output_audio_transcript.done',transcript:result.text})
    this.media.localPCM=Uint8Array.from(atob(result.pcm),c=>c.charCodeAt(0))
    reply.localSamples=this.media.localPCM.length/2
    reply.done=this.hadAudio=true
    this.media.feedLocal()
  }

  playingNow(yes) {
    if (call!==this || this.clearing) return
    this.playing=yes
    this.speech=0
    if (yes) {
      this.socket.started()
      trace('playing',{epoch:this.socket.reply?.epoch})
      captions.advance(this.media.progress().position_ms)
    } else if (this.socket.reply?.done) this.stopReply('done')
  }
  interrupt(source='button') {
    if (!this.socket?.reply) return
    trace('interrupt',{source})
    this.stopReply('interrupt')
    this.refresh()
  }
  stopReply(reason) {
    if (!this.socket.reply) return
    this.clearing=true
    this.playing=false
    this.speech=0
    const before=this.media.progress()
    trace('stop',{reason,epoch:this.socket.reply.epoch,queued:this.media.queue.length,...before})
    if (reason==='done') captions.advance(before.position_ms)
    captions.stop(reason)
    const final=this.media.flush()
    this.socket.playback(final,reason)
    this.clearing=false
    $('interrupt').disabled=true
  }

  discussionControls(m) {
    if (!this.socket.control) return
    clearTimeout(this.policyTimer)
    this.withdrawn ||= m.withdrawn===true || m.context_withdrawn===true
    const start=$('listen'), end=$('resumeTalk')
    start.textContent=this.socket.roomGroups?'旁听并分组':'开始旁听'
    start.hidden=this.withdrawn || m.strict || this.listening && (m.room_groups_active || !this.socket.roomGroups && m.in_call_context_v1)
    end.hidden=!this.listening
    start.disabled=end.disabled=false
    $('discussionRow').hidden=start.hidden && end.hidden
  }

  changeDiscussion(action) {
    if (!this.socket?.control || !this.socket.ready) return
    $('listen').disabled=$('resumeTalk').disabled=true
    this.socket.send('discussion.set',{action,...(action==='start'?{consent:true}:{})})
    this.policyTimer=setTimeout(()=>{
      $('listen').disabled=$('resumeTalk').disabled=false
      notice('旁听状态未确认')
    },3000)
  }

  end(code='ended',title='通话已结束',detail='',manual=false) {
    if (call!==this) return
    this.hideName()
    call=null
    const normal=code==='ended' && title==='通话已结束'
    trace('end',{code,trackEnded:code==='ended'&&!normal,queue:this.media.queue.length,
      lag:this.media.lastLag,overrun:detail==='回复音频积压超过上限',upBytes:this.socket?.ws.bufferedAmount,
      context:this.media.ctx?.state,buffered:this.media.progress().buffered_ms})
    clearInterval(this.timer)
    clearInterval(this.progress)
    clearTimeout(this.policyTimer)
    $('discussionRow').hidden=true
    if (this.socket?.reply) this.stopReply('hangup')
    lastEnd=this.socket?.cid
    this.socket?.close(manual,reason=>queueMicrotask(()=>{
      if (call || lastEnd!==this.socket.cid) return
      notice(reason==='task_storage_unavailable'?'有笔记保存失败':'挂断回执未收到')
    }))
    tasks?.end()
    this.media.close().catch(()=>{})
    this.resetLevel()
    $('incall').hidden=true
    $('auto').parentElement.hidden=!!nativeAudio
    $('start').hidden=false
    $('device').disabled=!!nativeAudio
    $('voice').disabled=false
    $('device').hidden=!!nativeAudio
    $('deviceName').hidden=!nativeAudio
    $('permission').hidden=true
    this.labels.clear()
    people?.end(this.profileOptions)
    // Local names and discussion text expire as soon as the Mac call ends.
    captions.end(normal && !people)
    if (!normal) clearBoard()
    notice()
    $('signal').dataset.state=code==='ended'?'ended':'idle'
    status(code,detail||title)
    devices()
  }
}

$('start').onclick=()=>{ if (!call) { call=new Call(); call.start() } }
$('mute').onclick=()=>call?.mute()
$('listen').onclick=()=>call?.changeDiscussion('start')
$('resumeTalk').onclick=()=>call?.changeDiscussion('end')
$('interrupt').onclick=()=>call?.interrupt()
$('hangup').onclick=()=>call?.end('ended','通话已结束','',true)
$('withdraw').onclick=()=>{
  const socket=call?.socket
  if (!socket?.ready || !socket.timeline) return
  call.hideName()
  $('withdraw').disabled=true
  socket.withdrawDiscussion()
  setTimeout(()=>{
    if (socket!==call?.socket || $('withdraw').hidden || !$('withdraw').disabled) return
    $('withdraw').disabled=false
    notice('未收到撤回确认，请重试')
  },3000)
}
$('erase').onclick=clearBoard
window.addEventListener('pagehide',()=>call?.end())
window.addEventListener('keydown',e=>{
  if (!call || e.repeat || document.querySelector('dialog[open]')) return
  if (e.key==='Escape') $('hangup').click()
  else if (e.code==='Space' && !e.target.matches('select,input,button')) { e.preventDefault(); call.interrupt() }
})
navigator.mediaDevices?.addEventListener?.('devicechange',devices)
devices()
