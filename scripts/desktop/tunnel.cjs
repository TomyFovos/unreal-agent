'use strict';

const { spawn } = require('node:child_process');
const net = require('node:net');

const loopback = '127.0.0.1';
const port = 1455;

// Verify the actual forwarded path before invoking Codex. ExitOnForwardFailure
// covers the local bind, but a remote policy can still deny direct-tcpip.
// A one-use probe on the far end also detects a busy remote callback port.
// The probe receives only its own random challenge, never an OAuth request.
// Closing from the client first avoids leaving port 1455 in TIME_WAIT.
const probe = `python3 -u -c '
import os, socket, sys
with socket.socket() as listener:
    listener.settimeout(6)
    listener.bind(("127.0.0.1", 1455))
    listener.listen(1)
    value = os.urandom(16).hex()
    print("UA-PROBE " + value)
    conn, _ = listener.accept()
    with conn, conn.makefile("rb") as source:
        conn.settimeout(4)
        if source.read(33) != value.encode():
            sys.exit(1)
print("UA-READY")
sys.stdin.buffer.read(1)
'`;

// One independent SSH process for this login only. Its stdin stays open
// until close() or the desktop exits. The CLI owns the callback from READY.
async function openTunnel(host, options = {}) {
  if (typeof host !== 'string' || !/^(?!-)[a-zA-Z0-9_:.@+%\[\]-]{1,255}$/.test(host)) {
    throw new Error('Invalid SSH destination');
  }
  const { timeoutMs = 8000, signal, spawn: start = spawn, connect = net.createConnection } = options;
  signal?.throwIfAborted();
  const args = [
    '-T', '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=6',
    '-o', 'StrictHostKeyChecking=yes', '-o', 'UpdateHostKeys=no',
    '-o', 'ControlMaster=no', '-o', 'ControlPath=none',
    '-o', 'ForwardAgent=no', '-o', 'ForwardX11=no', '-o', 'PermitLocalCommand=no',
    '-o', 'GatewayPorts=no', '-o', 'ExitOnForwardFailure=yes',
    '-L', `${loopback}:${port}:${loopback}:${port}`, '--', host, probe,
  ];
  const ssh = start(process.platform === 'win32' ? 'ssh.exe' : 'ssh', args, {
    shell: false, windowsHide: true, stdio: ['pipe', 'pipe', 'ignore'],
  });
  return new Promise((resolve, reject) => {
    let closed = false, ready = false, socket, pending = '';
    const timer = setTimeout(fail, timeoutMs);
    function close() {
      if (closed) return;
      closed = true;
      clearTimeout(timer);
      signal?.removeEventListener('abort', fail);
      socket?.destroy();
      ssh.stdin.end();
      if (ssh.exitCode === null && ssh.signalCode === null) ssh.kill();
    }
    function fail() {
      close();
      if (!ready) reject(new Error('SSH login forwarding unavailable'));
    }
    ssh.once('error', fail);
    ssh.once('exit', fail);
    ssh.stdin.on('error', fail);
    ssh.stdout.on('error', fail);
    signal?.addEventListener('abort', fail, { once: true });
    if (signal?.aborted) return fail();
    ssh.stdout.setEncoding('utf8');
    ssh.stdout.on('data', chunk => {
      if (closed || ready) return;
      pending += chunk;
      if (pending.length > 4096) return fail();
      const lines = pending.split(/\r?\n/);
      pending = lines.pop();
      for (const line of lines) {
        const challenge = /^UA-PROBE ([0-9a-f]{32})$/.exec(line);
        if (challenge && !socket) {
          try {
            socket = connect({ host: loopback, port });
            socket.once('error', fail);
            socket.once('connect', () => socket.end(challenge[1]));
          } catch {
            return fail();
          }
        } else if (line === 'UA-READY' && socket?.writableEnded) {
          clearTimeout(timer);
          ready = true;
          resolve(close);
          return;
        }
      }
    });
  });
}

module.exports = { openTunnel };
