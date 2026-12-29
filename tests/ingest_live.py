#!/usr/bin/env python3
"""Use a disposable prefix on a writable test profile. No admin access needed."""
import hashlib
import io
import json
from pathlib import Path
import subprocess as sp
import sys
import tarfile
import tempfile
import uuid

cmd = [str(Path(sys.argv[1]).resolve()), "--profile", sys.argv[2]]
prefix = "obs:bp-ingest-" + uuid.uuid4().hex
plain, target, sibling = [prefix + "/" + s for s in ("tree", "data", "repacked")]


def run(*a, reject=False):
    p = sp.run(cmd + [*a, "--json"], capture_output=True, timeout=180)
    assert bool(p.returncode) == reject, (a, p.returncode, p.stderr[:160])
    return json.loads(p.stderr if reject else p.stdout)


def view(data):
    with tarfile.open(fileobj=io.BytesIO(data)) as archive:
        return {f.name: None if f.isdir() else archive.extractfile(f).read() for f in archive}


with tempfile.TemporaryDirectory() as work:
    root = Path(work)
    first, second = root/"a", root/"b"
    for p in (first/"子目录", first/"empty", second/"子目录"):
        p.mkdir(parents=True)
    (first/"子目录"/"x").write_bytes(b"hello")
    (first/"zero").touch()
    (second/"子目录"/"x").write_bytes(b"hello")
    (second/"子目录"/"y").write_bytes(b"later")
    try:
        run("sync", "local:"+str(first)+"/", plain)
        preview = run("bundle", "create", plain, target, "--dry-run")
        assert preview["temporary_obs_payload_bytes"] == 0 and preview["files"] == 2
        old = run("bundle", "create", plain, target)
        add = ["bundle", "append", "local:"+str(second), target]
        diff = run(*add, "--dry-run")
        assert diff["output_payload_bytes"] == 5 and diff["skipped_files"] == 1
        updated = run(*add)
        assert updated["added_files"] == 1 and updated["files"] == 3
        assert run(*add)["unchanged"]
        run("bundle", "retire", target, "--generation", old["generation"], reject=True)
        assert run("bundle", "verify", target, "--checksum-data")["verified_unique_shards"] == 2
        cursor, entries = "", []
        while True:
            page = run("ls", target, "--shards", *(["--cursor", cursor] if cursor else []))
            entries.extend(page["entries"])
            cursor = page.get("next")
            if not cursor:
                break
        assert len(entries) == 2
        clone = prefix + "/clone"
        assert run("cp", "-r", target, clone)["data_version"] == updated["data_version"]
        assert run("bundle", "verify", clone, "--checksum-data")["verified_files"] == 3
        run("bundle", "reindex", target)
        assert run("bundle", "repack", target, sibling)["data_version"] == updated["data_version"]
        (second/"子目录"/"x").write_bytes(b"wrong")
        assert run(*add, reject=True)["error"]["code"] == "conflict"
        run("bundle", "abort", add[2], target)
        assert run("bundle", "info", target)["generation"] == updated["generation"]
        out = root/"saved.tar"
        receipt = run("tar", "-caf", "local:"+str(out), "-C", target, ".")
        raw = out.read_bytes()
        assert hashlib.sha256(raw).hexdigest() == receipt["sha256"]
        assert view(raw) == {"empty":None,"子目录":None,"子目录/x":b"hello","子目录/y":b"later","zero":b""}
        assert sp.check_output([*cmd, "tar", "-cf", "-", "-C", target, "."]) == raw
        run("tar", "-caf", "local:"+str(out), "-C", target, ".", reject=True)
        assert out.read_bytes() == raw
        assert view(sp.check_output([*cmd, "tar", "-cf", "-", "-C", target+"/子目录", "."])) == {"x":b"hello","y":b"later"}
        assert run("mv", clone, prefix+"/moved")["data_version"] == updated["data_version"]
        run("rm","-r",prefix+"/moved")
        run("tar", "-cf", "-", plain, reject=True)
        run("bundle", "create", plain, plain+"/inside", reject=True)
        print("OBS directory, append, conflict, dependency, shard list, reindex, repack and tar passed")
    finally:
        for folder in (prefix+"/clone", sibling, target, plain):
            sp.run([*cmd, "rm", "-r", folder], stdout=sp.DEVNULL, check=False)
        run("stat", prefix, reject=True)
