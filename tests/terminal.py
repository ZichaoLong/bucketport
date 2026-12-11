#!/usr/bin/env python3
"""Exercise interactive Tab, clean exits and piped output without a cloud account."""
import os
from pathlib import Path
import pty
import select
import subprocess
import sys
import tempfile
import termios
import time

binary = str(Path(sys.argv[1]).resolve())


def until(fd, expected):
    data = b""
    deadline = time.monotonic() + 8
    while expected not in data:
        if not select.select([fd], [], [], max(0, deadline - time.monotonic()))[0]:
            raise AssertionError((expected, data[-1024:]))
        data += os.read(fd, 4096)
    return data


with tempfile.TemporaryDirectory() as work:
    env = dict(os.environ, XDG_CONFIG_HOME=work, XDG_STATE_HOME=work)
    key = Path(work, "test.csv")
    key.write_text("Access Key Id,Secret Access Key\nexample,example\n")
    for args in (["credential", "bind", "demo", "--file", str(key)],
                 ["profile", "add", "lab", "--region", "cn-east-4", "--root",
                  "obs://example/work/", "--home", "alice", "--credential", "demo"]):
        subprocess.run([binary, *args], env=env, check=True)
    command = [binary, "--profile", "lab", "shell"]
    for end in (b"exit\r", b"quit\r", b"\x04"):
        master, slave = pty.openpty()
        try:
            saved = termios.tcgetattr(slave)
            with subprocess.Popen(command, env=env, stdin=slave, stdout=slave, stderr=slave) as child:
                welcome = until(master, b"lab:/home/alice> ")
                assert "上传下载目录需加 -r 参数".encode() in welcome
                os.write(master, b"help put\r")
                detail = until(master, b"lab:/home/alice> ")
                assert b"  put -r ./runs runs" in detail and b"bucketport put" not in detail
                os.write(master, b"pw\t\r")
                until(master, b"/home/alice\r\n")
                os.write(master, b"cd /ho\t\r")
                until(master, b"lab:/home> ")
                os.write(master, b"cd al\t\r")
                until(master, b"lab:/home/alice> ")
                os.write(master, end)
                assert child.wait(timeout=8) == 0
                tail = until(master, b"\r\n")
                assert tail.endswith(b"\r\n"), tail
                restored = termios.tcgetattr(slave)
                # BSD sets PENDIN when entering canonical mode to retype pending input.
                # It is transient kernel state, independent of the caller's terminal settings.
                for attrs in (saved, restored):
                    attrs[3] &= ~getattr(termios, "PENDIN", 0)
                assert restored == saved, (end, saved, restored)
        finally:
            os.close(slave)
            os.close(master)
    piped = subprocess.run(command, env=env, input=b"pwd --json\nquit\n", capture_output=True, check=True)
    assert piped.stdout == b'"/home/alice"\n' and not piped.stderr, piped
    for raw in (b"pwd --host unrelated --json\n", b"pwd --profile other --json\n", b"pwd \xff\n"):
        refused = subprocess.run(command, env=env, input=raw, capture_output=True)
        assert refused.returncode != 0 and not refused.stdout, raw
    master, slave = pty.openpty()
    try:
        with subprocess.Popen(command, env=env, stdin=slave, stdout=slave, stderr=slave) as child:
            until(master, b"lab:/home/alice> ")
            os.write(master, b"pwd \xff\r")
            until(master, b"UTF-8")
            assert child.wait(timeout=8) != 0
    finally:
        os.close(slave)
        os.close(master)
print("Tab, virtual directories, exit, quit, Ctrl+D, terminal restoration and piped JSON passed.")
