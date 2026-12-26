'use strict';

const assert = require('node:assert/strict');
const { createHash } = require('node:crypto');
const { EventEmitter, on } = require('node:events');
const { access, readFile, writeFile } = require('node:fs/promises');
const { PassThrough, Readable } = require('node:stream');
const { test } = require('node:test');
const { Session, destination } = require('./session.cjs');

const host = 'agent@example.sbx';
const target = destination(host, 'example', '/home/agent/試験');
const size = { cols: 100, rows: 30 };
const name = "資料 1's.zip";
const bytes = Buffer.from([0, 13, 10, 255, 1]);
const sha = createHash('sha256').update(bytes).digest('hex');
const key = 'a'.repeat(32);
const download = { type: 'download', id: key, name, path: '/work/' + name, sha };
const login = { type: 'login', id: '11111111-2222-3333-4444-555555555555', value: 'codex' };

function fixture(t, services = {}) {
  const child = Object.assign(new EventEmitter(), {
    stdin: new PassThrough(), stdout: new PassThrough(), exitCode: 0,
  });
  const bus = new EventEmitter();
  const incoming = on(bus, 'message');
  t.after(() => incoming.return());
  const messages = [];
  const send = msg => {
    messages.push(msg);
    bus.emit('message', msg);
  };
  child.stdin.on('data', chunk => send(JSON.parse(chunk)));
  const reply = msg => child.stdout.write(JSON.stringify(msg) + '\n');
  const unexpected = () => assert.fail('unexpected desktop service');
  const session = new Session(target, send, () => session.close(), {
    connect(dest, initial) {
      assert.equal(dest, target);
      assert.deepEqual(initial, size);
      return child;
    },
    openTunnel: unexpected, upload: unexpected, download: unexpected,
    ...services,
  });
  t.after(() => {
    if (!session.abort.signal.aborted) session.close();
    child.stdout.end();
  });
  session.input({ type: 'resize', ...size });
  reply({ type: 'paired' });
  async function next(type) {
    const { value: [msg] } = await incoming.next();
    assert.equal(msg.type, type);
    return msg;
  }
  return { session, child, messages, reply, next };
}

test('SSH target rejects options and malformed sessions before connecting', () => {
  assert.deepEqual(target, { host, session: 'example', cwd: '/home/agent/試験' });
  for (const args of [['-bad', 'a'], ['a:dir', 'b'], [host, '-x'], [host, 'a b'],
    [host, 'x', 'relative'], [host, 'x', '/x\n']]) {
    assert.throws(() => destination(...args));
  }
});

for (const failure of ['', 'stage', 'upload', 'finish']) {
  test('drop file: ' + (failure || 'verified delivery'), { timeout: 5000 }, async t => {
    let file;
    const { session, reply, next } = fixture(t, {
      async upload(server, local, remote, { signal }) {
        assert.equal(server, host);
        assert.equal(signal, session.abort.signal);
        assert.equal(remote, '/drop/' + name);
        file = local;
        assert.deepEqual(await readFile(local), bytes);
        if (failure === 'upload') throw Error('upload failed');
      },
    });
    await next('paired');
    await assert.rejects(session.sendFile('../bad', Readable.from([])));
    const task = session.sendFile(name, Readable.from([bytes.subarray(0, 2), bytes.subarray(2)]));
    const done = failure ? assert.rejects(task, /Transfer failed|upload failed/) : task;
    const stage = await next('stage');
    assert.match(stage.id, /^[\da-f]{32}$/);
    assert.equal(stage.name, name);
    const id = stage.id;
    reply({ type: failure === 'stage' ? 'transfer-error' : 'stage', id, path: '/drop/' + name });
    if (!failure || failure === 'finish') {
      assert.deepEqual(await next('finish'), { type: 'finish', id, sha });
      reply({ type: failure ? 'transfer-error' : 'finish', id });
    }
    await done;
    if (failure) assert.deepEqual(await next('abort'), { type: 'abort', id });
    assert.equal(session.pending, 0);
    assert.equal(session.waiting.size, 0);
    if (failure === 'stage') assert.equal(file, undefined);
    else await assert.rejects(access(file), { code: 'ENOENT' });
  });
}

function response() {
  const stream = new PassThrough();
  const chunks = [];
  stream.on('data', chunk => chunks.push(chunk));
  stream.writeHead = (status, headers) => Object.assign(stream, { status, headers });
  stream.bytes = () => Buffer.concat(chunks);
  return stream;
}

test('Ctrl+S permits one verified download, saved only after streaming', { timeout: 5000 }, async t => {
  let file;
  const { session, reply, next } = fixture(t, {
    async download(server, remote, local, { signal }) {
      assert.equal(server, host);
      assert.equal(signal, session.abort.signal);
      assert.equal(remote, download.path);
      file = local;
      await writeFile(local, bytes, { flag: 'wx' });
    },
  });
  await next('paired');
  reply(download);
  await next('abort');
  assert.equal(file, undefined);
  session.input({ type: 'input', data: 'Ew==' });
  await next('input');
  reply(download);
  const save = await next('save');
  assert.equal(save.name, name);
  assert.match(save.token, /^[\da-f]{32}$/);
  reply({ ...download, id: 'b'.repeat(32) });
  await next('abort');
  const res = response();
  await session.save(save.token, res);
  assert.equal(res.status, 200);
  assert.match(res.headers['Content-Disposition'], /^attachment; filename\*=UTF-8''.+%20.*%27s\.zip$/);
  assert.deepEqual(res.bytes(), bytes);
  assert.deepEqual(await next('saved'), { type: 'saved', id: key });
  await assert.rejects(access(file), { code: 'ENOENT' });
  const repeat = response();
  await session.save(save.token, repeat);
  assert.equal(repeat.status, 404);
  assert.equal(session.downloads.size, 0);
});

test('download hash mismatch never reaches the browser', { timeout: 5000 }, async t => {
  let file;
  const { session, reply, next } = fixture(t, {
    async download(server, remote, local) {
      file = local;
      await writeFile(local, 'damaged');
    },
  });
  await next('paired');
  session.input({ type: 'input', data: 'Ew==' });
  await next('input');
  reply(download);
  assert.deepEqual(await next('abort'), { type: 'abort', id: key });
  await assert.rejects(access(file), { code: 'ENOENT' });
  assert.equal(session.downloads.size, 0);
});

test('login-end releases only its own tunnel; unavailable tunnel falls back', { timeout: 5000 }, async t => {
  let released = 0;
  const { reply, next } = fixture(t, {
    async openTunnel(server) {
      assert.equal(server, host);
      if (released) throw Error('busy');
      return () => released++;
    },
  });
  await next('paired');
  reply(login);
  assert.deepEqual(await next('login-ready'), { type: 'login-ready', id: login.id });
  reply({ type: 'login-end', id: 'stale' });
  assert.equal(released, 0);
  reply({ type: 'login-end', id: login.id });
  assert.equal(released, 1);
  reply(login);
  assert.deepEqual(await next('login-unavailable'), { type: 'login-unavailable', id: login.id });
});

test('disconnect rejects pending transfers and closes an active tunnel', { timeout: 5000 }, async t => {
  let released = 0;
  const { session, reply, next, child } = fixture(t, {
    async openTunnel() { return () => released++; },
  });
  await next('paired');
  reply(login);
  await next('login-ready');
  const pending = assert.rejects(session.sendFile(name, Readable.from([bytes])));
  await next('stage');
  child.emit('close', 1);
  await pending;
  assert.equal(session.pending, 0);
  assert.equal(session.waiting.size, 0);
  assert.equal(released, 1);
  assert.ok(session.abort.signal.aborted);
  assert.ok(child.stdin.writableEnded);
});

test('a tunnel completing after cancellation never acknowledges readiness', async t => {
  let resolve, released = 0;
  const { reply, next, messages } = fixture(t, {
    openTunnel() { return new Promise(done => { resolve = done; }); },
  });
  await next('paired');
  reply(login);
  reply({ type: 'login-end', id: login.id });
  resolve(() => released++);
  await new Promise(done => setImmediate(done));
  assert.equal(released, 1);
  assert.deepEqual(messages, [{ type: 'paired' }]);
});
