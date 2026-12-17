#!/usr/bin/env python3
"""Measure ordinary transfers and exercise bundles in a fresh, writable test prefix."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile
import time


def digest(path):
    with path.open("rb") as stream:
        h = hashlib.sha256()
        for b in iter(lambda: stream.read(1024 * 1024), b""):
            h.update(b)
        return h.hexdigest()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, type=Path)
    parser.add_argument("--host")
    parser.add_argument("--small-files", type=int, default=128)
    args = parser.parse_args()
    command = [str(args.binary.resolve())]
    command.extend(["--host", args.host] if args.host else ["--profile", "system"])
    target = "bp-acceptance-" + secrets.token_hex(10)
    with tempfile.TemporaryDirectory(prefix="bucketport-live-") as work:
        work = Path(work)
        env = dict(os.environ, XDG_STATE_HOME=str(work / "state"))
        def run(*cmd, expect=0):
            r = subprocess.run([*command, *cmd, "--json"], env=env, text=True,
                               capture_output=True, timeout=180)
            if r.returncode != expect:
                raise RuntimeError(f"{cmd[0]} rc={r.returncode} {r.stderr[:500]}")
            return json.loads(r.stdout if expect == 0 else r.stderr)
        def timed(*cmd):
            start = time.monotonic()
            run(*cmd)
            return round(time.monotonic() - start, 3)
        def shell(lines):
            r = subprocess.run([*command, "shell"], env=env, text=True, input=lines,
                               capture_output=True, timeout=180, check=True)
            return r.stdout.splitlines()
        small = work / "small"
        small.mkdir()
        for i in range(args.small_files):
            (small / f"{i:04}.bin").write_bytes(os.urandom(4096))
        timings = {}
        try:
            own = run("pwd")["obs"]
            members = []
            cursor = []
            while True:
                page = run("ls", "/home", "--limit", "16", *cursor)
                members.extend(v["name"] for v in page["entries"] if v["directory"])
                if not page.get("next"):
                    break
                cursor = ["--cursor", page["next"]]
            assert members == sorted(set(members)) and own.split("/")[-1] in members
            run("ls", "/public")
            assert run("ls", "/home/bp-other-" + secrets.token_hex(8), expect=3)["error"]["code"] == "denied"
            assert run("cp", "local:"+str(small / "0000.bin"), "obs:/public/" + target, "--dry-run", expect=3)["error"]["code"] == "denied"
            for jobs in (1, 4):
                key = f"{target}/small-{jobs}"
                dest = work / f"download-{jobs}"
                for direction, paths in (("upload", ("local:"+str(small), "obs:"+key)), ("download", ("obs:"+key, "local:"+str(dest)))):
                    timings[f"{direction}_{jobs}"] = timed("cp", "-r", "--jobs", str(jobs), *paths)
                assert all(digest(dest / f.name) == digest(f) for f in small.iterdir())
            # Warm one SSH connection and time individual, uncached metadata requests.
            rounds = 24
            with subprocess.Popen([*command, "shell"], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=subprocess.PIPE, text=True, env=env) as proc:
                def query(line):
                    proc.stdin.write(line + " --json\n")
                    proc.stdin.flush()
                    return json.loads(proc.stdout.readline())
                query("pwd")
                sample = []
                for _ in range(rounds):
                    start = time.monotonic()
                    assert query(f"stat {target}/small-1/0000.bin")["size"] == 4096
                    sample.append((time.monotonic()-start)*1000)
                proc.communicate("exit\n", timeout=15)
                assert proc.returncode == 0
            timings["stat_median_ms"] = round(sorted(sample)[rounds//2], 2)
            timings["stat_p95_ms"] = round(sorted(sample)[rounds*95//100], 2)
            # Retry a mixed tree and require identical contents.
            (small / "large.bin").write_bytes(os.urandom(17 * 1024**2 + 11))
            run("sync", "local:"+str(small)+"/", "obs:"+target+"/small-4/")
            run("sync", "obs:"+target+"/small-4/", "local:"+str(work/"download-4")+"/")
            assert digest(small / "large.bin") == digest(work / "download-4/large.bin")
            src = work / "cold"
            (src / "sub").mkdir(parents=True)
            (src / "sub/selected").write_bytes(b"selected")
            (src / "bulk").write_bytes(os.urandom(2 * 1024**2))
            (src / "empty").mkdir()
            cold = target + "/cold"
            create=["bundle","create","local:"+str(src),"obs:"+cold,"--shard-mib","1"]
            first=run(*create)
            listing=run("ls",cold,"--shards","--limit","1")
            assert len(listing["entries"])==1
            rest=run("ls",cold,"--shards","--cursor",listing["next"])
            assert rest["entries"]
            assert run("bundle","verify",cold,"--checksum-data")["verified_files"]==2
            selected=work/"selected"
            plan=run("cp","-r","obs:"+cold+"/sub","local:"+str(selected),"--dry-run")
            assert plan["bytes"]==8 and plan["files"]==1 and not selected.exists()
            run("cp","-r","obs:"+cold+"/sub","local:"+str(selected))
            assert (selected/"selected").read_bytes()==b"selected"
            logical = shell(f"cd {cold}\nview files\ncd sub\nls --json\nview shards\nexit\n")
            assert any('"selected"' in line for line in logical)
            (src / "sub/selected").write_bytes(b"new")
            second=run("bundle","replace",*create[2:])
            assert first["generation"]!=second["generation"] and (src/"bulk").exists()
            retire=["bundle","retire",cold,"--generation",first["generation"]]
            count=run(*retire,"--dry-run")["objects"]
            assert count>=2 and run(*retire)["objects"]==count
            full=work/"restored"
            run("cp","-r","obs:"+cold,"local:"+str(full))
            assert (full/"sub/selected").read_bytes()==b"new" and (full/"empty").is_dir()
            print(json.dumps({"files": args.small_files, "bytes_per_small_file": 4096,
                              "seconds": {k:v for k,v in timings.items() if not k.startswith("stat")},
                              "stat_median_ms": timings["stat_median_ms"],
                              "stat_p95_ms": timings["stat_p95_ms"],
                              "selected_payload_bytes": 8, "shards": first["shards"], "mixed_tree_verified": True,
                              "permissions_verified": True, "retirement_verified": True}), flush=True)
        finally:
            run("rm", "-r", target+"/cold")
            run("rm", "-r", target)


if __name__ == "__main__":
    main()
