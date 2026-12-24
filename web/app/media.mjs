const RATE = 24000;
const abort = () => new DOMException('通话已结束', 'AbortError');

export class CallMedia {
  constructor({onFrame, onTrack, onError, onPlay}) {
    this.onFrame = onFrame;
    this.onTrack = onTrack;
    this.onError = onError;
    this.onPlay = onPlay;
    this.generation = 0;
    this.muted = this.playing = false;
    this.queue = [];
    this.completed = this.total = 0;
  }

  async start(deviceId = '') {
    if (this.ctx) throw new Error('通话音频已启动');
    if (!navigator.mediaDevices?.getUserMedia || !globalThis.AudioContext || !globalThis.AudioWorkletNode)
      throw new Error('请使用支持麦克风和 AudioWorklet 的浏览器，并通过 HTTPS 或 localhost 访问');
    const ctx = this.ctx = new AudioContext({latencyHint: 'interactive'});
    try {
      if (!ctx.audioWorklet) throw new Error('当前浏览器无法启动音频处理');
      const audio = {channelCount: 1, echoCancellation: true, noiseSuppression: true, autoGainControl: true};
      if (deviceId) audio.deviceId = {exact: deviceId};
      // Resume and request permission within the original user gesture. A
      // permission prompt can outlive both the call and a failed module load.
      await Promise.all([
        ctx.resume(),
        ctx.audioWorklet.addModule(new URL('./audio-worklet.js', import.meta.url)),
        navigator.mediaDevices.getUserMedia({audio, video: false}).then(stream => {
          if (this.ctx !== ctx) {
            for (const track of stream.getTracks()) track.stop();
            throw abort();
          }
          this.stream = stream;
        })
      ]);
      if (this.ctx !== ctx) throw abort();
      const track = this.track = this.stream.getAudioTracks()[0];
      if (!track || track.readyState === 'ended') throw new Error('麦克风已断开');
      track.enabled = !this.muted;
      track.onmute = track.onunmute = () => {
        this.resetCapture();
        this.onTrack(track.muted ? 'muted' : 'live');
      };
      track.onended = () => this.onTrack('ended');
      const node = this.node = new AudioWorkletNode(ctx, 'call-capture', {
        channelCount: 1, channelCountMode: 'explicit', outputChannelCount: [1],
        processorOptions: {generation: this.generation, muted: this.muted || track.muted}
      });
      const interrupted = () => this.onError(new DOMException('音频已中断','AudioInterrupted'));
      ctx.onstatechange = () => {
        if (this.ctx === ctx && ctx.state !== 'running') interrupted();
      };
      const origin = performance.now() - ctx.currentTime * 1000;
      node.port.onmessage = ({data}) => {
        if (this.node !== node || this.muted || track.muted || data.generation !== this.generation) return;
        this.lastLag = Math.round(ctx.currentTime * 1000 - data.timeMs);
        if (ctx.currentTime * 1000 - data.timeMs > 125) return interrupted();
        this.onFrame(data.pcm, data.rms, data.peak, origin + data.timeMs);
      };
      node.onprocessorerror = () => this.onError(new Error('麦克风音频处理异常'));
      this.input = ctx.createMediaStreamSource(this.stream);
      this.input.connect(node);
      // The processor leaves its output silent. Keep the graph pulled even
      // on browsers that suspend nodes without a path to the destination.
      node.connect(ctx.destination);
      this.onTrack(track.muted ? 'muted' : 'live');
      if (this.ctx !== ctx) throw abort();
      return {device: track.label, rate: ctx.sampleRate, aec: track.getSettings().echoCancellation ?? null};
    } catch (error) {
      if (this.ctx !== ctx) throw abort();
      await this.close();
      throw error;
    }
  }

  setMuted(muted) {
    if (this.muted === muted) return;
    this.muted = muted;
    if (this.track) this.track.enabled = !muted;
    this.resetCapture();
  }

  resetCapture() {
    // Discard partial packets and in-flight messages on either side of a
    // system interruption or a user mute, even when rapidly toggled.
    this.generation++;
    this.node?.port.postMessage({generation: this.generation, muted: this.muted || this.track.muted});
  }

  play(pcm) {
    const ctx = this.ctx;
    if (!ctx) throw abort();
    const count = pcm.byteLength / 2;
    if (!count || !Number.isInteger(count)) throw new Error('回复音频格式错误');
    const now = ctx.currentTime;
    const pending = this.total - this.playedSamples(now);
    if (pending + count > RATE || this.queue.length >= 50) throw new Error('回复音频积压超过上限');
    const buffer = ctx.createBuffer(1, count, RATE);
    const samples = buffer.getChannelData(0);
    const data = new DataView(pcm);
    for (let i = 0; i < count; i++) samples[i] = data.getInt16(i * 2, true) / 32768;
    const source = ctx.createBufferSource();
    source.buffer = buffer;
    source.connect(ctx.destination);
    const previous = this.queue.at(-1);
    const start = previous?.end > now ? previous.end : now + 0.06;
    const end = start + count / RATE;
    source.onended = () => this.advance();
    source.start(start);
    this.queue.push({source, start, end, count});
    this.total += count;
    if (!previous) this.advance();
  }

  // Only scheduled audio time counts. Initial buffering and underruns
  // contribute no samples, and enqueueing a short tail does not complete it.
  playedSamples(now) {
    let played = this.completed;
    for (const part of this.queue) {
      if (now < part.start) break;
      played += Math.min(part.count, Math.floor((now - part.start) * RATE + 1e-6));
    }
    return played;
  }

  progress() {
    const samples = this.playedSamples(this.ctx?.currentTime ?? 0);
    const ms = Math.floor(samples / 24);
    return {played_ms: ms, position_ms: ms, buffered_ms: Math.ceil((this.total - samples) / 24)};
  }

  advance() {
    clearTimeout(this.timer);
    if (!this.queue.length) return;
    const now = this.ctx.currentTime;
    if (!this.playing && now >= this.queue[0].start) {
      this.playing = true;
      this.onPlay(true);
    }
    while (this.queue.length && this.queue[0].end <= now + 1e-10) {
      const {source, count} = this.queue.shift();
      this.completed += count;
      source.onended = null;
      source.disconnect();
    }
    if (this.queue.length) {
      const first = this.queue[0];
      const next = this.playing ? first.end : first.start;
      this.timer = setTimeout(() => this.advance(), Math.max(3, (next - now) * 1000));
    } else if (this.playing) {
      this.playing = false;
      this.onPlay(false);
    }
  }

  flush() {
    const result = this.progress();
    clearTimeout(this.timer);
    for (const {source} of this.queue) {
      source.onended = null;
      source.stop();
      source.disconnect();
    }
    this.queue.length = this.total = this.completed = 0;
    if (this.playing) {
      this.playing = false;
      this.onPlay(false);
    }
    return {...result, buffered_ms: 0};
  }

  async close() {
    const ctx = this.ctx;
    this.flush();
    this.ctx = null;
    if (this.track) this.track.onmute = this.track.onunmute = this.track.onended = null;
    for (const track of this.stream?.getTracks() ?? []) track.stop();
    this.input?.disconnect();
    if (this.node) {
      this.node.onprocessorerror = this.node.port.onmessage = null;
      this.node.port.close();
      this.node.disconnect();
    }
    this.node = this.input = this.track = this.stream = null;
    this.muted = false;
    if (ctx) ctx.onstatechange = null;
    if (ctx && ctx.state !== 'closed') await ctx.close();
  }
}
