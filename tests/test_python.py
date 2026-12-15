import gzip
import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock
import bucketport as bp
from bucketport import layout


class Tests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.work = Path(tmp.name)
        self.root = self.work/"src"
        self.root.mkdir()
        self.idx = self.work/"index.gz"
        self.rows = []
        with gzip.open(self.idx, "wt") as f:
            def write(data):
                print(json.dumps(data), file=f)
            write(dict(format="bucketport-index-2", data_version="dv", layout_sha256="lh"))
            for i in range(35):
                name = f"example/{i}.jpg"
                p = self.root/name
                p.parent.mkdir(exist_ok=True)
                p.write_bytes(b"xx")
                self.rows.append(dict(id=i,paths=[name, "shared.txt"]))
                write(dict(path=name, bytes=2, extents=[[str(i%8),2*(i//8),2,10]]))
            (self.root/"shared.txt").touch()
            write(dict(path="shared.txt", bytes=11, extents=[["x",0,10,10],["y",9,1,10]]))

    def test_layout(self):
        p, z, b, out = [self.work/n for n in ("in.jsonl","in.jsonl.gz","in.bin","out.jsonl")]
        layout.build(self.root, lambda k: (int(k.stem)//4,) if k.suffix==".jpg" else None, p)
        layout.convert(p,z)
        layout.compile(z,self.root,b)
        layout.export(b,self.root,out)
        self.assertEqual(len(b.read_bytes()),56+4*35+32)
        self.assertEqual({r["path"]:r["key"][0] for r in layout.records(out)},
                         {r["path"]:r["key"][0]+1 for r in layout.records(p)})
        out.unlink()
        (self.root/"shared.txt").rename(self.root/"changed.txt")
        with self.assertRaises(ValueError):
            layout.export(b,self.root,out)
        self.assertFalse(out.exists())

    def test_lookahead(self):
        self.assertEqual(bp.prefetch(self.root,["foo"]),0)
        self.assertEqual(list(bp.lookahead(range(3),self.root,lambda i:1/0)),[0,1,2])
        calls, resolved = [], []
        with mock.patch("bucketport.training._virtual",return_value="/public/x"), \
             mock.patch("bucketport.training.prefetch",side_effect=lambda r,p:calls.extend(p)):
            def names(i):
                resolved.append(i)
                return [str(i),"same"]
            v=bp.lookahead(iter(range(6)),self.root,names,2)
            it=iter(v)
            self.assertEqual(next(it),0)
            self.assertEqual(calls,["0","same","1","2"])
            self.assertEqual(list(it),[1,2,3,4,5])
            self.assertEqual(resolved,list(range(6)))
            self.assertEqual(calls.count("same"),1)

    def test_analyze(self):
        r=bp.analyze(self.root,["shared.txt","shared.txt","example/0.jpg"],index=self.idx)
        self.assertEqual((r["useful_bytes"],r["shards"]),(13,3))
        with self.assertRaises(ValueError):
            bp.analyze(self.root,["example/0.jpg"],index=self.idx,layout_sha256="stale")

    def test_sampler(self):
        def sampler(**kw):
            return bp.shard_batches(self.rows,self.root,index=self.idx,seed=3,shards=2,
                                    batch_size=4,**kw)
        s=sampler()
        batches=list(s)
        self.assertEqual(batches,list(sampler()))
        self.assertEqual(sorted(sum(batches,[])),list(range(35)))
        checkpoint=s.state_dict(4)
        r=sampler()
        r.load_state_dict(checkpoint)
        self.assertEqual(list(r),batches[4:])
        s.set_epoch(5)
        self.assertNotEqual(batches,list(s))
        for mode, n in [("keep",35),("drop",24),("pad",36)]:
            parts=[sampler(world_size=3,rank=i,tail=mode) for i in range(3)]
            ids=[j for part in parts for batch in part for j in batch]
            self.assertEqual(len(ids),n)
            self.assertEqual(len(set(ids)),min(n,35))
            for part in parts:
                self.assertEqual(len(part),len(list(part)))
            if mode != "keep":
                self.assertEqual(len(set(map(len,parts))),1)
        with self.assertRaises(ValueError):
            sampler(world_size=2).load_state_dict(checkpoint)


if __name__=="__main__":
    unittest.main()
