"""Run without a mount or any framework."""
from pathlib import Path
from tempfile import TemporaryDirectory
from bucketport import layout, lookahead

with TemporaryDirectory() as work:
    root = Path(work) / "images"
    root.mkdir()
    for i in range(10):
        (root / f"{i}.jpg").write_bytes(bytes([i]))
    layout.build(root, key=lambda p: (int(p.stem)//2,), output=root.parent/"plan.jsonl.gz")
    batches = [[i, i+1] for i in range(0, 10, 2)]
    def paths_for(ids):
        return [f"{i}.jpg" for i in ids]
    for ids in lookahead(batches, root, paths_for, ahead=3):
        assert [int.from_bytes((root/p).read_bytes(), "big") for p in paths_for(ids)] == ids
