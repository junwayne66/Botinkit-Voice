// One continuous 24 kHz graph. Only acknowledge a complete block on render.
class Speaker extends AudioWorkletProcessor {
  constructor() {
    super();
    this.reset();
    this.port.onmessage = ({data}) => {
      if (!data) this.reset();
      else this.queue.push(new Int16Array(data));
    };
  }
  reset() {
    this.queue = [];
    this.offset = 2;
    this.playing = false;
    this.wait = 0;
  }
  process(_, outputs) {
    const buf = outputs[0][0];
    if (!this.playing && this.queue.length) {
      this.wait += buf.length;
      this.playing = this.queue.length >= 4 || this.wait >= 1920;
    }
    if (!this.playing) return true;
    for (let i = 0; i < buf.length; i++) {
      const head = this.queue[0];
      if (!head) {
        this.playing = false;
        this.wait = 0;
        break;
      }
      buf[i] = head[this.offset++] / 32768;
      if (this.offset === head.length) {
        this.port.postMessage('drain ' + new DataView(head.buffer).getUint32(0, true));
        this.queue.shift();
        this.offset = 2;
      }
    }
    return true;
  }
}
registerProcessor('sim-speaker', Speaker);
