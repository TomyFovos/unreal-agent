'use strict';

const { spawn } = require('node:child_process');
const { randomBytes, createHash } = require('node:crypto');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { createInterface } = require('node:readline');
const { pipeline } = require('node:stream/promises');
const { deflateSync } = require('node:zlib');
const { openTunnel } = require('./tunnel.cjs');
const { upload, download } = require('./transfer.cjs');

const id = () => randomBytes(16).toString('hex');
function validName(name) {
  return typeof name === 'string' && !['', '.', '..'].includes(name) &&
    Buffer.byteLength(name) <= 255 && !/["\\/\p{Cc}\p{Cs}\u202a-\u202e\u2066-\u2069]/u.test(name);
}
function destination(host, session, cwd) {
  if (!/^(?:[\w.][\w.+-]*@)?[\w.][\w.+-]*$/.test(host || '') || host.length > 255 ||
      !/^[\w][\w.-]{0,127}$/.test(session || '') ||
      (cwd && (!cwd.startsWith('/') || /[\p{Cc}]/u.test(cwd) || cwd.length > 2048))) {
    throw Error('Usage: node desktop.cjs SSH_ALIAS SESSION [ABSOLUTE_REMOTE_DIR]');
  }
  return { host, session, cwd };
}
function connect({ host, session, cwd }, size) {
  // The remote shell sees only fixed text and base64. Never interpolate user paths.
  const code = deflateSync(fs.readFileSync(path.join(__dirname, 'remote.py'))).toString('base64');
  const args = Buffer.from(JSON.stringify({session, cwd, ...size})).toString('base64');
  const command = 'python3 -u -c \'import base64,zlib;exec(zlib.decompress(base64.b64decode("' +
    code + '")))\' ' + args;
  const options = ['BatchMode=yes', 'StrictHostKeyChecking=yes', 'UpdateHostKeys=no',
    'ForwardAgent=no', 'ForwardX11=no', 'PermitLocalCommand=no', 'ClearAllForwardings=yes',
    'ControlMaster=no', 'ControlPath=none', 'ConnectTimeout=10', 'ServerAliveInterval=15',
    'ServerAliveCountMax=3'];
  return spawn(process.platform === 'win32' ? 'ssh.exe' : 'ssh',
    ['-T', ...options.flatMap(o => ['-o', o]), '--', host, command],
    {shell:false, windowsHide:true, stdio:['pipe','pipe','inherit']});
}

async function digest(file) {
  const hash = createHash('sha256');
  for await (const block of fs.createReadStream(file)) hash.update(block);
  return hash.digest('hex');
}
async function temporary() {
  const dir = await fs.promises.mkdtemp(path.join(os.tmpdir(), 'ua-'));
  const file = path.join(dir, 'data');
  return {file, async dispose() {
    await fs.promises.unlink(file).catch(() => {});
    await fs.promises.rmdir(dir).catch(() => {});
  }};
}

class Session {
  constructor(target, send, close, services = {}) {
    this.target = target;
    this.notify = send;
    this.end = close;
    this.services = {connect, upload, download, openTunnel, ...services};
    this.abort = new AbortController();
    this.waiting = new Map();
    this.downloads = new Map();
    this.pending = 0;
    this.saveUntil = 0;
  }
  start(size) {
    const child = this.child = this.services.connect(this.target, size);
    child.on('error', this.end);
    child.stdin.on('error', this.end);
    child.stdout.on('error', this.end);
    child.on('close', this.end);
    createInterface({input:child.stdout, crlfDelay:Infinity}).on('line', line => {
      try { this.remote(JSON.parse(line)); } catch { this.end(); }
    });
  }
  tell(msg) {
    if (this.child && !this.abort.signal.aborted) this.child.stdin.write(JSON.stringify(msg)+'\n');
  }
  input(msg) {
    if (msg.type === 'resize' && Number.isInteger(msg.cols) && Number.isInteger(msg.rows)) {
      const size = {cols:msg.cols, rows:msg.rows};
      if (!this.child) this.start(msg.meter === true ? { ...size, meter: true } : size);
      else this.tell({type:'resize', ...size});
    } else if (msg.type === 'input' && typeof msg.data === 'string' &&
               /^[a-zA-Z0-9+/]{1,24000}={0,2}$/.test(msg.data)) {
      if (msg.data === 'Ew==') this.saveUntil = Date.now() + 30000;
      this.tell({type:'input', data:msg.data});
    }
  }
  remote(msg) {
    if (this.abort.signal.aborted) return;
    switch (msg.type) {
      case 'paired':
        this.paired = true;
        this.notify({type:'paired'});
        break;
      case 'output': case 'url':
        this.notify(msg);
        break;
      case 'stage': case 'finish': case 'transfer-error':
        this.waiting.get(msg.id)?.(msg);
        break;
      case 'login':
        if (msg.value === 'codex' && /^[\da-f-]{36}$/.test(msg.id)) void this.login(msg.id);
        break;
      case 'login-end':
        if (msg.id === this.loginID) this.logout();
        break;
      case 'download':
        if (!/^[a-f0-9]{32}$/.test(msg.id)) return;
        if (Date.now() > this.saveUntil || !validName(msg.name)) {
          this.tell({type:'abort', id:msg.id});
          return;
        }
        this.saveUntil = 0;
        void this.receive(msg);
    }
  }
  logout() {
    clearTimeout(this.timer);
    this.loginAbort?.abort();
    this.stop?.();
    this.stop = this.loginID = undefined;
  }
  async login(key) {
    this.logout();
    this.loginID = key;
    const {signal} = this.loginAbort = new AbortController();
    try {
      const close = await this.services.openTunnel(this.target.host, {signal});
      if (signal.aborted) return close();
      this.stop = close;
      this.timer = setTimeout(() => this.logout(), 300000);
      this.tell({type:'login-ready', id:key});
    } catch {
      if (!signal.aborted) this.tell({type:'login-unavailable', id:key});
    }
  }
  request(msg) {
    return new Promise((resolve, reject) => {
      if (this.abort.signal.aborted) return reject(Error('Disconnected'));
      const complete = reply => {
        this.waiting.delete(msg.id);
        clearTimeout(timer);
        if (reply?.type === msg.type) resolve(reply);
        else reject(Error('Transfer failed'));
      };
      const timer = setTimeout(complete, 120000);
      this.waiting.set(msg.id, complete);
      this.tell(msg);
    });
  }
  async sendFile(name, stream) {
    if (!this.paired || !validName(name) || this.pending >= 12) throw Error('Unavailable');
    this.pending++;
    const key = id();
    const {signal} = this.abort;
    let temp;
    try {
      const stage = await this.request({type:'stage', id:key, name});
      temp = await temporary();
      const hash = createHash('sha256');
      await pipeline(stream, async function* (source) {
        for await (const chunk of source) { hash.update(chunk); yield chunk; }
      }, fs.createWriteStream(temp.file, {mode:0o600, flags:'wx'}), {signal});
      await this.services.upload(this.target.host, temp.file, stage.path, {signal});
      await this.request({type:'finish', id:key, sha:hash.digest('hex')});
    } catch (err) {
      this.tell({type:'abort', id:key});
      throw err;
    } finally {
      this.pending--;
      await temp?.dispose();
    }
  }
  async receive(msg) {
    const {signal} = this.abort;
    let temp;
    try {
      temp = await temporary();
      await this.services.download(this.target.host, msg.path, temp.file, {signal});
      if (await digest(temp.file) !== msg.sha) throw Error('Mismatch');
      signal.throwIfAborted();
      const token = id();
      const timer = setTimeout(() => {
        this.downloads.delete(token);
        void temp.dispose();
        this.tell({type:'abort', id:msg.id});
      }, 60000);
      this.downloads.set(token, {msg, temp, timer});
      this.notify({type:'save', token, name:msg.name});
    } catch {
      await temp?.dispose();
      this.tell({type:'abort', id:msg.id});
    }
  }
  async save(token, res) {
    const item = this.downloads.get(token);
    if (!item) return res.writeHead(404).end();
    this.downloads.delete(token);
    const {msg, temp, timer} = item;
    clearTimeout(timer);
    try {
      res.writeHead(200, {'Content-Type':'application/octet-stream',
        'Content-Disposition':"attachment; filename*=UTF-8''" + encodeURIComponent(msg.name).replace(/'/g, '%27')});
      await pipeline(fs.createReadStream(temp.file), res, {signal:this.abort.signal});
      this.tell({type:'saved', id:msg.id});
    } catch {
      this.tell({type:'abort', id:msg.id});
    } finally {
      await temp.dispose();
    }
  }
  close() {
    this.abort.abort();
    this.logout();
    for (const done of this.waiting.values()) done();
    for (const {temp,timer} of this.downloads.values()) {
      clearTimeout(timer);
      void temp.dispose();
    }
    this.downloads.clear();
    if (this.child) {
      this.child.stdin.end();
      const child = this.child;
      setTimeout(() => { if (child.exitCode === null) child.kill(); }, 2000).unref();
    }
  }
}

module.exports = { Session, destination };
