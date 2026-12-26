'use strict';

const assert = require('node:assert/strict');
const { EventEmitter } = require('node:events');
const { mkdtemp, writeFile, unlink, rmdir } = require('node:fs/promises');
const { tmpdir } = require('node:os');
const path = require('node:path');
const { PassThrough } = require('node:stream');
const { test } = require('node:test');
const { upload, download } = require('./transfer.cjs');

const host = 'agent@example.sbx';
const remote = "/home/agent/日 本/uuid/[調査] #42 (O'Brien) & $.zip";

async function staging(t) {
  const dir = await mkdtemp(path.join(tmpdir(), 'ua 転送 & '));
  const source = path.join(dir, 'source.tmp');
  const target = path.join(dir, 'result.bin');
  await writeFile(source, 'probe');
  t.after(async () => {
    await unlink(source);
    await rmdir(dir);
  });
  return { dir, source, target };
}

function fixture(dir, done = child => child.emit('close', 0)) {
  const lines = [];
  function spawn(exe, args, options) {
    assert.equal(exe, process.platform === 'win32' ? 'sftp.exe' : 'sftp');
    assert.equal(options.cwd, dir);
    assert.equal(options.shell, false);
    assert.equal(options.windowsHide, true);
    assert.deepEqual(options.stdio, ['pipe', 'ignore', 'ignore']);
    assert.deepEqual(args.slice(0, 2), ['-b', '-']);
    assert.deepEqual(args.slice(-2), ['--', host]);
    for (const arg of ['BatchMode=yes', 'StrictHostKeyChecking=yes',
      'ClearAllForwardings=yes', 'ForwardAgent=no', 'PermitLocalCommand=no']) {
      assert.ok(args.includes(arg));
    }
    const child = Object.assign(new EventEmitter(), { stdin: new PassThrough() });
    child.stdin.on('data', data => lines.push(data.toString('utf8')));
    child.stdin.once('finish', () => done(child, options));
    return child;
  }
  return { lines, spawn };
}

test('one UTF-8 batch command per transfer using a private local cwd', async t => {
  const { dir, source, target } = await staging(t);
  const { lines, spawn } = fixture(dir);
  await upload(host, source, remote, { spawn });
  await download(host, remote, target, { spawn });
  assert.deepEqual(lines, [
    'put "./source.tmp" "' + remote + '"\n',
    'get "' + remote + '" "./result.bin"\n',
  ]);
});

test('invalid destinations, batch arguments and staging files never reach sftp', async t => {
  const { dir, source, target } = await staging(t);
  const options = { spawn: () => assert.fail('unexpected SFTP launch') };
  for (const dest of ['-oX', 'a:b', 'a b', 'x\n', 'user@-opt', 'user@host:dir', '']) {
    await assert.rejects(upload(dest, source, remote, options), /Invalid SSH/);
  }
  for (const name of ['relative', '/a/', '/..', '/tmp//x', '/a/./b', '/tmp/../b',
    '/x\0', '/bad\n!cmd', '/bad\r!cmd', '/x\\', '/x"', '/\ud800', '/' + '文'.repeat(700)]) {
    await assert.rejects(download(host, name, target, options), /staging path|too long/);
  }
  for (const name of ['relative', path.join(dir, 'file"\n!command'), path.join(dir, '-p')]) {
    await assert.rejects(download(host, remote, name, options), /local staging/);
  }
  await assert.rejects(download(host, remote, source, options), /Invalid staging file/);
  await assert.rejects(upload(host, target, remote, options), /Invalid staging file/);
});

test('transfer rejects failed exits and broken input without exposing file details', async t => {
  const { dir, source } = await staging(t);
  for (const finish of [
    c => c.emit('close', 1), c => c.emit('close', null),
    c => { c.emit('error', new Error(remote)); c.emit('close', 0); },
    c => { c.stdin.emit('error', new Error(remote)); c.emit('close', 0); },
  ]) {
    await assert.rejects(upload(host, source, remote, fixture(dir, finish)), {
      message: 'SFTP transfer failed',
    });
  }
});

test('abort before or during a transfer leaves cleanup until after close', async t => {
  const { dir, target } = await staging(t);
  const ctl = new AbortController();
  let closed = false;
  const { spawn, lines } = fixture(dir, (child, options) => {
    assert.equal(options.signal, ctl.signal);
    ctl.abort();
    child.emit('error', ctl.signal.reason);
    setImmediate(() => {
      closed = true;
      child.emit('close', null);
    });
  });
  const attempt = () => download(host, remote, target, { signal: ctl.signal, spawn });
  await assert.rejects(attempt(), { name: 'AbortError' });
  assert.ok(closed);
  await assert.rejects(attempt(), { name: 'AbortError' });
  assert.equal(lines.length, 1);
});
