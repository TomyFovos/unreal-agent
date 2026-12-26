'use strict';

const assert = require('node:assert/strict');
const { EventEmitter } = require('node:events');
const { PassThrough } = require('node:stream');
const { test } = require('node:test');
const { openTunnel } = require('./tunnel.cjs');

const destination = 'user@host.example';
const value = '0123456789abcdef0123456789abcdef';

function fixture() {
  const ssh = Object.assign(new EventEmitter(), {
    exitCode: null, signalCode: null,
    stdin: new PassThrough(), stdout: new PassThrough(),
    kills: 0, kill() { this.kills++; },
  });
  const conn = new PassThrough();
  const options = {
    spawn(exe, args, opts) {
      assert.equal(exe, process.platform === 'win32' ? 'ssh.exe' : 'ssh');
      assert.equal(opts.shell, false);
      assert.equal(opts.windowsHide, true);
      assert.equal(args[args.indexOf('-L') + 1], '127.0.0.1:1455:127.0.0.1:1455');
      assert.equal(args.at(-2), destination);
      assert.ok(args.includes('ExitOnForwardFailure=yes'));
      assert.ok(args.includes('ControlPath=none'));
      assert.ok(args.includes('StrictHostKeyChecking=yes'));
      assert.ok(args.includes('BatchMode=yes'));
      return ssh;
    },
    connect(address) {
      assert.deepEqual(address, { host: '127.0.0.1', port: 1455 });
      return conn;
    },
    timeoutMs: 1000,
  };
  return { ssh, conn, options };
}

test('ready only after a forwarded challenge and release of the remote listener', async () => {
  const { ssh, conn, options } = fixture();
  const pending = openTunnel(destination, options);
  let ready = false;
  pending.then(() => { ready = true; }, () => {});
  ssh.stdout.write('welcome\r\nUA-');
  ssh.stdout.write('PROBE ' + value + '\r\n');
  conn.emit('connect');
  assert.equal(conn.read().toString(), value);
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(ready, false);
  ssh.stdout.write('UA-REA');
  ssh.stdout.write('DY\n');
  const close = await pending;
  assert.equal(ssh.stdin.writableEnded, false);
  close();
  close();
  assert.equal(ssh.kills, 1);
  assert.equal(ssh.stdin.writableEnded, true);
  assert.equal(conn.destroyed, true);
});

test('SSH spawn error, bind conflict, probe failure, cancellation and timeout close cleanly', async t => {
  for (const label of ['spawn', 'busy', 'probe', 'cancel', 'timeout']) {
    await t.test(label, async () => {
      const { ssh, conn, options } = fixture();
      const controller = new AbortController();
      const result = openTunnel(destination, {
        ...options, signal: controller.signal, timeoutMs: label === 'timeout' ? 10 : 1000,
      });
      switch (label) {
        case 'spawn': ssh.emit('error', new Error('raw SSH diagnostics')); break;
        case 'busy': ssh.exitCode = 255; ssh.emit('exit', 255); break;
        case 'probe':
          ssh.stdout.write('UA-PROBE ' + value + '\n');
          conn.emit('error', new Error('raw socket diagnostics'));
          break;
        case 'cancel': controller.abort(); break;
        case 'timeout': ssh.stdout.write('UA-READY\n'); break;
      }
      await assert.rejects(result, { message: 'SSH login forwarding unavailable' });
      assert.equal(ssh.kills, label === 'busy' ? 0 : 1);
      assert.equal(ssh.stdin.writableEnded, true);
    });
  }
});

test('abort after readiness releases the active listener', async () => {
  const { ssh, conn, options } = fixture();
  const controller = new AbortController();
  const pending = openTunnel(destination, { ...options, signal: controller.signal });
  ssh.stdout.write('UA-PROBE ' + value + '\n');
  conn.emit('connect');
  ssh.stdout.write('UA-READY\n');
  const close = await pending;
  controller.abort();
  close();
  assert.equal(ssh.kills, 1);
});

test('invalid destinations never reach SSH', async () => {
  for (const host of ['', '-Fconfig', 'user@host/path', 'host example', 'host\n', 'a;echo bad']) {
    await assert.rejects(openTunnel(host, fixture().options), /Invalid SSH destination/);
  }
});
