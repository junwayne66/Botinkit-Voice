// Browser-side subset of vfs.v1. The Go agent only supplies the upstream identity.
export function uplink(pcm, epoch, index, capMs, speech=false) {
  const b = new ArrayBuffer(656), h = new DataView(b)
  h.setUint8(0, 17)
  h.setUint8(2, Number(index === 0) | (speech ? 0x40 : 0))
  h.setUint16(4, epoch, true)
  h.setUint16(6, index, true)
  h.setUint32(8, index * 320, true)
  h.setUint32(12, capMs, true)
  new Uint8Array(b, 16).set(new Uint8Array(pcm))
  return b
}

export function downlink(b, current) {
  if (b.byteLength < 18 || b.byteLength > 976 || b.byteLength % 2) throw Error('下行帧长度异常')
  const h = new DataView(b), flags = h.getUint8(2)
  if (!current || current.local || current.epoch !== h.getUint16(4,true) || current.done) return
  if (h.getUint8(0) !== 18 || h.getUint8(1) || h.getUint8(3) || flags & ~3 ||
      (b.byteLength < 976 && !(flags & 2))) throw Error('下行音频格式不符')
  const seq = h.getUint16(6,true)
  if (((seq-current.next)&65535) >= 32768) return
  if (seq !== current.next || current.tail || h.getUint32(8,true) !== current.samples) {
    throw Error('下行音频不连续，请重新呼叫')
  }
  current.next = (seq + 1) & 65535
  current.samples += (b.byteLength - 16)/2
  current.tail = Boolean(flags & 2)
  return b.slice(16)
}

export class Session {
  constructor(handlers) {
    this.handlers = handlers
    this.cid = handlers.speakers?.call || crypto.randomUUID()
    this.serial = this.received = this.index = this.epoch = this.lastReply = 0
    this.ready = this.muted = this.closed = false
    const url = new URL('/vfs', location.href)
    url.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:'
    const ws = this.ws = new WebSocket(url, 'vfs.v1')
    ws.binaryType = 'arraybuffer'
    this.connectTimeout = setTimeout(() => handlers.fail('语音服务连接超时'), 16000)
    ws.onclose = e => {
      if (this.closed) return
      const audioLink=this.handlers.selectVoice && (e.code===1013 || e.reason==='audio service unavailable')
      handlers.fail(audioLink?'语音识别连接不可用':'与语音服务的连接已断开')
    }
    ws.onmessage = e => {
      if (this.closed) return
      try {
        if (typeof e.data === 'string') this.receive(JSON.parse(e.data))
        else {
          const pcm = downlink(e.data, this.reply)
          if (pcm) handlers.audio(pcm)
        }
      } catch (err) { handlers.fail(err.message || '音频处理失败') }
    }
  }

  send(type, fields = {}) {
    if (this.endSent || this.ws.readyState !== WebSocket.OPEN) return
    this.ws.send(JSON.stringify({type,session_id:this.sid,conversation_id:this.cid,
      event_id:'c-'+(++this.serial),ts_ms:Math.floor(performance.now()),...fields}))
  }

  receive(m) {
    if (!this.sid) {
      const cap = m.capabilities
      const input = cap?.input_audio, output = cap?.output_audio
      if (this.ws.protocol !== 'vfs.v1' || m.type !== 'session.created' || !m.session_id ||
          !input?.sample_rates.includes(16000) || output?.sample_rate !== 24000 ||
          ![input,output].every(a=>a.codecs.includes('pcm16') && a.chunk_period_ms===20) ||
          !cap.interaction_modes.includes('call')) throw Error('当前服务不支持语音通话')
      this.sid = m.session_id
      this.board=cap.supports?.board_markdown===true
      this.offeredSnapshots=['streaming','rolling'].includes(input.transcription) && cap.supports?.input_snapshots_v1===true
      const desktop=Boolean(this.handlers.selectVoice)
      if (desktop) {
        if (!this.offeredSnapshots || input.transcription!=='streaming' || cap.supports?.input_vad_v1!==true ||
            !Array.isArray(output.voices)) throw Error('当前服务不支持 Mac 语音')
        this.voices=output.voices
        this.voice=this.handlers.selectVoice(this.voices)
      }
      // Negotiate the semantic floor even when there is no local profiling.
      // The independent speaker_tags flag gates sample requests on the VFS.
      this.segments=desktop && !!this.handlers.speakers && cap.supports?.speaker_segments_v1===true
      this.timeline=this.segments && this.handlers.speakers.timeline===true && cap.supports.speaker_timeline_v1===true
      this.scope=0
      this.baseTags=this.handlers.speakers?.tags===true
      this.control=this.timeline && cap.supports.spoken_listen_v1===true && cap.supports.discussion_control_v1===true &&
        this.handlers.speakers.spokenListen===true && this.handlers.speakers.control===true
      this.roomGroups=this.control && this.handlers.speakers.roomGroups===true
      const useRegistry=this.handlers.speakers?.voiceprints===true
      this.vfsProfiles=useRegistry && this.segments && cap.supports.voiceprints_v1===true
      this.offerLocalName=!useRegistry && this.segments && cap.supports.local_name_v1===true
      if (this.handlers.speakers && !this.segments) throw Error('发言人协议不可用')
      this.send('conversation.start', {trigger:'call',...(this.board?{board_format:'markdown'}:{}),
        ...(desktop && cap.supports?.workspace_v1===true ? {workspace_v1:true} : {}),
        ...(desktop?{voice:this.voice,input_vad_v1:true}:{}),
        ...(this.segments && cap.supports.greeting_v1===true && !m.resumed && !this.muted?{greeting_v1:true}:{}),
        ...(this.segments?{speaker_segments_v1:true,speaker_tags:this.handlers.speakers.tags}:{}),
        ...(this.timeline?{speaker_timeline_v1:true}:{}),
        ...(this.timeline && cap.supports.spoken_listen_v1 && this.handlers.speakers.spokenListen
          ?{spoken_listen_v1:true}:{}),
        ...(this.control?{discussion_control_v1:true,room_groups_v1:this.roomGroups}:{}),
        ...(this.timeline && cap.supports.discussion_history_v1 && this.handlers.speakers.history
          ?{discussion_history_v1:true}:{}),
        ...(this.vfsProfiles?{voiceprints_v1:true,match_profiles:this.handlers.speakers.match===true}:{}),
        ...(this.offerLocalName?{local_name_v1:true}:{}),
        ...(this.segments && cap.supports.in_call_context_v1===true && this.handlers.speakers.context
          ?{in_call_context_v1:true}:{}),
        ...(this.offeredSnapshots?{input_snapshots_v1:true}:{})})
      return
    }
    if (m.session_id !== this.sid || (m.conversation_id && m.conversation_id !== this.cid)) return
    if (m.server_event_seq) {
      if (m.server_event_seq > this.received+1) throw Error('控制序号中断，请重新呼叫')
      const duplicate = m.server_event_seq <= this.received
      if (!duplicate) this.received++
      this.send('control.ack', {last_server_event_seq:this.received})
      if (duplicate) return
    }
    switch (m.type) {
      case 'conversation.started':
        this.snapshots=this.offeredSnapshots && m.input_snapshots_v1===true
        this.timeline=this.timeline && m.speaker_timeline_v1===true
        this.control=this.control && this.timeline && m.discussion_control_v1===true
        this.roomGroups=this.roomGroups && this.control && m.room_groups_v1===true
        this.localName=this.offerLocalName && m.local_name_v1===true
        this.vfsProfiles=this.vfsProfiles && m.voiceprints_v1===true
        this.matchedProfiles=this.vfsProfiles && this.handlers.speakers.match===true && m.match_profiles===true
        if (this.voices) {
          if (!this.snapshots || m.input_vad_v1!==true || this.voice!==m.voice) throw Error('语音协商失败')
          if (this.segments && m.speaker_segments_v1!==true) throw Error('发言人协商失败')
          this.deviceVAD=true
        }
        clearTimeout(this.connectTimeout)
        this.ready = true
        this.lastBeat = performance.now()
        this.timer = setInterval(() => {
          if (performance.now()-this.lastBeat > 14000) return this.handlers.fail('通话连接超时')
          this.send('session.heartbeat',{t:this.beat=Math.floor(performance.now())})
        },5000)
        if (this.muted) this.send('input_audio_mute.commit')
        else this.beginInput()
        break
      case 'conversation.response_policy':
        if (this.timeline && m.speaker_scope<this.scope) return
        if (this.timeline && Number.isSafeInteger(m.speaker_scope) && m.speaker_scope>this.scope) {
          this.scope=m.speaker_scope
          this.captionParts=this.nameTarget=null
          if (m.withdrawn) this.baseTags=this.matchedProfiles=this.roomGroups=false
          const groups=this.roomGroups===true && m.policy==='listen_only' &&
            m.in_call_context_v1===true && m.room_groups_active===true
          this.handlers.speakers.tags=this.baseTags || groups
          this.handlers.scope?.(this.scope,m.withdrawn===true,groups)
        }
        break
      case 'input_audio.speaker_request':
        if (this.segments && this.handlers.speakers.tags && m.input_epoch===this.epoch && !this.muted &&
            m.first_ts>=0 && m.last_ts<this.index*320) this.returnSpeaker(m)
        return
      case 'session.heartbeat_ack':
        if (m.t===this.beat) this.lastBeat=performance.now()
        return
      case 'barge_in.decision':
      case 'output_audio_buffer.clear': {
        const r=this.reply, barge=m.type==='barge_in.decision'
        if (!r || m.response_id!==r.response_id || m.epoch!==r.epoch ||
            (m.item_id!=null && m.item_id!==r.item_id)) return
        if (barge && (!this.snapshots || m.action!=='stop')) return
        r.serverStop=true
        return this.handlers.clear(barge?'interrupt':'flush')
      }
      case 'response.created':
        if (m.epoch<=this.lastReply) return
        if (m.purpose==='local_name' || m.purpose==='profile_name') {
          const t=this.nameTarget
          if ((m.purpose==='profile_name'?!this.vfsProfiles:!this.localName) || !t || this.muted || m.turn_id!==t.turn || m.revision!==t.revision || m.input_epoch!==this.epoch ||
              (m.speaker!=='unknown' && m.speaker!==t.speaker)) {
            this.send('response.cancel',{response_id:m.response_id,epoch:m.epoch,item_id:m.item_id,reason:'stale'})
            return
          }
          if (this.localName && !t.registered) m={...m,speaker:'unknown'}
        }
        this.nameTarget=null
        if (this.reply) this.handlers.clear()
        this.lastReply=m.epoch
        this.reply={turn_id:m.turn_id,revision:m.revision??0,epoch:m.epoch,response_id:m.response_id,item_id:m.item_id,
          samples:0,next:0,ack:0,done:false,local:m.purpose==='local_name'}
        break
      case 'error':
        if (m.fatal!==false) throw Error('服务端结束了通话，请重新呼叫')
        break
      case 'control.ack': return
    }
    const input=m.type==='conversation.item.input_audio_transcription.delta' ||
      m.type==='conversation.item.input_audio_transcription.completed'
    if (input) {
      if (m.input_epoch!=null && m.input_epoch!==this.epoch) return
      if (this.timeline && m.speaker_scope!=null && m.speaker_scope!==this.scope) return
      if (!m.turn_id || (m.epoch!=null && (m.epoch<this.lastReply || (m.epoch===this.lastReply && !this.reply)))) return
      if (!m.response_id) {
        if (this.localName || this.vfsProfiles) {
          this.nameTarget=null
          if (m.type.endsWith('.completed') && m.input_epoch===this.epoch) {
            // Temporary labels and partially matched turns never qualify for spoken names.
            const parts=this.captionParts
            const registered=parts?.turn===m.turn_id && parts.epoch===this.epoch && parts.tags.length>0 &&
              /^[A-Z]$/.test(m.speaker) && parts.tags.every(tag=>tag===m.speaker)
            this.nameTarget={turn:m.turn_id,revision:m.revision,speaker:m.speaker,registered}
          }
        }
        return this.handlers.event(m,this.partialSpeaker(m))
      }
    }
    if (m.type==='response.board.display' || m.type.startsWith('response.output_audio_transcript.')) {
      if (!this.reply || this.reply.local || this.reply.done || !m.response_id || m.turn_id!==this.reply.turn_id ||
          (m.revision??0)<this.reply.revision) return
      if (m.type==='response.board.display' && (!this.board || m.format!=='markdown' ||
          m.item_id!==this.reply.item_id || !Number.isInteger(m.revision) || this.reply.displayed)) return
    }
    if (m.response_id && (m.response_id !== this.reply?.response_id ||
        m.epoch !== this.reply?.epoch)) return
    if (m.type==='response.board.display') this.reply.displayed=true
    if (m.type === 'response.done' && this.reply) this.reply.done=true
    this.handlers.event(m)
  }

  // Only identify the known part of a split utterance. An anonymous or
  // missing part never inherits its neighbour's name on the wire or in UI.
  partialSpeaker(m) {
    const parts=this.captionParts
    if (!parts || this.muted || m.speaker!=='unknown' || !m.type.endsWith('.completed') ||
        parts.turn!==m.turn_id || parts.epoch!==this.epoch || !parts.tags.includes('unknown')) return
    const known=parts.tags.find(t=>t && t!=='unknown')
    if (known && parts.tags.every(t=>t===known || t==='unknown')) return known
  }

  withdrawDiscussion() {
    // Stop any in-flight probe locally even if the acknowledgement is delayed.
    this.handlers.speakers.tags=this.baseTags=this.matchedProfiles=this.roomGroups=false
    this.send('discussion.withdraw')
  }
  async returnSpeaker({turn_id,piece,input_epoch,first_ts,last_ts,speaker_scope:scope}) {
    if (this.timeline && (this.scope!==scope || !this.handlers.speakers.tags)) return
    let result, speaker='unknown'
    if (this.captionParts?.turn!==turn_id) this.captionParts={turn:turn_id,epoch:input_epoch,tags:[]}
    const parts=this.captionParts
    const expected=parts.tags.push(null)
    try {
      result=await this.handlers.identify({first:first_ts,last:last_ts,piece,...(this.timeline?{scope}:{})})
      if (/^(?:[A-Z]|mixed)$/.test(result?.tag)) speaker=result.tag
      if (piece===expected && (result?.tag==='unknown' || (result?.name && /^[A-Z]$/.test(speaker)))) {
        parts.tags[piece-1]=speaker
      }
    } catch { /* A missing label is never a positive match. */ }
    // Keep each probe within the control frame budget. Never copy a local
    // display name or queue a burst of probes ahead of microphone audio.
    const spans=this.timeline && Array.isArray(result?.spans) ? result.spans : [result]
    for (const [i,span] of spans.entries()) {
      if (i>0) await new Promise(resolve=>setTimeout(resolve,20))
      if (this.closed || this.muted || input_epoch!==this.epoch ||
          (this.timeline && (this.scope!==scope || !this.handlers.speakers.tags))) return
      const tag=/^(?:[A-Z]|mixed)$/.test(span?.tag)?span.tag:'unknown'
      const probe=this.matchedProfiles && span?.feature && tag!=='mixed'
        ?{feature:span.feature,core:span.core,voice_ms:Number(span.ms),focused:span.focused==='1'}:{}
      const range=spans.length>1 ? {span_count:spans.length,span_index:i,start:span.start,end:span.end} : {}
      this.send('input_audio.speaker',{turn_id,piece,input_epoch,first_ts,last_ts,speaker:tag,...probe,...range,
        ...(this.timeline?{speaker_scope:scope}:{})})
    }
  }

  beginInput() {
    this.captionParts=null
    this.nameTarget=null
    this.backedUpAt=null
    this.index=0
    this.send('input_audio.started',{epoch:this.epoch,first_ts:0})
  }
  mute(value) {
    if (value === this.muted) return
    this.muted=value
    if (!this.ready) return
    this.send(value?'input_audio_mute.commit':'input_audio_unmute.commit')
    if (!value) { this.epoch++; this.beginInput() }
  }
  captureGap(reason='capture_overrun') {
    if (!this.ready || this.muted || this.closed || this.backedUpAt!=null) return
    this.send('input_audio.gap',{epoch:this.epoch,first_ts:this.index*320,unknown:true,reason})
    this.epoch++
    this.beginInput()
  }
  setVoice(voice) {
    if (!this.ready || !this.voices?.includes(voice) || voice===this.voice) return
    this.voice=voice
    this.send('output_audio.voice',{voice})
  }
  upload(pcm,capMs,speech) {
    if (!this.ready || this.muted || this.closed || this.ws.readyState !== WebSocket.OPEN) return false
    if (this.backedUpAt!=null) {
      if (this.ws.bufferedAmount<656) {
        // The local speaker ring includes the skipped frames. Restart its
        // sample clock before accepting the first frame of the new epoch.
        this.backedUpAt=null
        this.handlers.resetCapture()
      } else if (performance.now()-this.backedUpAt>=3000) {
        this.handlers.fail('上行持续积压，请重新呼叫')
      }
      return false
    }
    if (this.ws.bufferedAmount >= 656*5) {
      if (this.deviceVAD && this.handlers.resetCapture) {
        const pending=this.ws.bufferedAmount
        this.captureGap('congestion')
        this.backedUpAt=performance.now()
        this.handlers.congestion(pending)
        return false
      }
      this.send('input_audio.gap',{epoch:this.epoch,first_ts:this.index*320,unknown:true,reason:'congestion'})
      this.handlers.fail('上行积压，已停止传输，请重新呼叫')
      return false
    }
    this.ws.send(uplink(pcm, this.epoch, this.index++, capMs, this.deviceVAD && speech))
    return true
  }
  started() {
    const r=this.reply
    if (!this.snapshots || !r || r.started) return
    r.started=true
    this.send('playback.started',{response_id:r.response_id,epoch:r.epoch,item_id:r.item_id,
      ...(r.local?{local_samples:r.localSamples}:{}),
      client_ts_ms:Math.floor(performance.now()),alignment:'estimated',method:this.deviceVAD?'native_render':'web_audio_clock'})
  }
  playback(progress, reason) {
    const r=this.reply
    if (!r) return
    const key={response_id:r.response_id,epoch:r.epoch,item_id:r.item_id}
    const quality=this.snapshots?{alignment:'estimated',method:this.deviceVAD?'native_render':'web_audio_clock'}:{}
    const report=cursor=>this.send(reason?'playback.stopped':'playback.ack',{...key,ack_seq:++r.ack,...cursor,...quality,reason})
    // Retire the epoch immediately. A native stop receipt must wait for
    // the actual ring flush and still name the old reply after a new start.
    if (reason) this.reply=null
    if (reason && progress?.then) {
      this.flushed=progress.then(report).catch(()=>{ if (!this.closed) this.handlers.fail('播放中断') })
    } else report(progress)
    if (reason==='interrupt' && !r.serverStop) this.send('response.cancel',{...key,reason})
  }
  close(manual=false,onUnconfirmed=()=>{}) {
    if (this.closed) return
    this.closed=true
    clearInterval(this.timer)
    clearTimeout(this.connectTimeout)
    const ws=this.ws
    if (!this.ready) return ws.close(1000)
    // The peer may still be writing playback receipts before it can consume
    // our hangup. Closing the socket first can interrupt a confirmed task.
    let deadline,finished=false
    const finish=reason=>{
      if (finished) return
      finished=true
      clearTimeout(deadline)
      if (ws.readyState===WebSocket.OPEN) ws.close(1000)
      if (manual && reason) onUnconfirmed(reason)
    }
    ws.onclose=()=>finish('unconfirmed')
    if (manual) ws.onmessage=({data})=>{
      if (typeof data!=='string') return
      let m
      try { m=JSON.parse(data) } catch { return }
      if (m?.session_id!==this.sid || m.conversation_id!==this.cid) return
      if (m.type==='error' && m.fatal) {
        finish(m.code==='task_storage_unavailable'?m.code:'unconfirmed')
      } else if (this.endSent && m.type==='conversation.ended') {
        finish(m.reason==='hangup'?null:'unconfirmed')
      }
    }
    const end=()=>{
      if (finished || this.endSent) return
      if (ws.readyState!==WebSocket.OPEN) return finish('unconfirmed')
      clearTimeout(deadline)
      this.send('conversation.end',{reason:manual?'hangup':'disconnect'})
      this.endSent=true
      if (!manual) return finish()
      deadline=setTimeout(()=>finish('unconfirmed'),2000)
    }
    if (!this.flushed) return end()
    deadline=setTimeout(end,350)
    this.flushed.then(end)
  }
}
