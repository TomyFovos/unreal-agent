"""Run with python3 scripts/desktop/remote_test.py on a POSIX host."""

import base64
import hashlib
import json
import os
from pathlib import Path
import select
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

if os.name == "posix":
    if __package__:
        from . import remote
    else:
        import remote


KEY = "a1" * 16
NAME = "[確認] 資料 #42.zip"
DATA = b"test\x00\xff\n" * 64
SHA = hashlib.sha256(DATA).hexdigest()


@unittest.skipUnless(os.name == "posix", "remote SSH helper requires POSIX")
class TransferTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.folder = self.root / "drop"
        self.messages = []
        self.queue = remote.Transfers(lambda *args: self.messages.append(args), self.folder)
        capture = patch.object(remote, "send")
        self.send = capture.start()
        self.addCleanup(capture.stop)

    def process(self, kind, **args):
        self.queue.process(dict(type=kind, id=KEY, **args))

    def stage(self):
        self.process("stage", name=NAME)
        path = self.folder / KEY / NAME
        self.send.assert_called_with("stage", id=KEY, path=str(path))
        self.assertEqual(self.messages[-1], ("uploading", KEY))
        self.assertEqual(path.parent.stat().st_mode & 0o777, 0o700)
        return path

    def assert_failed(self):
        self.send.assert_called_with("transfer-error", id=KEY)
        self.assertEqual(self.messages[-1], ("transfer-error", KEY))
        self.assertNotIn(KEY, self.queue.pending)

    def test_only_finish_with_matching_hash_publishes_an_attachment(self):
        path = self.stage()
        path.write_bytes(DATA)
        self.process("stage", name="other")
        self.assertEqual(self.messages, [("uploading", KEY)])
        self.process("finish", sha=SHA)
        self.send.assert_called_with("finish", id=KEY)
        self.assertEqual(self.messages[-1], ("attached", KEY, str(path)))
        self.assertEqual(path.stat().st_mode & 0o777, 0o600)
        self.assertFalse(self.queue.pending)
        # Late cancellation and duplicate requests cannot remove completed files.
        self.process("abort")
        self.process("stage", name=NAME)
        self.assertEqual(path.read_bytes(), DATA)

    def test_abort_and_bad_digest_do_not_publish_or_leave_partial_files(self):
        for kind, args in [("abort", {}), ("finish", {}), ("finish", {"sha": "0" * 64})]:
            with self.subTest(kind=kind, args=args):
                path = self.stage()
                path.write_bytes(DATA)
                self.process(kind, **args)
                self.assert_failed()
                self.assertFalse(path.parent.exists())
        self.assertNotIn("attached", [event[0] for event in self.messages])

    def test_unsafe_names_and_links_do_not_change_existing_files(self):
        for name in ["x/y", "..", ".", "", "a\\b", 'a"b', "x\n", "\u202etxt", "長" * 86]:
            with self.subTest(name=name):
                self.process("stage", name=name)
                self.assert_failed()
        source = self.root / NAME
        source.write_bytes(DATA)
        path = self.stage()
        path.symlink_to(source)
        self.process("finish", sha=SHA)
        self.assert_failed()
        self.assertFalse(path.parent.exists())
        self.assertEqual(source.read_bytes(), DATA)

    def test_download_is_an_existing_file_inside_the_selected_workspace(self):
        workspace = self.root / "workspace"
        workspace.mkdir()
        src = workspace / NAME
        src.write_bytes(DATA)
        (self.root / "outside").write_bytes(DATA)
        (workspace / "link").symlink_to(self.root / "outside")
        for name in ["../outside", "link", str(src), ".", "missing"]:
            with self.subTest(name=name):
                self.process("download", root=str(workspace), value=name)
                self.assert_failed()
        self.process("download", root=str(workspace), value=NAME)
        self.send.assert_called_with("download", id=KEY, name=NAME, path=str(src), sha=SHA)
        self.process("saved")
        self.assertEqual(self.messages[-1], ("saved", KEY))
        self.assertEqual(src.read_bytes(), DATA)


# Replace only the child CLI. PTY, Unix socket and line framing are real.
FAKE_CLI = r'''
import json, os, pathlib, socket, sys, tty
tty.setraw(0)
assert sys.argv[1:] == ["desktop-test"]
assert os.get_terminal_size() == (80, 24)
assert pathlib.Path.cwd().name == "workspace"
sock = socket.socket(socket.AF_UNIX)
sock.settimeout(10)
sock.connect(os.environ["UNREAL_DESKTOP_SOCKET"])
reader = sock.makefile("rb")

def receive(kind):
    msg = json.loads(reader.readline())
    assert msg["type"] == kind, msg
    return msg

def send(kind, **args):
    sock.sendall((json.dumps(dict(type=kind, **args)) + "\n").encode())

send("url", value="https://example.invalid/pull/73")
send("login", id="login-id", value="codex")
assert receive("login-ready")["id"] == "login-id"
send("login-end", id="login-id")
send("download", root=os.getcwd(), value="report")
receive("saved")
key = receive("uploading")["id"]
file = receive("attached")
assert file["id"] == key
assert pathlib.Path(file["value"]).read_bytes() == b"content"
assert os.read(0, 1) == b"X"
assert os.get_terminal_size() == (120, 32)
os.write(1, b"ok")
while reader.readline():
    pass
'''


@unittest.skipUnless(os.name == "posix", "remote SSH helper requires POSIX")
class SessionTests(unittest.TestCase):
    def test_private_socket_and_pty_using_a_fake_cli(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            workspace = root / "workspace"
            workspace.mkdir()
            (workspace / "report").write_bytes(DATA)
            exe = root / "unreal"
            exe.write_text(f"#!{sys.executable} -I\n" + FAKE_CLI)
            exe.chmod(0o700)
            settings = dict(session="desktop-test", cwd=str(workspace), rows=24, cols=80)
            encoded = base64.b64encode(json.dumps(settings).encode()).decode()
            # Isolated HOME and PATH: never invoke an installed CLI or load credentials.
            env = dict(HOME=str(root), PATH=str(root), TMPDIR=str(root), LANG="C.UTF-8")
            with subprocess.Popen([sys.executable, "-I", str(Path(remote.__file__).resolve()), encoded],
                                  env=env, cwd=root, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=subprocess.PIPE, bufsize=0) as proc:
                def send(kind, **fields):
                    proc.stdin.write((json.dumps(dict(type=kind, **fields)) + "\n").encode())

                def receive(kind):
                    self.assertTrue(select.select([proc.stdout], [], [], 8)[0], kind)
                    line = proc.stdout.readline()
                    self.assertTrue(line, kind)
                    msg = json.loads(line)
                    self.assertEqual(msg["type"], kind, msg)
                    return msg

                try:
                    receive("paired")
                    self.assertEqual(receive("url")["value"], "https://example.invalid/pull/73")
                    self.assertEqual(receive("login")["value"], "codex")
                    send("login-ready", id="login-id")
                    receive("login-end")
                    request = receive("download")
                    self.assertRegex(request["id"], "^[a-f0-9]{32}$")
                    self.assertEqual(request["sha"], SHA)
                    send("saved", id=request["id"])
                    send("stage", id=KEY, name=NAME)
                    path = Path(receive("stage")["path"])
                    self.assertEqual(path, root / "drop" / KEY / NAME)
                    path.write_bytes(b"content")
                    send("finish", id=KEY, sha=hashlib.sha256(b"content").hexdigest())
                    receive("finish")
                    send("resize", rows=32, cols=120)
                    send("input", data=base64.b64encode(b"X").decode())
                    self.assertEqual(base64.b64decode(receive("output")["data"]), b"ok")
                    send("stage", id="f" * 32, name="partial")
                    partial = Path(receive("stage")["path"])
                    partial.write_bytes(b"incomplete")
                    proc.stdin.close()
                    self.assertEqual(proc.wait(timeout=5), 0)
                    self.assertFalse(partial.parent.exists())
                    self.assertEqual(path.read_bytes(), b"content")
                finally:
                    if proc.poll() is None:
                        proc.kill()
                        proc.wait()


if __name__ == "__main__":
    unittest.main()
