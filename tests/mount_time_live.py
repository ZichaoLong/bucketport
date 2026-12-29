"""Opt-in FUSE checks. Use a disposable prefix inside the selected personal OBS space."""
import argparse
import calendar
import json
import os
from pathlib import Path
import subprocess as sp
import tempfile
import time
import uuid


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("binary", type=Path)
    parser.add_argument("--profile", required=True)
    parser.add_argument("--baseline", type=Path, help="v7.1.0 binary")
    parser.add_argument("--count", type=int, default=32, choices=[32, 1000])
    parser.add_argument("--full-home", action="store_true", help="use bubblewrap for a reader with an isolated full HOME")
    args = parser.parse_args()
    prefix = "obs:mount-time-" + uuid.uuid4().hex
    print("Private test prefix", prefix, flush=True)
    cli = [str(args.binary.resolve()), "--profile", args.profile]
    stamp = 1_577_934_245_123_456_789
    count = args.count

    def request(command, *args):
        p = sp.run([*command, *args, "--json"], capture_output=True, timeout=360)
        if p.returncode:
            raise RuntimeError((args, p.returncode, p.stderr[:400]))
        return json.loads(p.stdout)

    def verify(client, mode, work, src):
        current = mode != "baseline"
        original = mode in ("original", "baseline")
        mp = work / mode
        mp.mkdir()

        def run(*a):
            return request(client, *a)

        def measure(label, operation):
            before = run("prefetch", prefix)["cache"]
            start = time.monotonic()
            operation()
            ms = (time.monotonic() - start) * 1000
            after = run("prefetch", prefix)["cache"]
            keys = ("metadata_requests", "metadata_hits", "data_gets", "head_requests", "list_requests")
            diff = {k: after[k] - before[k] for k in keys}
            print(mode, label, round(ms, 2), "ms", diff, flush=True)
            return diff

        def expected(name):
            info = run("stat", prefix + "/" + name)
            if original:
                return (src / name).stat().st_mtime_ns
            return calendar.timegm(time.strptime(info["modified"], "%Y-%m-%dT%H:%M:%SZ")) * 10**9

        first_time, second_time = expected("000"), expected("001")
        options = ["--time", mode] if mode in ("original", "obs") else []
        mount = ["mount", prefix, str(mp), "--cache-mib", "16", *options]
        if mode == "original":
            start = sp.run([*client, *mount], check=True, capture_output=True, timeout=120)
        else:
            record = run(*mount)[0]
        try:
            if current:
                selected = "original" if original else "obs"
                if original:
                    assert start.stderr.count(b"HEAD") == 1 and b"original" in start.stdout
                else:
                    assert record["time"] == selected
                assert next(m for m in run("mount") if m["dir"] == str(mp))["time"] == selected
                assert run("prefetch", prefix)["time"] == selected

            def names():
                assert len(os.listdir(mp)) == count

            def details():
                sp.check_output(["ls", "-ln", mp], timeout=300)

            diff = measure("readdir", names)
            # A directory marker can push the last object onto another page.
            # Allow for constant-cost directory probes by the host.
            assert diff["head_requests"] <= 2 and diff["list_requests"] <= 4 and not diff["data_gets"], diff
            cold = measure("ls -ln cold", details)
            warm = measure("ls -ln repeat", details)
            assert not cold["data_gets"] and not warm["data_gets"]
            if original:
                assert cold["head_requests"] >= count, cold
            else:
                assert cold["head_requests"] <= 2 and warm["head_requests"] <= 2, (cold, warm)
            f = mp / "000"

            def read():
                assert f.stat().st_mtime_ns == first_time
                assert f.read_bytes() == b"original"

            initial = measure("stat and read", read)
            repeat = measure("repeat stat and read", read)
            assert initial["data_gets"] == 1 and (original or initial["head_requests"] == 1), initial
            assert not repeat["data_gets"] and not repeat["head_requests"], repeat
            for proc in Path("/proc").glob("[0-9]*"):
                try:
                    if proc.stat().st_uid == os.getuid() and os.path.samefile(proc / "exe", client[0]):
                        if os.fsencode(mp) in (proc / "cmdline").read_bytes().split(b"\x00"):
                            values = [s for s in (proc / "status").read_text().splitlines() if s.startswith(("VmHWM:", "VmRSS:"))]
                            print(mode, *values, flush=True)
                except (FileNotFoundError, ProcessLookupError, PermissionError):
                    continue
            if not current:
                return
            if args.full_home:
                home = work / "full"
                home.mkdir(exist_ok=True)
                sp.run(["bwrap", "--unshare-user", "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc",
                        "--size", "1048576", "--tmpfs", home, "--setenv", "HOME", home, "--chdir", home,
                        "--", "sh", "-ec", """
                    test "$(stat -f -c %T "$HOME")" = tmpfs
                    fallocate -l 1048576 "$HOME/fill"
                    test "$(stat -f -c %a "$HOME")" = 0
                    test "$(cat "$1")" = original
                    python3 -B -c 'import os, sys; assert os.stat(sys.argv[1]).st_mtime_ns == int(sys.argv[2])' "$1" "$2"
                """, "read-test", mp / "001", str(second_time)], check=True, timeout=30)
                print("stat and read from a full HOME OK", flush=True)
            for cmd in (["cp", "-p"], ["cp", "-a"], ["rsync", "-a"]):
                dest = work / (mode + "-copy-" + "".join(cmd))
                sp.run([*cmd, f, dest], check=True)
                assert dest.stat().st_mtime_ns == first_time, cmd
            ar = work / "external.tar"
            sp.run(["tar", "--format=pax", "-cf", ar, "-C", mp, "000"], check=True)
            sp.run(["tar", "-xf", ar, "-C", work], check=True)
            assert (work / "000").stat().st_mtime_ns == first_time
            next_stamp = (src / "000").stat().st_mtime_ns + 10_000_000_000
            os.utime(src / "000", ns=(next_stamp, next_stamp))
            run("cp", "local:" + str(src / "000"), prefix + "/000", "--overwrite")
            time.sleep(3.2)
            assert f.stat().st_mtime_ns == expected("000")
            assert f.read_bytes() == b"original"
            print("cp -p/-a, rsync -a, GNU PAX, metadata-only overwrite OK", flush=True)
        finally:
            for n in range(6):
                try:
                    run("unmount", str(mp))
                    break
                except RuntimeError:
                    if n == 5:
                        raise
                    time.sleep(.5)

    with tempfile.TemporaryDirectory(prefix="bp-mount-time-") as tmp:
        work = Path(tmp)
        src = work / "data"
        src.mkdir()
        for i in range(count):
            f = src / f"{i:03d}"
            f.write_bytes(b"original")
            os.utime(f, ns=(stamp, stamp))
        assert not request(cli, "ls", prefix)["entries"]
        try:
            request(cli, "cp", "-r", "local:" + str(src), prefix)
            for mode in ("", "obs", "original"):
                start = time.monotonic()
                page = request(cli, "ls", prefix, "--limit", str(count), *(["--time", mode] if mode else []))
                assert len(page["entries"]) == count
                assert all(("mtime" in row) == (mode == "original") for row in page["entries"])
                print("CLI ls", mode, round(1000 * (time.monotonic() - start), 2), "ms", flush=True)
            if args.baseline:
                verify([str(args.baseline.resolve()), "--profile", args.profile], "baseline", work, src)
            for mode in ("default", "obs", "original"):
                verify(cli, mode, work, src)
        finally:
            request(cli, "rm", "-r", prefix)
            assert not request(cli, "ls", prefix)["entries"]
            print("Private prefix removed", flush=True)


if __name__ == "__main__":
    main()
