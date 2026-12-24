const get = s => document.querySelector(s);
const screen = get('canvas'), ctx = screen.getContext('2d');
const frame = ctx.createImageData(240, 240);
const next = get('#next'), resume = get('#resume');
const ws = new WebSocket('ws://' + location.host + '/panel');
ws.binaryType = 'arraybuffer';
let ready = false, muted = false, sending = false, ended = false, active = false;
let samples = [], index = 0, live = false, audio, speaker, setup;
const auto = get('#auto'), silent = get('#silent');
let timer, lastAction;
const hints = [
  '说到一半停下来，观察草稿。约 5 秒后，助手应只追问一次。',
  '续说会接回原句。观察“北经”被校正为“北京”。',
  '在助手回答时送入附和。原回答应继续，音量不变。',
  '在回答结束前送入实质问题。旧回答应停止，随后回答新问题。',
  '切到只听模式。待事件出现“只听”后，可以模拟断线。',
  '续接后送入陈述，应有字幕，助手保持安静。'
];
function note(value) {
  const item = document.createElement('li'), t = document.createElement('time');
  t.textContent = new Date().toTimeString().slice(0,8);
  const text = document.createElement('span');
  text.textContent = value;
  item.append(t,text);
  const log = get('ol');
  log.prepend(item);
  if (log.children.length > 4) log.lastChild.remove();
}
// The control panel supplies samples. Only VFS events advance the demonstration.
function schedule() {
  clearTimeout(timer);
  if (!auto.checked || !active || sending || muted || live || ended) return;
  if (index === 5 && lastAction === 'listen') {
    timer = setTimeout(() => resume.click(), 850);
  } else if ((index === 0 || index === 3 || index === 1 && lastAction === 'follow' ||
             index === 2 && lastAction === 'answer' || index === 4 && lastAction === 'done' ||
             index === 5 && lastAction === 'restored')) {
    timer = setTimeout(() => next.click(), index === 1 ? 1500 : 700);
  }
}
auto.onchange = schedule;
function update() {
  const done = index === samples.length;
  const shown = sending ? index - 1 : index;
  next.disabled = !active || !ready || muted || sending || done || ended;
  resume.disabled = !active || sending || ended;
  get('#count').textContent = shown >= samples.length ? '已送入全部样本' : '合成输入　' + (shown+1) + ' / ' + samples.length;
  get('#phrase').textContent = shown >= samples.length ? '可以挂断并重新接听' : samples[shown];
  get('#hint').textContent = muted ? '请先在方屏上开麦。' : shown >= samples.length ? '观察结果后，点击红色电话挂断。' :
    live ? '仅将预先核验的合成样本送入授权级联。' : hints[shown];
  next.textContent = sending ? '传输中…' : auto.checked && active && !done ? '提前送入' : '送入语音';
  schedule();
  if (!ended) get('#status').textContent = active ? (muted ? '已闭麦' : '通话中') : '待机';
}
function error(text) {
  ended = true;
  get('#status').className = 'error';
  get('#status').textContent = text;
  note(text);
  update();
  ws.close();
}
async function enableSound() {
  silent.disabled = true;
  const options = {sampleRate:24000,latencyHint:'interactive'};
  if (silent.checked) {
    options.sinkId = {type:'none'};
    get('#output').textContent = '仅验证数字渲染，不向扬声器输出';
  }
  audio = new AudioContext(options);
  await Promise.all([audio.resume(), audio.audioWorklet.addModule('/speaker.js')]);
  speaker = new AudioWorkletNode(audio,'sim-speaker',{numberOfInputs:0,outputChannelCount:[1]});
  speaker.port.onmessage = ({data}) => { if (ws.readyState === 1) ws.send(data); };
  speaker.onprocessorerror = () => error("音频渲染异常");
  speaker.connect(audio.destination);
  const start = audio.currentTime;
  await new Promise(resolve => setTimeout(resolve,160));
  if (audio.currentTime === start) await new Promise(resolve => setTimeout(resolve,500));
  if (audio.currentTime === start) {
    error('输出设备不可用，刷新后选无声验收');
    throw Error('audio clock stalled');
  }
}
function draw(raw) {
  const src = new Uint16Array(raw);
  for (let i=0; i<src.length; i++) {
    const p = src[i], j = i*4;
    frame.data[j] = (p>>11)*255/31;
    frame.data[j+1] = ((p>>5)&63)*255/63;
    frame.data[j+2] = (p&31)*255/31;
    frame.data[j+3] = 255;
  }
  ctx.putImageData(frame,0,0);
}
ws.onmessage = ({data}) => {
  if (typeof data !== 'string') {
    if (data.byteLength === 240*240*2) draw(data);
    else speaker.port.postMessage(data,[data]);
    return;
  }
  const e = JSON.parse(data);
  switch (e.kind) {
    case 'busy': return error('另一窗口正在使用，请关闭后刷新');
    case 'failure': return error('会话已中止，请刷新');
    case 'idle':
      index = 0;
      lastAction = '';
      get('#intro').textContent = e.live ? '点绿色电话，手动送入 2 条获准的合成样本。全程不使用麦克风。' : '点绿色电话，体验 6 句合成语音。全程不使用麦克风。';
      if (e.live) { auto.checked = false; auto.disabled = true; }
      active = ready = muted = sending = false;
      samples = e.samples;
      live = e.live;
      speaker?.port.postMessage(null);
      get('#mode').textContent = live ? '合成输入 · 已授权真实级联' : '合成输入 · 本地模型替身 · 真实 C++ 与 Go WSS';
      note('方屏已就绪');
      break;
    case 'session.ready': lastAction = 'restored'; note(e.policy === 'listen_only' ? '续接完成 · 只听' : '续接完成'); active = true; break;
    case 'conversation.started': active = true; note('已接通 · vfs.v1'); break;
    case 'capture': muted = e.muted; ready = e.on; break;
    case 'input': sending = true; index = e.index; note('送入 · ' + samples[index-1]); break;
    case 'available': sending = false; break;
    case 'partial-muted': note('样本被截断，请挂断后重试'); sending = false; index = samples.length; break;
    case 'offline': active = ready = false; note('连接中断 · 正在续接'); break;
    case 'flush': speaker?.port.postMessage(null); return;
    case 'button':
      note(({accept:'正在接听',hangup:'已挂断',mute:'上行暂停',unmute:'上行恢复'})[e.name]); break;
    case 'delta': note(e.text ? '草稿 · ' + e.text : '草稿已撤回'); return;
    case 'completed': note('终稿 · ' + e.text); return;
    case 'response.created':
      lastAction = e.purpose === 'follow_up' ? 'follow' : 'answer';
      note(lastAction === 'follow' ? '追问 · 等待续说' : '助手开始回答');
      break;
    case 'stop':
      if (e.reason === 'done') lastAction = 'done';
      note(e.reason === 'interrupt' ? '接话 · 停止旧播报' : '播放结束');
      break;
    case 'conversation.response_policy':
      if (e.policy === 'listen_only') lastAction = 'listen';
      note(e.policy === 'listen_only' ? '已切换 · 只听' : '正常对话');
      break;
    case 'error': note('会话提示 · ' + e.code); return;
    default: return;
  }
  update();
};
ws.onclose = () => {
  audio?.close();
  if (!ended) error('连接已关闭，请刷新');
};
async function tap(x,y) {
  if (ws.readyState !== 1) return;
  try { await (setup ??= enableSound()); } catch { if (!ended) error('请启用浏览器音频后刷新'); return; }
  ws.send('down '+x+' '+y);
  ws.send('up '+x+' '+y);
}
screen.onclick = e => {
  const r = screen.getBoundingClientRect();
  tap(Math.floor((e.clientX-r.left)*240/r.width), Math.floor((e.clientY-r.top)*240/r.height));
};
document.onkeydown = e => {
  if (e.repeat || e.altKey || e.metaKey || e.ctrlKey || ended) return;
  if (e.key === 'Enter' && !active && e.target.tagName !== 'BUTTON') tap(120,208);
  if (e.key === 'Escape' && active) tap(158,208);
  if (e.code === 'KeyM' && active) tap(82,208);
};
next.onclick = () => { next.disabled = true; clearTimeout(timer); ws.send('next'); };
resume.onclick = () => { active = ready = false; update(); ws.send('resume'); };
