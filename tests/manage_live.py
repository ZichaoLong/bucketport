"""Opt-in smoke test for interactive and scripted deletion. Uses only a
fresh, disposable local directory and random prefix in the caller's OBS home.
Usage on Linux or macOS: python3 tests/manage_live.py ./bucketport --profile system
"""

import json
import os
import pty
import select
import subprocess as sp
import sys
import tempfile
import time
import uuid
from pathlib import Path


def main():
    if len(sys.argv) < 2:
        sys.exit("give a CLI path and optional --profile NAME or --host ALIAS")
    cli = [str(Path(sys.argv[1]).resolve()), *sys.argv[2:]]
    name = "bp-manage-" + uuid.uuid4().hex
    remote = "obs:" + name
    print("Private test prefix", remote, flush=True)
    with tempfile.TemporaryDirectory(prefix="bp-manage-") as work:
        root = Path(work)

        def run(*cmd, reject=False):
            status = sp.run(
                [*cli, *cmd, "--json"], cwd=root, timeout=140, capture_output=True, check=False
            )
            if bool(status.returncode) != reject:
                raise RuntimeError(cmd, status.returncode, status.stdout[:250], status.stderr[:250])
            return json.loads(status.stderr if reject else status.stdout)

        def missing(p):
            assert run("stat", p, reject=True)["error"]["code"] == "not_found"

        home = run("pwd")["obs"]
        assert home.startswith("/home/"), home
        missing(remote)
        anchor = root / name
        run("mkdir", "local:" + name)
        assert anchor.is_dir()
        run("rmdir", "local:" + name)
        assert not anchor.exists()
        print("local changes confined to the calling machine", flush=True)
        run("mkdir", name)
        try:
            run("mkdir", remote + "/empty")
            run("rmdir", remote, reject=True)
            run("rmdir", remote + "/empty")
            missing(remote + "/empty")
            anchor.mkdir()
            (anchor / "note").write_bytes(b"alice")
            run("cp", "local:" + name + "/note", remote + "/flat/note")
            # A bare name must keep meaning OBS even after a local cd.
            shell_input = (
                f"cd local:{name} --json\nrm -r {name}/flat --dry-run --json\npwd --json\nexit\n"
            )
            out = sp.run(
                [*cli, "shell"],
                cwd=root,
                input=shell_input.encode(),
                capture_output=True,
                check=True,
                timeout=90,
            )
            rows = [json.loads(i) for i in out.stdout.splitlines()]
            assert rows[1]["remove"] == f"obs:{home}/{name}/flat" and rows[1]["bytes"] == 5
            assert Path(rows[-1]["local"]).samefile(anchor) and rows[-1]["obs"] == home
            bundle = remote + "/set"
            run("bundle", "create", "local:" + name, bundle, "--shard-mib", "1")
            assert run("rm", "-r", bundle, "--dry-run")["bundle"]
            run("rm", bundle + "/note", reject=True)
            run("rm", "-r", remote, reject=True)
            assert run("stat", remote + "/flat/note")["size"] == 5
            print("OBS default cwd, mkdir, rmdir, preview and bundle protection OK", flush=True)
            prompt = (f"obs:{home}> ").encode()
            master, slave = pty.openpty()

            def until(marker):
                data = b""
                deadline = time.monotonic() + 45
                while marker not in data:
                    assert select.select([master], [], [], max(0, deadline - time.monotonic()))[
                        0
                    ], (marker, data[-350:])
                    data += os.read(master, 65536)
                return data

            try:
                with sp.Popen(
                    [*cli, "shell"], cwd=root, stdin=slave, stdout=slave, stderr=slave
                ) as child:
                    try:
                        until(prompt)
                        for leaf in ("flat", "set"):
                            dest = remote + "/" + leaf
                            for reply in ("n", "y"):
                                os.write(master, ("rm -r " + dest + "\r").encode())
                                screen = until(b"[y/N]")
                                assert (f"obs:{home}/{name}/" + leaf).encode() in screen, screen[
                                    -220:
                                ]
                                os.write(master, (reply + "\r").encode())
                                response = until(prompt)
                                if reply == "n":
                                    assert "已取消删除".encode() in response
                                    assert run("stat", dest + "/note")["size"] == 5
                                else:
                                    assert "已删除".encode() in response
                                    missing(dest)
                        os.write(master, b"exit\r")
                        assert child.wait(timeout=10) == 0
                    finally:
                        if child.poll() is None:
                            child.terminate()
            finally:
                os.close(master)
                os.close(slave)
            assert (anchor / "note").read_bytes() == b"alice"
            print(
                "OBS directory and bundle confirmations, cancellation and scoped deletion OK",
                flush=True,
            )
        finally:
            # Remove only this test's whole bundle if it was not removed above.
            if any(item["name"] == "set" for item in run("ls", remote)["entries"]):
                run("rm", "-r", remote + "/set")
            run("rm", "-r", remote)
            missing(remote)
            print("Private test prefix removed", flush=True)


if __name__ == "__main__":
    main()
