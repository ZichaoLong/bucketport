#!/usr/bin/env python3
"""Exercise an explicitly selected SSH site using generated files in one fresh prefix."""
import argparse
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
            result = subprocess.run([binary, "--host", args.host, *cmd, "--json"],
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
            first = run("put", payload, key, drop="part:2", succeeds=False)
            resumed = run("put", payload, key)
            assert ["part", 1] in first["requests"] and ["part", 1] not in resumed["requests"]
            partial = run("get", key, work / "dest", drop="get:2", succeeds=False)
            rest = run("get", key, work / "dest")
            assert sum(op == "get" for op, _ in rest["requests"]) == 3
            assert hashlib.file_digest((work / "dest").open("rb"), "sha256").hexdigest() == sha
            run("mv", key, moved, drop="delete:1", succeeds=False)
            final_move = run("mv", key, moved)
            assert all(op != "copy" for op, _ in final_move["requests"])
            run("stat", key, succeeds=False)
            counts = {name: sum(p["up"] + p["down"] for p in calls)
                      for name,calls in {"upload": [first,resumed], "download": [partial,rest]}.items()}
            assert max(counts.values()) < payload.stat().st_size // 10
            print(json.dumps({"object_bytes": payload.stat().st_size, "ssh_payload_bytes": counts,
                              "upload_resume": True, "download_resume": True, "move_resume": True,
                              "sha256_match": True}))
        finally:
            subprocess.run([binary, "--host", args.host, "abort-put", payload, key], env=env,
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            run("rm", "-r", target)

if __name__ == "__main__":
    main()
