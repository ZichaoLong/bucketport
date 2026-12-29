"""Small, disposable mixed-directory smoke test against an opt-in OBS profile."""
import hashlib
import json
import os
from pathlib import Path
import subprocess as sp
import sys
import tarfile
import tempfile
import uuid

cmd = [sys.argv[1],"--profile",sys.argv[2]]
prefix = "obs:mixed-test-" + uuid.uuid4().hex

def run(*a, reject=False):
    p = sp.run(cmd + [*a,"--json"],capture_output=True,timeout=240)
    assert bool(p.returncode)==reject,(a,p.returncode,p.stderr[:300])
    return json.loads(p.stderr if reject else p.stdout)

with tempfile.TemporaryDirectory() as work:
    root = Path(work)
    a = root/"files"
    (a/"sub").mkdir(parents=True)
    (a/"empty").mkdir()
    (a/"sub"/"bar").write_bytes(b"second")
    (a/"foo").write_bytes(b"first")
    mt = 1_577_934_245_123_456_789
    for child in ("foo", "sub/bar"):
        os.utime(a/child, ns=(mt,mt))
    src = prefix+"/tree"
    try:
        run("cp","local:"+str(a/"foo"),src+"/plain")
        made = run("bundle","create","local:"+str(a),src+"/folder")
        assert run("du",src)["bytes"]==16
        member = run("stat",src+"/folder/sub/bar")
        assert member["mtime"]=="2020-01-02T03:04:05.123456789Z" and "modified" not in member
        assert run("ls",src+"/folder/sub","--time","both")["entries"][0]["mtime"]==member["mtime"]
        tar = root/"test.tar"
        run("tar","-caf","local:"+str(tar),"-C",src,".")
        with tarfile.open(tar) as ar:
            assert ar.extractfile("folder/sub/bar").read()==b"second"
            assert ar.extractfile("plain").read()==b"first"
            for name in ("plain", "folder/sub/bar"):
                assert ar.getmember(name).pax_headers["mtime"] == "1577934245.123456789"
            assert not any(".bucketport" in k for k in ar.getnames())
        run("tar","-caf",prefix+"/backup.tar","-C",src,".")
        run("cp",prefix+"/backup.tar","local:"+str(root/"from.tar"))
        assert (root/"from.tar").read_bytes()==tar.read_bytes()
        compressed = root/"tree.tar.gz"
        run("tar","-caf","local:"+str(compressed),src)
        with tarfile.open(compressed, "r:gz") as ar:
            assert ar.getmember("tree").isdir()
            assert ar.extractfile("tree/folder/sub/bar").read()==b"second"
            assert ar.extractfile("tree/plain").read()==b"first"
        print("mixed tar passed",flush=True)
        run("cp","-r",src,prefix+"/copy")
        run("sync",src+"/",prefix+"/sync")
        run("sync",src+"/",prefix+"/sync","--delete")
        run("sync",src+"/","local:"+str(root/"restored"),"--exclude","folder/sub/bar")
        assert not (root/"restored/folder/sub/bar").exists()
        run("sync",src+"/","local:"+str(root/"restored"))
        assert (root/"restored/folder/sub/bar").read_bytes()==b"second"
        run("mv",prefix+"/copy",prefix+"/moved")
        run("stat",prefix+"/copy",reject=True)
        assert run("bundle","info",prefix+"/moved/folder")["layout_sha256"]==made["layout_sha256"]
        run("rm","-r",prefix+"/sync","--dry-run")
        run("rm","-r",prefix+"/sync")
        run("stat",prefix+"/sync",reject=True)
        print("mixed operations passed",flush=True)
    finally:
        run("rm","-r",prefix)
        run("stat",prefix,reject=True)
        target = run("pwd")["obs"]+"/"+prefix[4:]+"/backup.tar"
        token = hashlib.sha256(json.dumps([target]).encode()).hexdigest()
        run("rm","-r",".bucketport-packs/"+token)
