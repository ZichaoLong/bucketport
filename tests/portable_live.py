"""Opt-in disposable, cross-entry checks. Use writable test profiles only."""
import json
import os
from pathlib import Path
import subprocess as sp
import sys
import tempfile
import uuid

binary, left, right = sys.argv[1:]
runid = "bp-portable-" + uuid.uuid4().hex
state = tempfile.TemporaryDirectory()
base = {"XDG_STATE_HOME": state.name}

def command(*args, reject=False):
    p = sp.run([binary, *args, "--json"], env=dict(os.environ, **base), capture_output=True, timeout=300)
    assert bool(p.returncode) == reject, (args, p.returncode, p.stderr[:240])
    return json.loads(p.stderr if reject else p.stdout)

def location(entry):
    home = command("--profile", entry, "status")["home"]
    return entry + ":" + home + "/" + runid + "/"

a, b = location(left), location(right)
print(runid, flush=True)
src, dst, offline = a+"src", b+"dst", b+"offline"
with tempfile.TemporaryDirectory() as work:
    w = Path(work)
    def local(p):
        return "local:" + str(w/p)
    data = w/"tree"
    data.mkdir()
    (data/"foo").write_bytes(os.urandom(1350000))
    date = 1638796736123456789
    os.utime(data/"foo", ns=(date, date))
    (data/"sub").mkdir()
    (data/"sub"/"bar").write_bytes(b"second")
    try:
        made = command("--profile", left, "bundle", "create", local("tree"), "obs:"+runid+"/src", "--shard-mib", "1")
        assert command("bundle", "info", src)["instance"] == made["instance"]
        print("created", flush=True)
        assert command("cp","-r",src,dst,"--dry-run")["route"] == "client-relay"
        command("cp","-r",src,dst,reject=True)
        copied = command("cp","-r",src,dst,"--allow-relay")
        assert copied["instance"] != made["instance"] and copied["layout_sha256"] == made["layout_sha256"]
        command("bundle","verify",dst,"--checksum-data")
        assert command("sync",src+"/",dst,"--allow-relay")["unchanged"]
        command("sync",dst+"/",local("out"))
        assert (w/"out/foo").stat().st_mtime_ns == date
        assert command("sync",dst+"/",local("out"))["unchanged"] == 2
        keep = w / "out" / "orphan" / "dir"
        keep.mkdir(parents=True)
        (keep/"hold.tmp").write_bytes(b"keep")
        (keep/"obsolete").write_bytes(b"remove")
        command("sync",dst+"/",local("out"),"--delete","--exclude","*.tmp")
        assert (keep/"hold.tmp").read_bytes() == b"keep" and not (keep/"obsolete").exists()
        print("relay, mtime and delete exclusions", flush=True)
        (data/"aa").write_bytes(b"hello")
        command("--profile",left,"bundle","append",local("tree"),"obs:"+runid+"/src")
        delta = command("sync",src+"/",dst,"--allow-relay")
        assert delta["reused_bytes"] >= 1350000 and delta["transferred_bytes"] < 100000
        command("cp","-r",src+"/sub",local("single"))
        assert (w/"single/bar").read_bytes() == b"second"
        command("cp","-r",src,a+"expanded","--expand")
        command("sync",src+"/",a+"expanded",reject=True)
        command("sync",src+"/",a+"expanded","--expand")
        print("incremental sync", flush=True)
        plan = command("bundle","export",src,local("media"),"--dry-run")
        command("bundle","export",src,local("media"))
        file = w/"media/000001.bpvol"
        assert plan["total_bytes"] == file.stat().st_size
        raw = file.read_bytes()
        file.write_bytes(raw[:-1]+bytes([raw[-1]^1]))
        command("bundle","import",local("media"),offline,reject=True)
        command("bundle","info",offline,reject=True)
        command("--profile",right,"bundle","create",local("tree"),"obs:"+runid+"/offline",reject=True)
        partial = file.with_name("." + file.name + "." + plan["plan"] + ".partial")
        file.unlink()
        partial.write_bytes(raw[:-23])
        assert command("bundle","export",src,local("media"),"--dry-run")["required_bytes"] == 23
        command("bundle","export",src,local("media"))
        assert file.read_bytes() == raw
        result = command("bundle","import",local("media"),offline)
        assert result["published"] and result["plan"] == plan["plan"]
        assert command("bundle","import",local("media"),offline)["unchanged"]
        command("bundle","verify",offline,"--checksum-data")
        print("offline pass", flush=True)
    finally:
        for entry,name in ((right,"offline"),(right,"dst"),(left,"expanded"),(left,"src")):
            sp.run([binary,"--profile",entry,"rm","-r","obs:"+runid+"/"+name],stdout=sp.DEVNULL,stderr=sp.DEVNULL,timeout=200)
        for key in (a,b):
            command("stat",key,reject=True)
        state.cleanup()
