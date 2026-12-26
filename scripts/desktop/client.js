'use strict';

const token = location.hash.slice(1);
history.replaceState(null, '', '/');
const pane = document.getElementById('term');
const notice = document.getElementById('notice');
let timer, paired = false, pending = 0, clickUntil = 0;
function info(text, persistent = false) {
  clearTimeout(timer);
  notice.textContent = text;
  if (!persistent) timer = setTimeout(() => { notice.textContent = ''; }, 5000);
}

// Never dispatch a browser action solely because the peer printed an escape
// sequence. Consume a physical gesture once, including the TUI mouse reply.
pane.addEventListener('pointerdown', e => {
  clickUntil = e.isTrusted && e.button === 0 ? performance.now()+1500 : 0;
}, true);
function openLink(event, link) {
  if (!clickUntil || performance.now() > clickUntil || (event && !event.isTrusted)) return;
  clickUntil = 0;
  if (typeof link !== 'string' || !/^https?:\/\//i.test(link) || /[\s\\\p{Cc}]/u.test(link)) return;
  let url;
  try { url = new URL(link); } catch { return; }
  if (!['http:', 'https:'].includes(url.protocol) || url.username || url.password) return;
  window.open(url.href, '_blank', 'noopener,noreferrer');
}

const term = new Terminal({
  fontFamily:'Consolas, "BIZ UDGothic", monospace', fontSize:14,
  theme:{background:'#121212', foreground:'#eaeaea'}, drawBoldTextInBrightColors:false,
  linkHandler:{activate:openLink, allowNonHttpProtocols:false}, allowProposedApi:false,
});
const fit = new FitAddon.FitAddon();
term.loadAddon(fit);
term.loadAddon(new WebLinksAddon.WebLinksAddon(openLink));
term.open(pane);
const ws = new WebSocket('ws://' + location.host + '/terminal', token);
function send(msg) {
  if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify(msg));
}
// A private-use character must neither turn into a missing glyph nor shift
// adjacent columns. Keep xterm's Unicode handling intact, including CJK.
async function availableMeter() {
  let probe;
  try {
    const face = new FontFace('CardMeter', 'local("Segoe Fluent Icons"), local("Segoe MDL2 Assets")',
      { unicodeRange: 'U+EC4A', sizeAdjust: '50%' });
    await face.load();
    document.fonts.add(face);
    const canvas = document.createElement('canvas').getContext('2d');
    canvas.font = '40px CardMeter';
    const icon = canvas.measureText('\uec4a');
    if (!icon.actualBoundingBoxAscent || icon.width <= 0 || icon.width > 21) return false;
    probe = new Terminal({cols: 4, rows: 1});
    await new Promise(done => probe.write('\uec4a', done));
    return probe.buffer.active.getLine(0).getCell(0).getWidth() === 1;
  } catch {
    return false;
  } finally {
    probe?.dispose();
  }
}
let meter = false;
function resize() {
  fit.fit();
  const cols = Math.min(term.cols,512), rows = Math.min(term.rows,200);
  if (cols !== term.cols || rows !== term.rows) term.resize(cols,rows);
  send({type:'resize', cols, rows, meter});
}
const fontDialog = document.getElementById('fonts');
const form = document.getElementById('font-form');
const sample = document.getElementById('sample');
const fontError = document.getElementById('font-error');
const saveFont = form.querySelector('button[type=submit]');
let fonts;
function fontStyle(value) {
  const family = value.latin === 'UDEV Gothic' ? [value.latin] : [value.latin, value.japanese];
  return { fontFamily: (meter ? 'CardMeter, ' : '') + family.map(name => '"' + name + '"').join(', ') + ', monospace',
    fontSize: value.pt * 96 / 72 };
}
function selection() {
  const { latin, japanese, pt } = form.elements;
  return { latin: latin.value, japanese: japanese.value, pt: pt.valueAsNumber };
}
function preview() {
  const value = selection();
  form.elements.japanese.disabled = value.latin === 'UDEV Gothic';
  if (!form.elements.pt.validity.valid) return;
  const style = fontStyle(value);
  sample.style.fontFamily = style.fontFamily;
  sample.style.fontSize = style.fontSize + 'px';
}
function setSelection(value) {
  for (const key of ['latin', 'japanese', 'pt']) form.elements[key].value = value[key];
  preview();
}
form.addEventListener('input', preview);
document.getElementById('font-default').onclick = () => setSelection(fonts.defaults);
document.getElementById('font-cancel').onclick = () => fontDialog.close();
fontDialog.onclose = () => term.focus();
form.onsubmit = e => {
  e.preventDefault();
  if (ws.readyState !== WebSocket.OPEN) {
    fontError.textContent = '端末が切断されています。';
    return;
  }
  saveFont.disabled = true;
  send({ type: 'save-font', value: selection() });
};
window.addEventListener('keydown', e => {
  if ((!e.ctrlKey && !e.metaKey) || e.altKey || e.shiftKey || e.code !== 'Comma') return;
  e.preventDefault();
  e.stopPropagation();
  if (!e.isTrusted || !fonts || e.repeat || fontDialog.open) return;
  fontError.textContent = '';
  setSelection(fonts.value);
  fontDialog.showModal();
}, true);
info('接続中…', true);
ws.onopen = () => send({ type: 'read-font' });
ws.onclose = () => {
  if (fontDialog.open) fontDialog.close();
  paired = false;
  info('接続を終了しました。', true);
};
ws.onmessage = async ({data}) => {
  const msg = JSON.parse(data);
  switch (msg.type) {
    case 'fonts':
      meter = await availableMeter();
      fonts = msg;
      for (const name of fonts.latin) form.elements.latin.add(new Option(name, name));
      for (const [name, label] of Object.entries(fonts.japanese)) {
        form.elements.japanese.add(new Option(label, name));
      }
      term.options = fontStyle(fonts.value);
      resize();
      new ResizeObserver(resize).observe(pane);
      term.focus();
      break;
    case 'font-saved':
      saveFont.disabled = false;
      fonts.value = msg.value;
      term.options = fontStyle(msg.value);
      resize();
      fontDialog.close();
      break;
    case 'font-error':
      saveFont.disabled = false;
      fontError.textContent = '保存できませんでした。サイズと保存先を確認してください。';
      break;
    case 'output':
      if (notice.textContent === '接続中…') info('');
      term.write(Uint8Array.from(atob(msg.data), c => c.charCodeAt(0)));
      break;
    case 'paired':
      paired = true;
      info('');
      break;
    case 'url':
      openLink(null, msg.value);
      break;
    case 'save': {
      const a = document.createElement('a');
      a.href = '/save/' + msg.token;
      a.download = msg.name;
      a.click();
      break;
    }
  }
};
function input(text) {
  if (pending && (text === '\r' || text === '\n')) {
    info('添付ファイルを転送中です。完了後に送信してください。');
    return;
  }
  const bytes = new TextEncoder().encode(text);
  for (let n = 0; n < bytes.length; n += 16384) {
    send({type:'input',data:btoa(String.fromCharCode(...bytes.subarray(n,n+16384)))});
  }
}
term.onData(input);
term.attachCustomKeyEventHandler(e => {
  if (e.ctrlKey && !e.shiftKey && !e.altKey && e.code === 'KeyS') {
    e.preventDefault();
    if (e.type === 'keydown' && !e.repeat) input('\x13');
    return false;
  }
  return true;
});

async function upload(file) {
  pending++;
  try {
    const response = await fetch('/upload', {method:'POST',
      headers:{Authorization:'Bearer '+token, 'X-Name':encodeURIComponent(file.name)},
      body:file, redirect:'error'});
    if (!response.ok) throw Error();
  } catch {
    info('転送できませんでした。ファイル名と接続を確認してください。');
  } finally {
    pending--;
  }
}

window.addEventListener('dragover', e => {
  e.preventDefault();
  if (!fontDialog.open && paired && e.dataTransfer.types.includes('Files')) {
    e.dataTransfer.dropEffect = 'copy';
    pane.classList.add('drop');
  }
});
window.addEventListener('dragleave', e => { if (!e.relatedTarget) pane.classList.remove('drop'); });
window.addEventListener('drop', e => {
  e.preventDefault();
  pane.classList.remove('drop');
  if (!e.isTrusted || fontDialog.open) return;
  if (!paired) return info('接続先の Unreal Agent でファイル連携を開始できていません。');
  const files = Array.from(e.dataTransfer.files);
  if (!files.length || Array.from(e.dataTransfer.items).some(item => item.webkitGetAsEntry?.()?.isDirectory)) {
    return info('ファイルをドロップしてください。フォルダーはZIPにまとめて送れます。');
  }
  if (files.length + pending > 12) return info('一度に転送できるのは12件までです。');
  files.forEach(upload);
  term.focus();
});
