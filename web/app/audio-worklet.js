// Same causal Blackman-windowed sinc as the LAN PCM baseline. The integer
// phase clock and FIR history span render quanta, including at 44.1 kHz.
const HALF = 64, TAPS = 2 * HALF, RATE = 16000;

function kernel(fraction) {
  const cutoff = 0.9 * Math.min(1, RATE / sampleRate);
  const taps = new Float64Array(TAPS);
  let sum = 0;
  for (let i = 0; i < TAPS; i++) {
    const x = Math.PI * (i - HALF + 1 - fraction);
    const w = 0.42 + 0.5 * Math.cos(x / HALF) + 0.08 * Math.cos(2 * x / HALF);
    taps[i] = w * (x === 0 ? 1 : Math.sin(x * cutoff) / (x * cutoff));
    sum += taps[i];
  }
  for (let i = 0; i < TAPS; i++) taps[i] /= sum;
  return taps;
}

class CallCapture extends AudioWorkletProcessor {
  constructor({processorOptions}) {
    super();
    let a = sampleRate, b = RATE;
    while (b) [a, b] = [b, a % b];
    this.step = sampleRate / a;
    this.phases = RATE / a;
    this.filters = Array.from({length: this.phases}, (_, i) => kernel(i / this.phases));
    this.history = new Float32Array(2 * TAPS);
    this.reset(processorOptions);
    this.port.onmessage = ({data}) => this.reset(data);
  }

  reset({generation, muted}) {
    this.generation = generation;
    this.muted = muted;
    this.history.fill(0);
    this.origin = undefined;
    this.cursor = this.phase = this.frames = 0;
    this.nextPacket();
  }

  nextPacket() {
    this.pcm = new DataView(new ArrayBuffer(640));
    this.used = this.energy = this.peak = 0;
  }

  append(value) {
    const x = Math.max(-1, Math.min(1, value));
    this.energy += x * x;
    this.peak = Math.max(this.peak, Math.abs(x));
    this.pcm.setInt16(this.used * 2, Math.min(32767, Math.round(x * 32768)), true);
    if (++this.used !== 320) return;
    const pcm = this.pcm.buffer;
    this.port.postMessage({
      pcm, generation: this.generation, rms: Math.sqrt(this.energy / 320),
      peak: this.peak, timeMs: this.origin + this.frames++ * 20
    }, [pcm]);
    this.nextPacket();
  }

  process(inputs) {
    const channel = inputs[0]?.[0];
    if (this.muted || !channel) return true;
    const delay = sampleRate === RATE ? 0 : HALF;
    this.origin ??= (currentFrame - delay) * 1000 / sampleRate;
    for (let i = 0; i < channel.length; i++) {
      if (sampleRate === RATE) {
        this.append(channel[i]);
        continue;
      }
      // Mirror the ring so the filter window is always contiguous.
      this.history[this.cursor] = this.history[this.cursor + TAPS] = channel[i];
      this.cursor = (this.cursor + 1) % TAPS;
      while (this.phase < this.phases) {
        const filter = this.filters[this.phase];
        let value = 0;
        for (let j = 0; j < TAPS; j++) value += this.history[this.cursor + j] * filter[j];
        this.append(value);
        this.phase += this.step;
      }
      this.phase -= this.phases;
    }
    return true;
  }
}

registerProcessor('call-capture', CallCapture);
