'use strict';

const http = require('node:http');
const fs = require('node:fs');
const path = require('node:path');
const {randomBytes} = require('node:crypto');
const {spawn} = require('node:child_process');
const {WebSocketServer, WebSocket} = require('ws');
const {Session, destination} = require('./session.cjs');
const {fontStore} = require('./fonts.cjs');

const assets = new Map([
  ['/', 'index.html'], ['/client.js', 'client.js'],
  ['/xterm.js', require.resolve('@xterm/xterm')],
  ['/fit.js', require.resolve('@xterm/addon-fit')],
  ['/links.js', require.resolve('@xterm/addon-web-links')],
  ['/xterm.css', 'node_modules/@xterm/xterm/css/xterm.css'],
]);

async function listen(target, services) {
  const fonts = services?.fonts || fontStore();
  const token = randomBytes(32).toString('hex');
  const wss = new WebSocketServer({noServer:true, maxPayload:32768});
  let origin, host, session, socket, closed = false;
  function close() {
    if (closed) return;
    closed = true;
    clearTimeout(expiry);
    session?.close();
    socket?.terminate();
    wss.close();
    server.close();
    server.closeAllConnections();
  }
  const expiry = setTimeout(close, 90000);
  const server = http.createServer((req, res) => {
    res.setHeader('Cache-Control', 'no-store');
    res.setHeader('X-Content-Type-Options', 'nosniff');
    res.setHeader('Referrer-Policy', 'no-referrer');
    res.setHeader('Content-Security-Policy', "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self' ws://" + host + "; frame-ancestors 'none'; base-uri 'none'; form-action 'none'");
    if (req.headers.host !== host || closed) return res.writeHead(403).end();
    if (req.method === 'GET' && assets.has(req.url)) {
      const file = path.resolve(__dirname, assets.get(req.url));
      res.setHeader('Content-Type', ({'.js':'text/javascript', '.html':'text/html', '.css':'text/css'})[path.extname(file)]+'; charset=utf-8');
      return fs.createReadStream(file).on('error', () => res.destroy()).pipe(res);
    }
    if (req.method === 'GET' && /^\/save\/[a-f0-9]{32}$/.test(req.url) && session) {
      return session.save(req.url.slice(6), res);
    }
    if (req.method !== 'POST' || req.url !== '/upload' || !session ||
        req.headers.origin !== origin || req.headers.authorization !== 'Bearer ' + token) {
      return res.writeHead(403).end();
    }
    let name;
    try { name = decodeURIComponent(req.headers['x-name'] || ''); }
    catch { return res.writeHead(400).end(); }
    session.sendFile(name, req).then(() => res.writeHead(204).end(),
      () => res.writeHead(422).end());
  });
  server.on('upgrade', (req, sock, head) => {
    if (closed || socket || req.url !== '/terminal' || req.headers.host !== host ||
        req.headers.origin !== origin || req.headers['sec-websocket-protocol'] !== token) {
      sock.destroy();
      return;
    }
    wss.handleUpgrade(req, sock, head, ws => {
      socket = ws;
      clearTimeout(expiry);
      session = new Session(target, msg => {
        if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify(msg));
      }, close, services);
      ws.on('error', close);
      ws.on('close', close);
      ws.on('message', async data => {
        let message;
        try { message = JSON.parse(data.toString()); } catch { return close(); }
        // Browser-only requests never enter Session or the SSH stream.
        if (message?.type === 'read-font' || message?.type === 'save-font') {
          let reply;
          try {
            reply = message.type === 'read-font' ? await fonts.load() : await fonts.save(message.value);
          } catch {
            reply = {type:'font-error'};
          }
          if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify(reply));
          return;
        }
        try { session.input(message); } catch { close(); }
      });
    });
  });
  await new Promise((resolve,reject) => {
    server.once('error',reject);
    server.listen(0,'127.0.0.1',resolve);
  }).catch(err => { clearTimeout(expiry); throw err; });
  host = '127.0.0.1:' + server.address().port;
  origin = 'http://' + host;
  return {url:origin + '/#' + token, close};
}

function launch(url) {
  // Open a local-only page. The fragment never appears in an HTTP request.
  if (process.platform === 'win32') {
    for (const dir of [process.env['ProgramFiles(x86)'], process.env.ProgramFiles, process.env.LOCALAPPDATA].filter(Boolean)) {
      for (const file of ['Microsoft/Edge/Application/msedge.exe','Google/Chrome/Application/chrome.exe']) {
        const exe = path.join(dir,file);
        if (fs.existsSync(exe)) return spawn(exe, ['--app='+url], {stdio:'ignore', detached:true});
      }
    }
    return spawn('rundll32.exe', ['url.dll,FileProtocolHandler',url], {stdio:'ignore'});
  }
  return spawn(process.platform === 'darwin' ? 'open' : 'xdg-open', [url], {stdio:'ignore'});
}
async function main() {
  const target = destination(...process.argv.slice(2));
  const {url,close} = await listen(target);
  process.once('SIGINT',close);
  process.once('SIGTERM',close);
  const browser = launch(url);
  browser.once('error', () => { console.error('ブラウザーを開けませんでした。'); close(); });
  browser.unref();
  console.log('Unreal Agent   ' + target.host + ' / ' + target.session + '   Ctrl+, フォント設定   Ctrl+C で切断');
}
if (require.main === module) main().catch(err => { console.error(err.message); process.exitCode = 1; });
module.exports = { listen };
