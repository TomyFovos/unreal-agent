'use strict';

const assert = require('node:assert/strict');
const { createHash } = require('node:crypto');
const { EventEmitter, on, once } = require('node:events');
const { readFile, writeFile } = require('node:fs/promises');
const { request } = require('node:http');
const { PassThrough } = require('node:stream');
const { test } = require('node:test');
const { WebSocket } = require('ws');
const { listen } = require('./desktop.cjs');

const target = { host: 'example.sbx', session: 'dev' };
const size = { type: 'resize', cols: 100, rows: 30 };
const name = '結果と資料 1.zip';
const payload = Buffer.from([0, 1, 2, 3, 255]);
const sha = createHash('sha256').update(payload).digest('hex');

// Exercise real HTTP and WebSocket traffic only on a loopback ephemeral port.
// No external SSH process, user configuration, provider or browser is used.
async function fixture(t, services = {}) {
  const child = Object.assign(new EventEmitter(), {
    stdin: new PassThrough(), stdout: new PassThrough(), exitCode: 0,
  });
  const reply = msg => child.stdout.write(JSON.stringify(msg) + '\n');
  const unexpected = () => assert.fail('unexpected desktop service');
  let starts = 0;
  const server = await listen(target, {
    connect(dest, initial) {
      starts++;
      assert.deepEqual(dest, target);
      assert.deepEqual(initial, { cols: size.cols, rows: size.rows });
      queueMicrotask(() => reply({ type: 'paired' }));
      return child;
    },
    openTunnel: unexpected, upload: unexpected, download: unexpected,
    ...services,
  });
  const url = new URL(server.url);
  const origin = url.origin, token = url.hash.slice(1);
  const auth = { Origin: origin, Authorization: 'Bearer ' + token, 'X-Name': encodeURIComponent(name) };
  t.after(() => { server.close(); child.stdout.end(); });
  function http(path, headers = {}, body) {
    return new Promise((resolve, reject) => {
      const req = request(origin + path, {
        method: body === undefined ? 'GET' : 'POST', agent: false, headers,
      }, res => {
        const data = [];
        res.on('data', chunk => data.push(chunk));
        res.once('error', reject);
        res.once('end', () => resolve({ code: res.statusCode, headers: res.headers, data: Buffer.concat(data) }));
      });
      req.once('error', reject);
      req.end(body);
    });
  }
  function socket(protocol = token, headers = { Origin: origin }) {
    const ws = new WebSocket('ws://' + url.host + '/terminal', protocol, { headers });
    t.after(() => ws.terminate());
    return ws;
  }
  async function pair() {
    const ws = socket();
    const messages = on(ws, 'message');
    t.after(() => messages.return());
    const next = async () => JSON.parse((await messages.next()).value[0].toString());
    await once(ws, 'open');
    assert.equal(starts, 0);
    ws.send(JSON.stringify(size));
    assert.deepEqual(await next(), { type: 'paired' });
    assert.equal(starts, 1);
    return { ws, next };
  }
  return { url, token, http, auth, socket, pair, child, reply, starts: () => starts };
}

test('only local assets are served; the session secret stays out of HTTP responses', { timeout: 5000 }, async t => {
  const { url, token, http, auth, starts } = await fixture(t);
  assert.equal(url.hostname, '127.0.0.1');
  assert.match(token, /^[\da-f]{64}$/);
  for (const path of ['/', '/client.js', '/xterm.js', '/fit.js', '/links.js', '/xterm.css']) {
    const { code, headers, data } = await http(path);
    assert.equal(code, 200, path);
    assert.equal(headers['cache-control'], 'no-store');
    assert.equal(headers['referrer-policy'], 'no-referrer');
    assert.match(headers['content-security-policy'], /frame-ancestors 'none'/);
    assert.ok(data.length && !data.includes(token));
  }
  assert.equal((await http('/remote.py')).code, 403);
  assert.equal((await http('/', { Host: 'example.invalid' })).code, 403);
  assert.equal((await http('/upload', auth, payload)).code, 403);
  assert.equal(starts(), 0);
});

test('WebSocket and uploads require the correct browser origin and secret', { timeout: 5000 }, async t => {
  const { socket, pair, auth, http, starts } = await fixture(t);
  for (const bad of [
    () => socket('wrong'),
    () => socket(undefined, { Origin: 'http://example.invalid' }),
    () => socket(undefined, { ...auth, Host: 'example.invalid' }),
  ]) {
    await assert.rejects(once(bad(), 'open'));
  }
  assert.equal(starts(), 0);
  await pair();
  await assert.rejects(once(socket(), 'open'));
  for (const headers of [{}, { ...auth, Origin: 'http://example.invalid' },
    { ...auth, Authorization: 'Bearer invalid' }]) {
    assert.equal((await http('/upload', headers, payload)).code, 403);
  }
  assert.equal((await http('/upload', { ...auth, 'X-Name': '%' }, payload)).code, 400);
  assert.equal((await http('/upload', { ...auth, 'X-Name': '..%2Ffile' }, payload)).code, 422);
  assert.equal(starts(), 1);
});

test('upload, PTY, user-triggered save and disconnect through the browser transport', { timeout: 5000 }, async t => {
  const remote = '/work/' + name;
  const key = 'f'.repeat(32);
  const { pair, http, auth, child, reply } = await fixture(t, {
    async upload(host, local, dest) {
      assert.equal(host, target.host);
      assert.equal(dest, remote);
      assert.deepEqual(await readFile(local), payload);
    },
    async download(host, src, local) {
      assert.equal(host, target.host);
      assert.equal(src, remote);
      await writeFile(local, payload, { flag: 'wx' });
    },
  });
  const { ws, next } = await pair();
  const incoming = on(child.stdin, 'data');
  t.after(() => incoming.return());
  const read = async () => JSON.parse((await incoming.next()).value[0].toString());
  const send = http('/upload', auth, payload);
  const stage = await read();
  assert.equal(stage.type, 'stage');
  assert.equal(stage.name, name);
  reply({ type: 'stage', id: stage.id, path: remote });
  assert.deepEqual(await read(), { type: 'finish', id: stage.id, sha });
  reply({ type: 'finish', id: stage.id });
  assert.equal((await send).code, 204);
  const output = { type: 'output', data: Buffer.from('表示').toString('base64') };
  reply(output);
  assert.deepEqual(await next(), output);
  const input = { type: 'input', data: 'Ew==' };
  ws.send(JSON.stringify(input));
  assert.deepEqual(await read(), input);
  reply({ type: 'download', id: key, name, path: remote, sha });
  const save = await next();
  assert.equal(save.type, 'save');
  assert.equal(save.name, name);
  const path = '/save/' + save.token;
  const file = await http(path);
  assert.equal(file.code, 200);
  assert.equal(file.headers['content-type'], 'application/octet-stream');
  assert.deepEqual(file.data, payload);
  assert.deepEqual(await read(), { type: 'saved', id: key });
  assert.equal((await http(path)).code, 404);
  const closed = once(ws, 'close');
  child.emit('close', 0);
  await closed;
  assert.equal(child.stdin.writableEnded, true);
});

// Use an isolated settings directory, never the operator's profile.
test('only local font preferences survive a new port and can be reset', { timeout: 5000 }, async t => {
  const fs = require('node:fs/promises');
  const path = require('node:path');
  const { fontStore } = require('./fonts.cjs');
  const folder = await fs.mkdtemp(path.join(require('node:os').tmpdir(), 'ua-font-'));
  const prefs = path.join(folder, 'desktop-font.json');
  t.after(async () => {
    await fs.unlink(prefs).catch(() => {});
    await fs.rmdir(folder);
  });
  const defaults = { latin: 'Consolas', japanese: 'BIZ UDGothic', pt: 10.5 };
  const example = JSON.parse(await readFile(path.join(__dirname, 'Unreal-Agent-font.json'), 'utf8'));
  assert.deepEqual(example.font, { face: 'Consolas, BIZ UDGothic', size: defaults.pt });
  const api = async () => {
    const { socket, starts } = await fixture(t, { fonts: fontStore(folder) });
    const ws = socket();
    await once(ws, 'open');
    return async (type, value) => {
      ws.send(JSON.stringify({ type, value }));
      const [response] = await once(ws, 'message');
      assert.equal(starts(), 0);
      return JSON.parse(response);
    };
  };
  const first = await api();
  const settings = await first('read-font');
  assert.deepEqual(settings.defaults, defaults);
  assert.deepEqual(settings.value, defaults);
  await assert.rejects(accessFont(), { code: 'ENOENT' });
  const selected = { latin: 'JetBrains Mono', japanese: 'Yu Gothic', pt: 13 };
  assert.deepEqual(await first('save-font', { ...selected, extra: 'ignored' }), {
    type: 'font-saved', value: selected,
  });
  for (const bad of [{pt:0}, {pt:25}, {pt:10.3}, {pt:'12'}, {latin:'invalid'}, {japanese:'__proto__'}]) {
    assert.deepEqual(await first('save-font', {...selected, ...bad}), {type:'font-error'});
  }
  assert.deepEqual(JSON.parse(await accessFont()), selected);
  const second = await api();
  assert.deepEqual((await second('read-font')).value, selected);
  await second('save-font', defaults);
  assert.deepEqual(JSON.parse(await accessFont()), defaults);
  await fs.writeFile(prefs, '{');
  assert.deepEqual((await second('read-font')).value, defaults);

  function accessFont() { return fs.readFile(prefs, 'utf8'); }
});
