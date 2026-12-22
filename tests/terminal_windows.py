#!/usr/bin/env python3
"""Exercise Bucketport in a native Windows pseudoconsole with a real parent shell."""
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

from winpty import PtyProcess

vt = re.compile(r"\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07]*(?:\x07|\x1b\\)")


def until(proc, expected):
    text = ""
    while expected not in vt.sub("", text):
        try:
            text += proc.read(8192)
        except (TimeoutError, EOFError) as err:
            raise AssertionError((expected, text[-1024:])) from err
    return text


binary = str(Path(sys.argv[1]).resolve())
with tempfile.TemporaryDirectory() as work:
    env = dict(os.environ, XDG_CONFIG_HOME=work, XDG_STATE_HOME=work, PROMPT="bp-parent$G")
    csv = Path(work, "test.csv")
    csv.write_text("Access Key Id,Secret Access Key\nexample,example\n")
    subprocess.run([binary, "credential", "bind", "demo", "--file", csv], env=env, check=True)
    subprocess.run([binary, "profile", "add", "lab", "--region", "cn-east-4", "--root",
                    "obs://example/work/", "--home", "alice", "--credential", "demo"], env=env, check=True)
    proc = PtyProcess.spawn([env["COMSPEC"], "/d"], env=env)
    try:
        proc.fileobj.settimeout(15)
        until(proc, "bp-parent>")
        for end in ("exit\r", "quit\r", "\x04"):
            proc.write(f'"{binary}" --profile lab shell\r')
            welcome = vt.sub("", until(proc, "obs:/home/alice>"))
            for hint in ("local", "obs", "[bundle]", "fetch", "tar [-x]", "Ctrl+D"):
                assert hint in welcome, hint
            proc.write("help shell\r")
            assert "Ctrl+W" in vt.sub("", until(proc, "obs:/home/alice>"))
            proc.write("help du中文\x08\x08\r")
            assert "du --max-depth 1 ." in vt.sub("", until(proc, "obs:/home/alice>"))
            proc.write("help du extra\x17\r")
            assert "du --max-depth 1 ." in vt.sub("", until(proc, "obs:/home/alice>"))
            proc.write("help fetch\r")
            detail = vt.sub("", until(proc, "obs:/home/alice>"))
            assert "--url-stdin" in detail and "--sha256" in detail
            proc.write("help du\r")
            assert "du --max-depth 1 ." in vt.sub("", until(proc, "obs:/home/alice>"))
            proc.write("cd /ho\t\r")
            until(proc, "obs:/home>")
            proc.write(end)
            until(proc, "bp-parent>")
    finally:
        proc.close(force=True)
print("Native Windows console Tab, exit, quit, Ctrl+D and return to parent shell passed.")
