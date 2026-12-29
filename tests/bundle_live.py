"""Opt-in disposable, end-to-end exercise against a real OBS profile."""
import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import uuid

binary = str(Path(sys.argv[1]).resolve())
base = [binary, "--profile", sys.argv[2]]
root = "bp-accept-" + uuid.uuid4().hex

def run(*a, reject=False, raw=False):
    p = subprocess.run([*base, *map(str,a)],capture_output=True,timeout=240)
    if (p.returncode != 0) != reject:
        raise AssertionError((a,p.returncode,p.stderr.decode(errors="replace")[-512:]))
    return (p.stderr if reject else p.stdout) if raw else (p.stderr if reject else p.stdout).decode()

def obj(*a):
    return json.loads(run(*a,"--json"))

with tempfile.TemporaryDirectory() as work:
    src = Path(work,"src")
    src.mkdir()
    out = Path(work,"out")
    (src/"empty").mkdir()
    text = "first\n第二行\nthird\n"
    (src/"info a.txt").write_text(text)
    (src/"info a.txt").chmod(0o751)
    (src/"x").write_bytes(b"xxz"*1000002)
    (src/"zero").touch()
    bundle = "obs:"+root+"/v1"
    local = "local:"+str(src)
    try:
        run("mkdir",root+"/empty")
        run("rmdir",root+"/empty")
        run("bundle","create",local,bundle,"--shard-mib","1","--dry-run")
        v = obj("bundle","create",local,bundle,"--shard-mib","1")
        print("published",v,flush=True)
        again = obj("bundle","replace",local,bundle,"--shard-mib","1")
        assert again["unchanged"] and again["generation"] == v["generation"]
        assert obj("rm", "-r", root, "--dry-run")["files"] == 3
        assert obj("bundle","verify",bundle,"--checksum-data")["verified_files"]==3
        assert any(i.get("bundle") for i in obj("ls",root)["entries"])
        f=bundle+"/info a.txt"
        assert obj("stat",f)["size"]==len(text.encode())
        assert obj("du",bundle)["objects"]==3
        assert run("cat",f)==text and run("less",f)==text
        assert run("head","-n","1",f)=="first\n"
        assert run("tail","-n","2",f)=="第二行\nthird\n"
        for a in [["link",f],["rm",f],["mv",f,"obs:"+root+"/tmp"],["cp","local:"+str(src/"x"),f]]:
            assert "bundle" in run(*a,reject=True),a
        assert obj("cp","-r",bundle,"local:"+str(out),"--dry-run")["files"]==3
        assert not out.exists()
        run("cp","-r",bundle,"local:"+str(out))
        for file in src.iterdir():
            if file.is_file(): assert file.read_bytes()==(out/file.name).read_bytes()
        assert (out/"empty").is_dir()
        assert (out/"info a.txt").stat().st_mode & 0o777==0o751
        run("cp",f,"obs:"+root+"/plain.txt")
        assert run("cat",root+"/plain.txt")==text
        before=run("bundle","index",bundle)
        run("bundle","reindex",bundle)
        assert before==run("bundle","index",bundle)
        assert obj("du",bundle)["logical_files"]
        run("cp","-r",bundle,"obs:"+root+"/clone")
        assert run("cat",root+"/clone/info a.txt")==text
        run("mv",root+"/clone",root+"/moved")
        assert run("cat",root+"/moved/info a.txt")==text
        assert run("bundle","index",root+"/moved").splitlines()[1:] == before.splitlines()[1:]
        run("tar","-caf",root+"/a.tar","-C",bundle,".")
        downloaded=Path(work,"a.tar")
        run("cp","obs:"+root+"/a.tar","local:"+str(downloaded))
        with tarfile.open(downloaded) as t:
            assert t.extractfile("info a.txt").read().decode()==text
            assert t.extractfile("x").read()==(src/"x").read_bytes()
        run("bundle","create","obs:"+root+"/a.tar","obs:"+root+"/from-tar")
        assert obj("bundle","info",root+"/from-tar")["data_version"]==v["data_version"]
        order="obs:"+root+"/order"
        assert v["samples"] == 0
        plan = Path(work,"train.jsonl")
        with plan.open("w") as planfile:
            print(json.dumps({"format":"bucketport-order-1","data_version":v["data_version"]}),file=planfile)
            print(json.dumps({"id":"one","paths":["x"],"meta":{"label":42}}),file=planfile)
        run("bundle","save-order",bundle,order,"--from","local:"+str(plan),"--seed","3")
        assert json.loads(run("bundle","samples",bundle,"--order",order).splitlines()[1])["meta"]=={"label":42}
        run("bundle","repack",bundle,"obs:"+root+"/again","--order",order,"--shard-mib","1")
        assert obj("bundle","info",root+"/again")["data_version"]==v["data_version"]
        a="local:"+str(Path(work,"move"))
        Path(work,"move").write_text(text)
        run("mv","obs:"+root+"/plain.txt",a,reject=True)
        assert run("cat",root+"/plain.txt")==text
        Path(work,"move").unlink()
        run("mv","obs:"+root+"/plain.txt",a)
        assert Path(work,"move").read_text()==text
        run("mv",a,"obs:"+root+"/plain2")
        assert not Path(work,"move").exists()
        assert run("cat",root+"/plain2")==text
        (src/"info a.txt").write_text("replaced")
        newer=obj("bundle","replace",local,bundle,"--shard-mib","1")
        assert run("cat",f)=="replaced"
        run("bundle","retire",bundle,"--generation",newer["generation"],reject=True)
        run("bundle","retire",bundle,"--generation",v["generation"],"--dry-run",reject=True)
        run("bundle","retire",bundle,"--generation",v["generation"],reject=True)
        run("bundle","verify",bundle,"--checksum-data")
        run("bundle","create",local,"obs:"+root+"/removed","--remove-source","--shard-mib","1")
        assert not (src/"x").exists()
        print("bundle lifecycle, reads, restore, permissions, transfers and tar passed")
    finally:
        for leaf in ("v1", "moved", "clone", "from-tar", "again", "removed", "order"):
            run("rm", "-r", root+"/"+leaf)
        run("rm","-r",root)
        target = obj("pwd")["obs"] + "/" + root + "/a.tar"
        token = hashlib.sha256(json.dumps([target], ensure_ascii=False).encode()).hexdigest()
        run("rm", "-r", ".bucketport-packs/" + token)
