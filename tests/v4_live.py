#!/usr/bin/env python3
"""Exercise the CLI in a unique, disposable personal or station prefix."""
from pathlib import Path
import argparse
import hashlib
import json
import os
import subprocess as sp
import tempfile
import uuid

parser = argparse.ArgumentParser()
parser.add_argument("binary")
target = parser.add_mutually_exclusive_group(required=True)
target.add_argument("--profile")
target.add_argument("--host")
args = parser.parse_args()
cmd = [args.binary, "--profile" if args.profile else "--host", args.profile or args.host]
base = "obs:bp-v4-" + uuid.uuid4().hex
print("Test scope", base, flush=True)


def run(*a, reject=False):
    p = sp.run([*cmd, "--json", *a], capture_output=True, timeout=180)
    assert bool(p.returncode) == reject, (a, p.returncode, p.stdout[:340], p.stderr[:160])
    return json.loads(p.stderr if reject else p.stdout)


def local(p):
    return "local:" + str(p)


with tempfile.TemporaryDirectory() as work:
    root = Path(work)
    src, dest = root/"images", root/"downloaded"
    src.mkdir()
    (src/"empty").mkdir()
    file = src/"latest.pt"
    file.write_bytes(b"first")
    os.utime(file, ns=(1700000000000000000, 1700000000000000100))
    before = file.stat().st_mtime_ns
    sync = ("sync", local(src)+"/", base+"/data/")
    record = local(root/"batch.jsonl")
    try:
        run("stat", base, reject=True)
        run("cp", base+"/missing", local(dest), "--dry-run", reject=True)
        assert run(*sync, "--dry-run")["created"] == 1
        run("stat", base, reject=True)
        assert run(*sync, "--record", record)["verified"] == 1
        assert run(*sync, "--check-record", record)["verified"] == 1
        saved = root/"offline"
        src.rename(saved)
        assert run(*sync, "--check-record", record)["verified"] == 1
        src = saved.rename(src)
        run(*sync, "--check-record=", reject=True)
        assert run(*sync)["unchanged"] == 1
        file.write_bytes(b"later")
        os.utime(file, ns=(before+2000000000, before+2000000000))
        assert run(*sync, "--ignore-existing")["ignored"] == 1
        assert run(*sync, "--size-only")["unchanged"] == 1
        assert run(*sync)["updated"] == 1
        run(*sync, "--check-record", record, reject=True)
        assert run(*sync)["unchanged"] == 1
        print("same-size update, skipped categories and batch records passed", flush=True)
        run("cp", local(file), base+"/data/", reject=True)
        run("cp", "-r", local(src), base+"/data")
        run("cp", "-r", local(src)+"/.", base+"/flat")
        run("stat", base+"/flat/latest.pt")
        run("cp", "-r", base+"/data", local(dest))
        assert (dest/"empty").is_dir() and (dest/"images"/"empty").is_dir()
        assert (dest/"latest.pt").read_bytes() == b"later"
        assert (dest/"latest.pt").stat().st_mtime_ns == file.stat().st_mtime_ns
        assert run(*sync, "--delete", "--dry-run")["deleted"] == 1
        run("stat", base+"/data/images/latest.pt")
        assert run(*sync, "--delete")["deleted"] == 1
        run("stat", base+"/data/images/latest.pt", reject=True)
        run("sync", local(src/"empty")+"/", base+"/data/", "--delete", reject=True)
        run("stat", base+"/data/latest.pt")
        print("directory layout, overwrite refusal and delayed deletion passed", flush=True)
        run("mv", base+"/flat", base+"/renamed")
        run("stat", base+"/flat", reject=True)
        run("mv", base+"/renamed", local(root/"restored"))
        run("stat", base+"/renamed", reject=True)
        run("mv", local(root/"restored"), base+"/uploaded")
        assert not (root/"restored").exists()
        assert run("rm", "-r", base+"/uploaded", "--dry-run")["files"] == 1
        assert run("checksum", base+"/uploaded/latest.pt")["sha256"] == hashlib.sha256(b"later").hexdigest()
        print("move in three directions and rm preview passed", flush=True)
        large = root/"multi"
        large.write_bytes(bytes(range(256))*70000)
        run("cp", local(large), base+"/multi")
        run("cp", base+"/multi", base+"/copy")
        run("cp", base+"/copy", local(root/"copy"))
        assert large.read_bytes() == (root/"copy").read_bytes()
        assert large.stat().st_mtime_ns == (root/"copy").stat().st_mtime_ns
        print("multipart upload, native copy and download passed", flush=True)
    finally:
        run("rm", "-r", base)
        run("stat", base, reject=True)
        print("Test scope removed", flush=True)
