// Only the signed application's main frame has this handler. The audio clock,
// capture ring, VAD and the cancellable playback ring live in the Mac process.
export const nativeAudio=globalThis.webkit?.messageHandlers?.voiceAudio

export class MacMedia {
  constructor(callbacks,bridge=nativeAudio) {
    Object.assign(this,callbacks)
    this.bridge=bridge
    this.id=crypto.randomUUID()
    this.micGeneration=this.renderGeneration=0
    this.total=this.rendered=0
    this.queue=[]
  }
  send(op,fields={}) {
    return this.bridge.postMessage({op,id:this.id,...fields})
  }
  observe(kind,counts) {
    // Counters only. Diagnostic delivery never gates audio or the UI.
    this.send(kind,counts).catch(()=>{})
  }
  async start() {
    const result=await this.send('open',this.profileOptions)
    if (result==='no-speakers' || result==='profiles-locked') this.profileOptions.segments=false
    if (this.profileOptions) this.profileOptions.locked=result==='profiles-locked' || result==='guests-only'
    if (result && typeof result==='object') Object.assign(this.profileOptions,result)
    if (result==='denied') throw new DOMException('','NotAllowedError')
    if (this.closed) return
    globalThis.__voiceTick=(id,renderGeneration,tick)=>{
      if (id===this.id && !this.closed) this.receive(renderGeneration,tick)
    }
    return {device:'系统默认设备',rate:16000,aec:true}
  }
  failed=()=>{
    if (!this.closed) this.onError(new DOMException('','AudioInterrupted'))
  }
  setMuted(muted) {
    this.muted=muted
    this.nextCaptureMs=undefined
    const generation=++this.micGeneration
    this.send('capture',{generation:muted?0:generation}).catch(this.failed)
  }
  async identify({first,last,piece,scope}) {
    const generation=this.micGeneration
    const result=await this.send('speaker',{first,last,piece,generation,scope:scope??0})
    if (generation!==this.micGeneration || this.muted || this.closed) return
    return result
  }
  resetCapture() { this.setMuted(false) }

  receive(renderGeneration,tick) {
    try {
      if (tick.fault) return this.failed()
      if (tick.generation===this.micGeneration && !this.muted) {
        if (tick.gap) {
          this.onGap()
          this.resetCapture()
        }
        // Send continuous frames after negotiation, including model-negative
        // frames. VFS retains the last 240 ms before each acoustic onset.
        for (const frame of tick.frames??[]) {
          if (tick.generation!==this.micGeneration || this.closed) break
          // WebKit callback time can run backwards relative to older queued
          // samples. Anchor once per continuous capture, then follow the PCM.
          this.nextCaptureMs??=Math.max(0,performance.now()-((tick.pending??0)+tick.frames.length-1)*20)
          const at=this.nextCaptureMs
          this.nextCaptureMs+=20
          const bytes=Uint8Array.from(atob(frame.pcm),c=>c.charCodeAt(0))
          let peak=0,squares=0
          for (const x of new Int16Array(bytes.buffer)) {
            peak=Math.max(peak,Math.abs(x))
            squares+=x*x
          }
          this.onFrame(bytes.buffer,Math.sqrt(squares/320)/32768,peak/32768,at,frame.speech)
        }
      }
      // Clearing old speech cannot cancel a microphone frame in this same tick.
      if (renderGeneration!==this.renderGeneration || !tick.rendered) return
      this.rendered=tick.rendered
      while (this.queue.length && this.queue[0]<=this.rendered) this.queue.shift()
      if (this.localPCM) this.feedLocal()
      if (!this.playing) { this.playing=true; this.onPlay(true) }
      if (this.done && this.rendered===this.total) this.onPlay(false)
      else if (this.rendered-(this.reported||0)>=960) {
        this.reported=this.rendered
        this.onCursor?.()
      }
    } catch { this.failed() }
  }
  play(pcm) {
    this.total+=pcm.byteLength/2
    this.queue.push(this.total)
    this.send('write',{pcm:btoa(String.fromCharCode(...new Uint8Array(pcm)))}).catch(this.failed)
  }
  feedLocal() {
    // Pace local PCM against the native playhead just like streamed network audio.
    while (this.localPCM.length && this.total-this.rendered<4800) {
      this.play(this.localPCM.slice(0,960).buffer)
      this.localPCM=this.localPCM.subarray(960)
    }
    if (!this.localPCM.length) {
      this.localPCM=null
      this.finish()
    }
  }
  finish() {
    this.done=true
    this.send('finish').catch(this.failed)
    if (this.playing && this.rendered===this.total) this.onPlay(false)
  }
  progress() {
    const ms=Math.floor(this.rendered/24)
    return {played_ms:ms,position_ms:ms,rendered_samples:this.rendered,buffered_ms:Math.ceil((this.total-this.rendered)/24)}
  }
  flush() {
    this.renderGeneration++
    this.localPCM=null
    const cursor=this.send('flush')
    this.queue.length=this.total=this.rendered=this.reported=0
    this.done=this.playing=false
    return cursor.then(samples=>{
      const ms=Math.floor(samples/24)
      return {played_ms:ms,position_ms:ms,rendered_samples:samples,buffered_ms:0}
    })
  }
  async close() {
    this.closed=true
    this.localPCM=null
    delete globalThis.__voiceTick
    await this.send('close')
  }
}
