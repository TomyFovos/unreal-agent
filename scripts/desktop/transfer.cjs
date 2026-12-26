'use strict';

const { spawn } = require('node:child_process');
const { lstat } = require('node:fs/promises');
const path = require('node:path');

function batchLine(put, host, localFile, remotePath) {
  // sftp also accepts host:path. Only an SSH alias (optionally user@alias)
  // is a destination here; paths belong exclusively to the batch command.
  if (typeof host !== 'string' || host.length > 255 ||
      !/^(?:[\w.][\w.+-]*@)?[\w.][\w.+-]*$/.test(host)) {
    throw new Error('Invalid SSH destination');
  }
  if (typeof localFile !== 'string' || !path.isAbsolute(localFile) ||
      !/^[\w.][\w.-]*$/.test(path.basename(localFile)) ||
      ['.', '..'].includes(path.basename(localFile)) || localFile.includes('\0')) {
    throw new Error('Invalid local staging path');
  }
  // OpenSSH protects blanks and glob characters inside double quotes.
  // Reject line breaks, escapes, invalid Unicode and ambiguous path segments.
  if (typeof remotePath !== 'string' || !remotePath.startsWith('/') ||
      /["\\\p{Cc}\p{Cs}\u2028\u2029]/u.test(remotePath) ||
      remotePath.slice(1).split('/').some(part => !part || part === '.' || part === '..')) {
    throw new Error('Invalid remote staging path');
  }
  const local = `"./${path.basename(localFile)}"`;
  const remote = `"${remotePath}"`;
  const line = put ? `put ${local} ${remote}\n` : `get ${remote} ${local}\n`;
  // A batch command must fit inside one OpenSSH input buffer.
  if (Buffer.byteLength(line) > 2048) throw new Error('Staging path too long');
  return line;
}

async function transfer(put, host, localFile, remotePath, { signal, spawn: start = spawn } = {}) {
  const line = batchLine(put, host, localFile, remotePath);
  signal?.throwIfAborted();
  const file = await lstat(localFile).catch(err => {
    if (err.code !== 'ENOENT') throw err;
  });
  if (put ? !file?.isFile() : file !== undefined) throw new Error('Invalid staging file');
  signal?.throwIfAborted();

  const args = [
    '-b', '-', '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=10',
    '-o', 'StrictHostKeyChecking=yes', '-o', 'UpdateHostKeys=no',
    '-o', 'ControlMaster=no', '-o', 'ControlPath=none',
    '-o', 'ClearAllForwardings=yes', '-o', 'ForwardAgent=no',
    '-o', 'ForwardX11=no', '-o', 'PermitLocalCommand=no',
    '-o', 'ServerAliveInterval=15', '-o', 'ServerAliveCountMax=3',
    '--', host,
  ];
  const child = start(process.platform === 'win32' ? 'sftp.exe' : 'sftp', args, {
    cwd: path.dirname(localFile), shell: false, windowsHide: true,
    stdio: ['pipe', 'ignore', 'ignore'], signal,
  });
  // Wait for close even on cancellation. The caller can then remove its
  // private staging directory without racing a still-open transfer.
  return new Promise((resolve, reject) => {
    let failed = false;
    child.on('error', () => { failed = true; });
    child.stdin.on('error', () => { failed = true; });
    child.once('close', code => {
      if (signal?.aborted) reject(signal.reason);
      else if (failed || code !== 0) reject(new Error('SFTP transfer failed'));
      else resolve();
    });
    child.stdin.end(line, 'utf8');
  });
}

function upload(host, localFile, remotePath, options) {
  return transfer(true, host, localFile, remotePath, options);
}

function download(host, remotePath, localFile, options) {
  return transfer(false, host, localFile, remotePath, options);
}

module.exports = { upload, download };
