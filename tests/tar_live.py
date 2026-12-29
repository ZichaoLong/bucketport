"""Opt-in OBS integration. Give a CLI path and e.g. --profile system.
Uses one random prefix in the caller's own OBS home. Requires GNU tar, gzip, xz, zstd and bzip2.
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
    if len(sys.argv) < 2 or not all(shutil.which(x) for x in ("zstd", "tar", "xz", "gzip", "bzip2")):
        sys.exit(
            "usage: python3 tests/tar_live.py /path/to/bucketport [--profile PROFILE], requires GNU tar, gzip, xz, zstd, bzip2"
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

        mtime = 1_577_934_245_123_456_789
        original = "2020-01-02T03:04:05.123456789Z"

        def check(folder):
            assert (folder / "空目录").is_dir()
            assert (folder / "empty").read_bytes() == b""
            assert (folder / "nested" / "two words").read_bytes() == b"small"
            assert (folder / "large").read_bytes() == payload
            for name in ("large", "empty", "nested/two words"):
                assert (folder / name).stat().st_mtime_ns == mtime, name

        source = root / "data"
        source.mkdir()
        (source / "空目录").mkdir()
        (source / "nested").mkdir()
        (source / "nested" / "two words").write_bytes(b"small")
        (source / "empty").touch()
        payload = bytes(range(256)) * 5001 + b"end"
        (source / "large").write_bytes(payload)
        for name in ("large", "empty", "nested/two words"):
            os.utime(source / name, ns=(mtime, mtime))
        formats = [("tar", "-cf"), ("tar.zst", "--zstd"), ("tar.gz", "-czf"),
                   ("tar.xz", "-cJf"), ("tar.bz2", "-cjf")]
        targets = []
        probe = subprocess.run([*cli, "du", remote, "--json"], capture_output=True, timeout=60)
        assert probe.returncode and json.loads(probe.stderr)["error"]["code"] == "not_found"
        try:
            for suffix, flag in formats:
                tar = remote + "/example." + suffix
                pack = ("tar", "-caf", tar, "-C", "local:./data", ".")
                dry = run(*pack, "--dry-run")
                assert dry["files"] == 3 and dry["bytes"] == len(payload) + 5
                assert ("tar_bytes" in dry) == (suffix == "tar")
                run("stat", tar, reject=True)
                out = run(*pack)
                assert dry["tar_stream_bytes"] == out["tar_stream_bytes"]
                assert out["uploaded_bytes"] == out["tar_bytes"]
                run(*pack, reject=True)
                folder = "restored-" + suffix
                dest = "local:./" + folder
                dry = run("tar", "-xf", tar, "-C", dest, "--dry-run")
                assert dry["files"] == 3 and not (root / folder).exists()
                result = run("tar", "--extract", "--file", tar, "-C", dest)
                assert result["sha256"] == out["sha256"]
                assert result["downloaded_bytes"] == out["tar_bytes"]
                check(root / folder)
                run("tar", "-xf", tar, "-C", dest, reject=True)
                plain = remote + "/plain-" + suffix
                run("tar", "-xf", tar, "-C", plain)
                rows = run("ls", plain, "--time", "both")["entries"]
                assert all(x["mtime"] == original and x["modified"] != original
                           for x in rows if not x.get("directory"))
                assert run("stat", plain + "/nested/two words")["mtime"] == original
                local = "again." + suffix
                pack = ("tar", "-caf", "local:./" + local, "-C", plain, ".")
                run(*pack, "--dry-run")
                download = run(*pack)
                raw = (root / local).read_bytes()
                assert hashlib.sha256(raw).hexdigest() == download["sha256"]
                assert subprocess.check_output(["tar", "-xOf", local, "large"], cwd=work) == payload
                extracted = root / ("gnu-" + suffix)
                extracted.mkdir()
                subprocess.run(["tar", "-xf", local, "-C", str(extracted)], cwd=work, check=True)
                check(extracted)
                targets.append(local)
                pack = ("tar", "-caf", remote + "/" + local, "-C", plain, ".")
                run(*pack, "--dry-run")
                cloud = run(*pack)
                assert run("cat", remote + "/" + local, raw=True) == raw
                assert cloud["tar_bytes"] == len(raw) == cloud["uploaded_bytes"]
                flags = [flag, "-cf"] if flag == "--zstd" else [flag]
                assert run("tar", *flags, "-", "-C", plain, ".", raw=True) == raw
                unix = "unix." + suffix
                subprocess.run(["tar", "--format=pax", "-caf", unix, "-C", "data", "."], cwd=work, check=True)
                unpack = remote + "/unix-" + suffix
                run("tar", "-xf", "local:" + unix, "-C", unpack)
                assert run("cat", unpack + "/large", raw=True) == payload
                assert run("stat", unpack + "/large")["mtime"] == original
                assert run("stat", unpack + "/empty")["mtime"] == original
                print(suffix, "six directions, GNU tar, stdout, dry-run, checksums and conflicts OK",
                      out["bytes"], "->", out["tar_bytes"], flush=True)
            run("tar", "-caf", remote + "/root.tgz", "local:data")
            run("tar", "-xf", remote + "/root.tgz", "-C", "local:./nested-root")
            check(root / "nested-root/data")
            # Stop only our own subprocess, after at least one object is visible.
            # Small members avoid killing a request as it creates a multipart ID.
            if sys.platform == "linux":
                resumed = remote + "/resumed"
                args = ["tar", "-xf", "local:many.tar", "-C", resumed, "--jobs", "1"]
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
            run("tar", "-xf", "local:bad.tar", "-C", remote + "/reject", reject=True)
            run("du", remote + "/reject", reject=True)
            bad = (root / "unix.tar").read_bytes()
            (root / "truncated.tar").write_bytes(bad[:-1] + b"X")
            run("tar", "-xf", "local:truncated.tar", "-C", remote + "/partial", reject=True)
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
            base = run("pwd")["obs"] + "/" + prefix + "/"
            folders = [remote]
            for name in targets:
                key = hashlib.sha256(json.dumps([base + name], ensure_ascii=False).encode()).hexdigest()
                folders.append("obs:.bucketport-packs/" + key)
            for folder in folders:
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
