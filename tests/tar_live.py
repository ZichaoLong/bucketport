"""Opt-in OBS integration. Give a CLI path and e.g. --profile system.
Uses one random prefix in the caller's own OBS home. Requires zstd and tar.
"""

import hashlib
import io
import json
import os
import shutil
import subprocess
import sys
import tarfile
import tempfile
import time
import uuid
from pathlib import Path


def main():
    if len(sys.argv) < 2 or not shutil.which("zstd") or not shutil.which("tar"):
        sys.exit(
            "usage: python3 tests/tar_live.py /path/to/bucketport [--profile PROFILE], requires zstd, tar"
        )
    cli = [str(Path(sys.argv[1]).resolve()), *sys.argv[2:]]
    prefix = "bp-tar-check-" + uuid.uuid4().hex
    remote = "obs:" + prefix
    print("Private test prefix", remote, flush=True)
    with tempfile.TemporaryDirectory(prefix="bp-tar-check-") as work:
        root = Path(work)

        def run(*cmd, reject=False, raw=False):
            p = subprocess.run(
                [*cli, *cmd, *([] if raw else ["--json"])],
                cwd=work,
                capture_output=True,
                check=False,
                timeout=180,
            )
            if bool(p.returncode) != reject:
                raise RuntimeError((cmd, p.returncode, p.stdout[:450], p.stderr[:450]))
            if reject:
                return
            return p.stdout if raw else json.loads(p.stdout)

        def pending():
            return [j for j in run("pending") if prefix in j.get("target", "")]

        def check(folder):
            assert (folder / "空目录").is_dir()
            assert (folder / "empty").read_bytes() == b""
            assert (folder / "nested" / "two words").read_bytes() == b"small"
            assert (folder / "large").read_bytes() == payload

        source = root / "data"
        source.mkdir()
        (source / "空目录").mkdir()
        (source / "nested").mkdir()
        (source / "nested" / "two words").write_bytes(b"small")
        (source / "empty").touch()
        payload = bytes(range(256)) * 70001 + b"end"
        (source / "large").write_bytes(payload)
        tar = remote + "/example.tar"
        run("du", remote, reject=True)
        try:
            dry = run("tar", "local:./data", tar, "--dry-run")
            assert dry["files"] == 3 and dry["bytes"] == len(payload) + 5
            run("stat", tar, reject=True)
            out = run("tar", "local:./data", tar)
            assert dry["tar_bytes"] == out["tar_bytes"]
            run("tar", "local:./data", tar, reject=True)
            print("local -> OBS pack, dry run and conflicts OK", flush=True)
            dest = "local:./restored-" + prefix
            dry = run("tar", "-x", tar, dest, "--dry-run")
            assert dry["files"] == 3 and not (root / ("restored-" + prefix)).exists()
            result = run("tar", "--extract", tar, dest)
            assert result["sha256"] == out["sha256"]
            check(root / ("restored-" + prefix))
            run("tar", "-x", tar, dest, reject=True)
            run("tar", "-x", tar, remote + "/plain")
            print("OBS -> local and OBS -> OBS extract OK", flush=True)
            run("tar", remote + "/plain", "local:./again.tar", "--dry-run")
            run("tar", remote + "/plain", "local:./again.tar")
            with tarfile.open(root / "again.tar") as archive:
                assert archive.extractfile("large").read() == payload
            run("tar", remote + "/plain", remote + "/again.tar", "--dry-run")
            run("tar", remote + "/plain", remote + "/again.tar")
            stream = run("tar", remote + "/plain", "--stdout", raw=True)
            with tarfile.open(fileobj=io.BytesIO(stream)) as archive:
                assert archive.extractfile("nested/two words").read() == b"small"
            print("OBS -> local, OBS -> OBS and stdout pack OK", flush=True)
            subprocess.run(["tar", "-cf", "unix.tar", "-C", "data", "."], cwd=work, check=True)
            subprocess.run(["zstd", "-q", "unix.tar"], cwd=work, check=True)
            run("tar", "-x", "local:unix.tar", remote + "/unix")
            run("tar", "-x", "local:unix.tar.zst", remote + "/zst")
            run("cp", "local:unix.tar.zst", remote + "/unix.tar.zst")
            run("tar", "-x", remote + "/unix.tar.zst", "local:./zstd-" + prefix)
            check(root / ("zstd-" + prefix))
            assert run("cat", remote + "/zst/large", raw=True) == payload
            assert run("cat", remote + "/unix/nested/two words", raw=True) == b"small"
            print("GNU tar and zstd, both directions, data verified OK", flush=True)
            # Stop only our own subprocess, after at least one object is visible.
            # Small members avoid killing a request as it creates a multipart ID.
            if sys.platform == "linux":
                resumed = remote + "/resumed"
                args = ["tar", "-x", "local:many.tar", resumed, "--jobs", "1"]
                with tarfile.open(root / "many.tar", "w") as a:
                    for n in range(96):
                        h = tarfile.TarInfo(f"file{n:03d}")
                        h.size = 3
                        a.addfile(h, io.BytesIO(b"abc"))
                with subprocess.Popen(
                    [*cli, *args],
                    cwd=work,
                    stdout=subprocess.DEVNULL,
                    env=dict(os.environ, BUCKETPORT_BUNDLE_TMPDIR=work),
                ) as child:
                    try:
                        deadline = time.monotonic() + 60
                        while child.poll() is None and time.monotonic() < deadline:
                            time.sleep(0.15)
                            live = pending()
                            if not live or not live[0]["busy"] or not live[0].get("progress"):
                                continue
                            if (
                                subprocess.run(
                                    [*cli, "stat", resumed + "/file000"],
                                    cwd=work,
                                    stdout=subprocess.DEVNULL,
                                    stderr=subprocess.DEVNULL,
                                    timeout=15,
                                    check=False,
                                ).returncode
                                == 0
                            ):
                                print("Live progress", live[0]["progress"], flush=True)
                                break
                        else:
                            raise RuntimeError("no live progress before timeout or completion")
                    finally:
                        if child.poll() is None:
                            child.terminate()
                        child.wait(timeout=10)
                result = run(*args)
                assert 0 < result["reused_files"] < 96 and result["files"] == 96, result
                assert run("cat", resumed + "/file095", raw=True) == b"abc"
                print("Interrupted extraction resumed, reused", result["reused_files"], flush=True)
            with tarfile.open(root / "bad.tar", "w") as a:
                a.addfile(tarfile.TarInfo("../outside"))
            run("tar", "-x", "local:bad.tar", remote + "/reject", reject=True)
            run("du", remote + "/reject", reject=True)
            bad = (root / "unix.tar").read_bytes()
            (root / "truncated.tar").write_bytes(bad[:-1] + b"X")
            run("tar", "-x", "local:truncated.tar", remote + "/partial", reject=True)
            tasks = pending()
            assert len(tasks) == 1 and tasks[0]["kind"] == "tar-extract", tasks
            run("pending", "discard", tasks[0]["id"])
            assert not pending()
            print("unsafe path, bad tail and pending discard OK", flush=True)
        finally:
            for task in pending():
                if not task.get("busy"):
                    run("pending", "discard", task["id"])
            # OBS directory exports leave two receipts under the caller's
            # private pack area. Address only this invocation's target hash.
            target = run("pwd")["obs"] + "/" + prefix + "/again.tar"
            key = hashlib.sha256(json.dumps([target], ensure_ascii=False).encode()).hexdigest()
            for folder in (remote, "obs:.bucketport-packs/" + key):
                found = subprocess.run(
                    [*cli, "du", folder, "--json"],
                    cwd=work,
                    capture_output=True,
                    timeout=60,
                    check=False,
                )
                if found.returncode == 0:
                    run("rm", "-r", folder)
                elif json.loads(found.stderr)["error"]["code"] != "not_found":
                    raise RuntimeError(found.stderr[:450])
                run("du", folder, reject=True)
            print("Private prefix and pack receipts removed", flush=True)


if __name__ == "__main__":
    main()
