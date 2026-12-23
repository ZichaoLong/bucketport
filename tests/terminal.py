#!/usr/bin/env python3
"""Exercise interactive Tab, clean exits and piped output without a cloud account."""
import fcntl
import json
import os
from pathlib import Path
import pty
import select
import signal
import struct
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


def edit_checks(fd, prompt, work):
    def send(data):
        os.write(fd, data.encode())

    def submit(keys, expected):
        send(keys + "\r")
        out = until(fd, b"\x1b[?2004h" + prompt)
        assert expected in out, out[-400:]

    # Compare submitted text, not just echo. A deleted wide character must
    # disappear even before Enter or a full-screen repaint.
    submit("help shell", b"Ctrl+W")
    send("中文")
    until(fd, "中文".encode())
    send("\x7f")
    until(fd, b"\r\x1b[19C\x1b[J")
    send("\x7f")
    until(fd, b"\r\x1b[17C\x1b[J")
    submit("pwd --json", b'"/home/alice"')
    for keys in ("pwd中文\x08\x7f", "pw👩‍💻d\x02\x7f", "pwd界\x02\x04",
                 "pwd e\u0301\x7f", "pwd\x04", "pwd old\x17", "pwd\x15\x19",
                 "pwd\x1b[H\x1b[F", "pd\x1b[Dw", "pwd\x1b[1;5D\x0b\x19",
                 "pwd\x7f\x1f", "pwd\x1b[1;3D\x1bd\x19", "pwd\x0c",
                 "\x1b[200~pwd\x1b[201~", "\x12pwd"):
        submit(keys, b"/home/alice\r\n")
    send("mkdir local:abandoned\x03")
    until(fd, prompt)
    assert not Path(work, "abandoned").exists()
    send("\x03")
    until(fd, prompt)
    send("\x1b[200~mkdir local:abandoned\npwd\x1b[201~")
    submit("pwd", b"/home/alice\r\n")
    assert not Path(work, "abandoned").exists()
    for cancel in ("\x03", "\x04"):
        send("fetch --url-stdin obs:cancel\r")
        until(fd, "不回显".encode())
        send("hidden-value" + cancel)
        assert b"hidden-value" not in until(fd, prompt)
        send("\x10")
        until(fd, b"fetch --url-stdin obs:cancel")
        send("\x03")
        until(fd, prompt)
    # Exercise Tab in a CJK path and both narrow and wide redraws.
    Path(work, "训练数据").mkdir()
    send("cd local:训练\t\r")
    assert "训练数据".encode() in until(fd, prompt)
    submit("cd local:..", b"/home/alice")
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", 16, 27, 0, 0))
    until(fd, prompt)
    send("cp local:./训练数据/模型-v2.pt obs:备份/实验一/模型.pt")
    until(fd, ".pt".encode())
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", 24, 120, 0, 0))
    until(fd, "模型.pt".encode())
    send("\x03")
    until(fd, prompt)
    submit("pwd", b"/home/alice\r\n")


with tempfile.TemporaryDirectory() as work:
    env = dict(os.environ, XDG_CONFIG_HOME=work, XDG_STATE_HOME=work)
    key = Path(work, "test.csv")
    key.write_text("Access Key Id,Secret Access Key\nexample,example\n")
    for args in (["credential", "bind", "demo", "--file", str(key)],
                 ["profile", "add", "lab", "--region", "cn-east-4", "--root",
                  "obs://example/work/", "--home", "alice", "--credential", "demo"]):
        subprocess.run([binary, *args], env=env, check=True)
    command = [binary, "--profile", "lab", "shell"]
    subprocess.run([binary, "config", "default", "--profile", "lab"], env=env, check=True)
    for start, end in [(command, b"exit\r"), (command[:-1], b"quit\r"), ([binary], b"\x04")]:
        master, slave = pty.openpty()
        try:
            saved = termios.tcgetattr(slave)
            with subprocess.Popen(start, cwd=work, env=env, stdin=slave, stdout=slave, stderr=slave) as child:
                welcome = until(master, b"obs:/home/alice> ")
                for hint in ("cleanup", "local", "obs", "[bundle]", "cp local:文件", "cp obs:文件", "fetch 链接"):
                    assert hint.encode() in welcome, hint
                os.write(master, b"help\r")
                for page in (welcome, until(master, b"obs:/home/alice> ")):
                    assert b"pending" not in page and b"Ctrl+D" in page and b"help bundle" in page
                    positions = [page.index(k) for k in (b"cp   mv   rm   mkdir", b"sync local:",
                                                         b"fetch ", b"link obs:", b"tar [-x]")]
                    assert positions == sorted(positions), page
                    hints = [s for s in page.splitlines() if s.lstrip().startswith(b"tar ")]
                    assert len(hints) == 1 and "本地 ↔ OBS 和 OBS 内操作".encode() in hints[0], page
                if start == command:
                    prompt = b"obs:/home/alice> "
                    try:
                        edit_checks(master, prompt, work)
                    except BaseException:
                        child.terminate()
                        raise
                    os.write(master, b"cleanup --dry-run\r")
                    preview = until(master, prompt)
                    assert "未执行清理".encode() in preview and b"[y/N]" not in preview
                    os.write(master, b"help cleanup\r")
                    assert b"--include-imports" in until(master, prompt)
                    target = Path(work, "test-entries")
                    os.write(master, b"mkdir local:test-entries\r")
                    until(master, prompt)
                    (target/"keep").write_text("unchanged")
                    os.write(master, b"rm -r local:test-entries --dry-run\r")
                    preview = until(master, prompt)
                    assert b"[y/N]" not in preview and "预演删除".encode() in preview
                    for answer in (b"\r", b"n\r", b"yes\r"):
                        os.write(master, b"rm -r local:test-entries\r")
                        confirm = until(master, b"[y/N]")
                        assert b"local:/" in confirm and b"test-entries" in confirm, confirm
                        os.write(master, answer)
                        until(master, prompt)
                        assert (target/"keep").read_text()=="unchanged"
                    os.write(master, b"rm -r local:test-entries\r")
                    until(master, b"[y/N]")
                    target.rename(Path(work, "old"))
                    target.mkdir()
                    (target/"keep").write_text("replacement")
                    os.write(master, b"y\r")
                    until(master, prompt)
                    assert (target/"keep").read_text()=="replacement"
                    assert Path(work, "old", "keep").read_text()=="unchanged"
                    os.write(master, b"rm -r local:test-entries\r")
                    until(master, b"[y/N]")
                    os.write(master, b"y\r")
                    until(master, prompt)
                    assert not target.exists()
                    os.write(master, b"rm -r local:old --json\r")
                    reply = until(master, prompt)
                    assert not Path(work, "old").exists() and b"[y/N]" not in reply
                os.write(master, b"fet\t--url-stdin obs:file\r")
                until(master, "不回显".encode())
                os.write(master, b"http://invalid/?token=hidden-value\r")
                reply = until(master, b"obs:/home/alice> ")
                assert b"hidden-value" not in reply and b"HTTPS" in reply, reply
                os.write(master, b"help fetch\r")
                help_text = until(master, b"obs:/home/alice> ")
                assert b"--sha256" in help_text and b"--abort" in help_text
                os.write(master, b"help du\r")
                assert b"du --max-depth 1 ." in until(master, b"obs:/home/alice> ")
                os.write(master, b"help tar\r")
                tar_help = until(master, b"obs:/home/alice> ")
                assert b"exports/images.tar" in tar_help and b"tar -x" in tar_help and b".tar.zst" in tar_help
                os.write(master, b"help link\r")
                assert b"link /public/datasets/sample.tar" in until(master, b"obs:/home/alice> ")
                os.write(master, b"help cp\r")
                detail = until(master, b"obs:/home/alice> ")
                assert b"  cp local:./notes.txt obs:notes.txt" in detail and b"bucketport cp" not in detail
                os.write(master, b"pw\t\r")
                until(master, b"/home/alice\r\n")
                os.write(master, b"cd /ho\t\r")
                until(master, b"obs:/home> ")
                os.write(master, b"cd al\t\r")
                until(master, b"obs:/home/alice> ")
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
    for keypress in (b"\x03", b"\x04"):
        guarded = Path(work, "keep-" + keypress.hex())
        guarded.mkdir()
        master, slave = pty.openpty()
        try:
            with subprocess.Popen(command, cwd=work, env=env, stdin=slave, stdout=slave, stderr=slave) as child:
                until(master, b"obs:/home/alice> ")
                os.write(master, ("rm -r local:" + guarded.name + "\r").encode())
                until(master, b"[y/N]")
                os.write(master, keypress)
                cancelled = until(master, b"obs:/home/alice> ")
                assert "已取消删除".encode() in cancelled
                os.write(master, b"pwd --json\r")
                assert b'"/home/alice"' in until(master, b"obs:/home/alice> ")
                os.write(master, b"\x04")
                assert child.wait(timeout=8) == 0
                assert guarded.is_dir()
        finally:
            os.close(slave)
            os.close(master)
    no_shell = subprocess.run([binary], env=env, input=b"pwd --json\n", capture_output=True, check=True)
    assert b"bucketport help" in no_shell.stdout and b"/home/alice" not in no_shell.stdout
    piped = subprocess.run(command, env=env, input=b"pwd --json\nquit\n", capture_output=True, check=True)
    assert json.loads(piped.stdout)["obs"] == "/home/alice" and not piped.stderr, piped
    batch = subprocess.run(command, env=env, cwd=work, capture_output=True, check=True,
                           input=b"mkdir local:batch --json\nrm -r local:batch --json\npwd --json\nexit\n")
    results = [json.loads(row) for row in batch.stdout.splitlines()]
    assert len(results) == 3 and results[1]["removed"] == 1 and not batch.stderr, batch
    for raw in (b"pwd --host unrelated --json\n", b"pwd --profile other --json\n", b"pwd \xff\n"):
        refused = subprocess.run(command, env=env, input=raw, capture_output=True)
        assert refused.returncode != 0 and not refused.stdout, raw
        if b"--json" in raw:
            assert json.loads(refused.stderr)["error"]["code"] == "error", refused
    master, slave = pty.openpty()
    try:
        with subprocess.Popen(command, env=env, stdin=slave, stdout=slave, stderr=slave) as child:
            until(master, b"obs:/home/alice> ")
            os.write(master, b"pwd \xff\r")
            until(master, b"UTF-8")
            assert child.wait(timeout=8) != 0
    finally:
        os.close(slave)
        os.close(master)
    # A foreground Ctrl+C also reaches the SSH process. Make the interrupted
    # LIST deterministic and require a working control connection afterwards.
    ssh = Path(work, "ssh")
    ssh.write_text("""#!/usr/bin/env python3
import json, signal, sys, time
signal.signal(signal.SIGINT, signal.SIG_DFL)
for line in sys.stdin:
    req = json.loads(line)
    if req["op"] == "hello":
        answer = {"hello": {"protocol": 4, "home": "/home/alice", "realm": "test", "site": True, "directory_usage": True}}
    elif req["op"] == "du":
        if req.get("path", "").endswith("/disconnect"):
            sys.exit(0)
        time.sleep(8)
        answer = {"usage": {"bytes": 1, "objects": 1}}
    elif req["op"] == "stat":
        answer = {"error": {"code": "not_found", "message": "no marker"}}
    else:
        answer = {"page": {"entries": [{"name": "public", "directory": True}]}}
    print(json.dumps(dict(answer, seq=req["seq"])), flush=True)
""")
    ssh.chmod(0o700)
    pid, master = pty.fork()
    if pid == 0:
        os.execve(binary, [binary, "--host", "fixture", "shell"], dict(env, PATH=work+os.pathsep+env["PATH"]))
    try:
        prompt = b"obs:/home/alice> "
        until(master, prompt)
        # A foreground interrupt can kill OpenSSH before the parent observes
        # SIGINT. Model EOF alone too, so both notification orders are tested.
        os.write(master, b"du disconnect\r")
        text = until(master, prompt)
        assert "中断".encode() in text, text
        os.write(master, b"du\r")
        until(master, "正在统计 OBS 目录".encode())
        os.write(master, b"\x03")
        text = until(master, prompt)
        assert "中断".encode() in text, text
        os.write(master, b"ls / --json\r")
        assert b'"entries":[' in until(master, prompt)
        os.write(master, b"exit\r")
        _, status = os.waitpid(pid, 0)
        pid = 0
        assert os.waitstatus_to_exitcode(status) == 0
    finally:
        if pid:
            try:
                os.kill(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            os.waitpid(pid, 0)
        os.close(master)
print("Unicode edits, history, resize, shell help, Tab, Ctrl+C recovery, clean exits, terminal restoration and piped JSON passed.")
