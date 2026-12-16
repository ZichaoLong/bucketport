"""Small real OBS roundtrip for all layout encodings. Uses a unique prefix."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import uuid
from bucketport import layout, analyze, shard_batches

cmd = [sys.argv[1],"--json","--profile",sys.argv[2]]
prefix="obs:layout-"+uuid.uuid4().hex
def run(*a):
    return subprocess.check_output(cmd+list(a))
def obj(*a):
    return json.loads(run(*a))

with tempfile.TemporaryDirectory() as work:
    base=Path(work)
    root=base/"in"
    for part in ("color","mask"):
        (root/part).mkdir(parents=True)
        for i in [1,2,10]:
            (root/part/f"{i}.jpg").write_bytes(bytes([len(part)+i])*340000)
    (root/"extra").write_text("extra")
    (root/"empty").mkdir()
    src="local:"+str(root)
    (base/"plan.json").write_text(json.dumps({"together":["color/{frame}.jpg","mask/{frame}.jpg"]}))
    layout.build(root,lambda p:[int(p.stem)] if p.suffix else None,base/"plan.jsonl")
    layout.convert(base/"plan.jsonl",base/"plan.jsonl.gz")
    layout.compile(base/"plan.jsonl.gz",root,base/"plan.bin")
    layout.export(base/"plan.bin",root,base/"plan2.jsonl")
    try:
        version=None
        for ext in ["plan.json","plan.jsonl","plan.jsonl.gz","plan.bin","plan2.jsonl"]:
            dest=prefix+"/"+ext
            args=["bundle","create",src,dest,"--layout","local:"+str(base/ext),"--samples","--shard-mib","1"]
            preview=base/(ext+".preview.gz")
            report=obj(*args,"--dry-run","--preview-index","local:"+str(preview))["layout"]
            names=["color/1.jpg","mask/1.jpg"]
            assert analyze(root,names,index=preview)["shards"]==1
            try:
                shard_batches([dict(paths=names)],root,index=preview)
            except ValueError as ex:
                assert "preview" in str(ex)
            else:
                raise AssertionError("preview cannot serve as physical index")
            assert report["complete_groups"]==3 and report["unmatched_files"]==1 and report["estimated_shards"]==3, report
            if ext in ("plan.jsonl","plan2.jsonl"):continue
            info=obj(*args)
            assert info["samples"]==3 and info["shards"]==3
            if version is None: version=info["data_version"]
            assert version==info["data_version"]
            rows=[json.loads(s) for s in run("bundle","samples",dest).splitlines()[1:]]
            assert [r["paths"][0] for r in rows]==["color/1.jpg","color/2.jpg","color/10.jpg"],rows
            idx={v["path"]:v for v in map(json.loads,run("bundle","index",dest).splitlines()[1:])}
            for r in rows:
                assert len({idx[p]["extents"][0][0] for p in r["paths"]})==1
            assert obj("du",dest+"/color")["bytes"]==1020000
            assert obj("du",dest+"/empty")["objects"]==0
            assert obj("bundle","verify",dest)["verified_files"]==7
            print(ext,report,flush=True)
    finally:
        for name in ("plan.json", "plan.jsonl.gz", "plan.bin"):
            run("rm", "-r", prefix+"/"+name)
        run("rm","-r",prefix)
