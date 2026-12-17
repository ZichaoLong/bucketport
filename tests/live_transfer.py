#!/usr/bin/env python3
"""Exercise an explicitly selected SSH site using generated files in one fresh prefix."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile

def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", required=True, type=Path)
    parser.add_argument("--host", required=True)
    args = parser.parse_args()
    binary = args.binary.resolve()
    target = "bp-acceptance-" + secrets.token_hex(8)
    with tempfile.TemporaryDirectory(prefix="bucketport-live-") as work:
        work = Path(work)
        wrapper = work / "ssh"
        wrapper.symlink_to(Path(__file__).with_name("ssh_meter.py").resolve())
        meter = work / "counts"
        env = dict(os.environ, PATH=str(work) + os.pathsep + os.environ["PATH"],
                   BUCKETPORT_TEST_METER=str(meter), XDG_STATE_HOME=str(work / "state"))
        def run(*cmd, drop="", succeeds=True):
            # Force a deterministic prefix before injected faults. Parallel dispatch is covered separately.
            flags = ["--jobs", "1"] if cmd[0] == "cp" else []
            result = subprocess.run([binary, "--host", args.host, *cmd, *flags, "--json"],
                                    env=dict(env, BUCKETPORT_TEST_DROP=drop),
                                    text=True, capture_output=True)
            if (result.returncode == 0) != succeeds:
                raise RuntimeError(f"{cmd[0]} rc={result.returncode}: {result.stderr[:400]}")
            return json.loads(meter.read_text().splitlines()[-1])
        payload = work / "source"
        payload.write_bytes(os.urandom(25 * 1024**2 + 17))
        sha = hashlib.file_digest(payload.open("rb"), "sha256").hexdigest()
        key, moved = target + "/file.bin", target + "/moved.bin"
        try:
            first = run("cp", "local:"+str(payload), "obs:"+key, drop="part:2", succeeds=False)
            resumed = run("cp", "local:"+str(payload), "obs:"+key)
            assert ["part", 1] in first["requests"] and ["part", 1] not in resumed["requests"]
            partial = run("cp", "obs:"+key, "local:"+str(work/"dest"), drop="get:2", succeeds=False)
            # Simulate losing a tmpfs state directory after the first 8 MiB.
            for journal in (work / "state" / "bucketport" / "downloads").glob("*.json"):
                journal.unlink()
            rest = run("cp", "obs:"+key, "local:"+str(work/"dest"))
            assert sum(op == "get" for op, _ in rest["requests"]) == 3
            assert hashlib.file_digest((work / "dest").open("rb"), "sha256").hexdigest() == sha
            shared = work / "shared"
            def concurrent_get(n):
                e = dict(env, XDG_STATE_HOME=str(work / f"state-{n}"), XDG_DATA_HOME=str(work / f"data-{n}"))
                r = subprocess.run([binary, "--host", args.host, "cp", "obs:"+key, "local:"+str(shared), "--json"],
                                   env=e, capture_output=True, timeout=100)
                return "ok" if r.returncode == 0 else json.loads(r.stderr)["error"]["code"]
            with ThreadPoolExecutor(2) as pool:
                assert sorted(pool.map(concurrent_get, (0, 1))) == ["exists", "ok"]
            assert hashlib.file_digest(shared.open("rb"), "sha256").hexdigest() == sha
            assert not list(work.glob(".bucketport-*")) and not list(work.glob(".bp-*"))
            run("mv", key, moved, drop="delete:1", succeeds=False)
            final_move = run("mv", key, moved)
            assert all(op != "copy" for op, _ in final_move["requests"])
            run("stat", key, succeeds=False)
            counts = {name: sum(p["up"] + p["down"] for p in calls)
                      for name,calls in {"upload": [first,resumed], "download": [partial,rest]}.items()}
            assert max(counts.values()) < payload.stat().st_size // 10
            print(json.dumps({"object_bytes": payload.stat().st_size, "ssh_payload_bytes": counts,
                              "upload_resume": True, "download_resume_after_checkpoint_loss": True, "shared_destination": True, "move_resume": True,
                              "sha256_match": True}))
        finally:
            for row in json.loads(subprocess.check_output([binary, "--host", args.host, "pending", "--json"], env=env)):
                if row["kind"] == "upload" and row["target"].endswith("/" + key):
                    subprocess.run([binary, "--host", args.host, "pending", "discard", row["id"]], env=env, check=True)
            run("rm", "-r", target)

if __name__ == "__main__":
    main()
