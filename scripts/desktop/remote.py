"""Remote end of the SSH desktop connection. No install or listening TCP port."""

import base64
import concurrent.futures
import fcntl
import hashlib
import json
import os
from pathlib import Path
import pty
import re
import select
import shutil
import signal
import socket
import stat
import struct
import sys
import tempfile
import termios
import threading

WRITE = threading.Lock()


def send(kind, **kw):
    with WRITE:
        line = json.dumps(dict(type=kind, **kw), separators=(",", ":"))
        sys.stdout.write(line + "\n")
        sys.stdout.flush()


def resize(fd, size):
    rows = max(4, min(200, int(size["rows"])))
    cols = max(12, min(512, int(size["cols"])))
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))


def regular_hash(path):
    if not stat.S_ISREG(path.lstat().st_mode):
        raise ValueError()
    with path.open("rb") as stream:
        sha = hashlib.sha256()
        for block in iter(lambda: stream.read(1024 * 1024), b""):
            sha.update(block)
        return sha.hexdigest()


def filename(name):
    if not isinstance(name, str) or name in ("", ".", "..") or len(name.encode()) > 255:
        raise ValueError()
    if re.search(r'["/\\\x00-\x1f\x7f-\x9f\u202a-\u202e\u2066-\u2069]', name):
        raise ValueError()
    return name


class Transfers:
    def __init__(self, deliver, root):
        self.folder = root
        self.deliver = deliver
        self.pending = {}
        self.downloads = set()

    def drop(self, key):
        self.downloads.discard(key)
        pending = self.pending.pop(key, None)
        if pending:
            # Only our exclusive, randomly named staging directory.
            try:
                pending.unlink(missing_ok=True)
                pending.parent.rmdir()
            except OSError:
                pass

    def process(self, msg):
        key = msg.get("id", "")
        if not re.fullmatch("[a-f0-9]{32}", key):
            return
        kind = msg.get("type")
        try:
            if kind == "stage":
                if key in self.pending:
                    return
                target = self.folder / key / filename(msg["name"])
                self.folder.mkdir(mode=0o700, exist_ok=True)
                if self.folder.is_symlink() or self.folder.resolve() != self.folder:
                    raise ValueError()
                target.parent.mkdir(mode=0o700)
                self.pending[key] = target
                self.deliver("uploading", key)
                send("stage", id=key, path=str(target))
            elif kind == "finish":
                path, digest = self.pending[key], msg["sha"]
                if regular_hash(path) != digest:
                    raise ValueError()
                path.chmod(0o600)
                self.deliver("attached", key, str(path))
                del self.pending[key]
                send("finish", id=key)
            elif kind == "download":
                root = Path(msg["root"])
                where = Path(msg["value"])
                if not root.is_absolute() or where.is_absolute() or ".." in where.parts:
                    raise ValueError()
                src = root / where
                if src.resolve() != root.resolve() / where or not src.is_file():
                    raise ValueError()
                name = filename(src.name)
                self.downloads.add(key)
                # Read the selected workspace file in place. A concurrent change
                # causes the receiver's independent digest check to fail.
                send("download", id=key, name=name, path=str(src), sha=regular_hash(src))
            elif kind == "saved" and key in self.downloads:
                self.downloads.remove(key)
                self.deliver("saved", key)
            elif kind == "abort" and (key in self.pending or key in self.downloads):
                raise ValueError()
        except (KeyError, OSError, ValueError, TypeError, RuntimeError):
            self.drop(key)
            self.deliver("transfer-error", key)
            send("transfer-error", id=key)


def run(session, folder, size, working):
    with tempfile.TemporaryDirectory(prefix="ua-") as tmp, socket.socket(socket.AF_UNIX) as server:
        channel = str(Path(tmp) / "session.sock")
        server.bind(channel)
        server.listen(1)
        pid, terminal = pty.fork()
        if not pid:
            try:
                resize(0, size)
                os.environ.update(TERM="xterm-256color", COLORTERM="truecolor",
                                  UNREAL_DESKTOP_SOCKET=channel)
                if size.get("meter") is True:
                    os.environ["UE_AGENT_CARD_METER_WIDTH"] = "1"
                else:
                    os.environ.pop("UE_AGENT_CARD_METER_WIDTH", None)
                if working:
                    os.chdir(working)
                command = str(Path.home()/".local/bin/unreal")
                if not os.access(command, os.X_OK):
                    command = shutil.which("unreal") or command
                os.execv(command, [command, session])
            except OSError:
                os.write(2, b"Cannot start unreal. Check the workspace and installation.\r\n")
                os._exit(127)
        client = None
        stdin = sys.stdin.fileno()
        buf = {stdin: b""}

        delivery = threading.Lock()

        def deliver(kind, key, value=""):
            if client is None:
                raise OSError()
            with delivery:
                client.sendall((json.dumps(dict(type=kind, id=key, value=value)) + "\n").encode())

        queue = Transfers(deliver, folder)
        jobs = concurrent.futures.ThreadPoolExecutor(max_workers=1)
        try:
            while True:
                watch = [stdin, terminal, server if client is None else client]
                for fd in select.select(watch, [], [])[0]:
                    if fd is server:
                        client, _ = server.accept()
                        client.settimeout(3)
                        server.close()
                        buf[client] = b""
                        send("paired")
                        continue
                    if fd == terminal:
                        data = os.read(terminal, 16384)
                        if not data:
                            return
                        send("output", data=base64.b64encode(data).decode())
                        continue
                    data = client.recv(65536) if fd is client else os.read(stdin, 65536)
                    if not data:
                        return
                    buf[fd] += data
                    if len(buf[fd]) > 1048576:
                        return
                    while b"\n" in buf[fd]:
                        line, buf[fd] = buf[fd].split(b"\n", 1)
                        msg = json.loads(line)
                        kind = msg.get("type")
                        if fd is client:
                            if kind in ("url", "login", "login-end"):
                                send(kind, id=msg.get("id"), value=msg.get("value"))
                            elif kind == "download":
                                msg["id"] = os.urandom(16).hex()
                                jobs.submit(queue.process, msg)
                        elif kind == "input":
                            raw = base64.b64decode(msg["data"], validate=True)
                            while raw:
                                raw = raw[os.write(terminal, raw):]
                        elif kind == "resize":
                            resize(terminal, msg)
                        elif client is not None:
                            if kind in ("login-ready", "login-unavailable"):
                                deliver(kind, msg["id"])
                            elif kind in ("stage", "finish", "abort", "saved"):
                                jobs.submit(queue.process, msg)
        except (OSError, EOFError, ValueError):
            pass
        finally:
            os.close(terminal)
            jobs.shutdown(wait=True, cancel_futures=True)
            for key in list(queue.pending):
                queue.drop(key)
            if client:
                client.close()
            try:
                os.kill(pid, signal.SIGHUP)
            except ProcessLookupError:
                pass


if __name__ == "__main__":
    # The caller passes only a base64-encoded session and starting directory.
    settings = json.loads(base64.b64decode(sys.argv[1]))
    run(settings["session"], Path.home()/"drop", settings, settings.get("cwd"))
