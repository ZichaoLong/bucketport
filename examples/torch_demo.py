"""A miniature CPU training input. Run with a PyTorch interpreter."""
import json
from pathlib import Path
import tempfile
from torch.utils.data import DataLoader, BatchSampler, SequentialSampler, IterableDataset
from loaders import existing_batches, distributed, fetch_many, stream_worker
from bucketport import shard_batches


class Numbers:
    def __init__(self, base):
        self.base = base

    def __len__(self):
        return 132

    def paths_for(self, i):
        return [str(i)]

    def __getitem__(self, i):
        return int((self.base / str(i)).read_text())


class Stream(IterableDataset):
    def __init__(self, base):
        self.base = base

    def __iter__(self):
        records = (dict(id=i,paths=[str(i)]) for i in range(132))
        for row in stream_worker(records, self.base):
            yield row["id"]


def numbers(loader):
    return [n for batch in loader for n in batch.tolist()]


def check(root):
    index = root/"test.jsonl"
    ds = Numbers(root)
    expected = list(range(len(ds)))
    with index.open("w") as out:
        print(json.dumps(dict(format="bucketport-index-2", data_version="toy", layout_sha256="v1")),file=out)
        for i in expected:
            (root/str(i)).write_text(str(i))
            print(json.dumps(dict(path=str(i),bytes=3,extents=[[str(i//11),3*(i%11),3,33]])),file=out)
    base = BatchSampler(SequentialSampler(ds), 4, drop_last=False)
    assert numbers(existing_batches(ds, base, root, workers=2)) == expected
    assert fetch_many(ds, root, [2,3]) == [2,3]
    assert sorted(numbers(DataLoader(Stream(root), num_workers=2))) == expected
    batches = shard_batches(ds, root, index=index, shards=4)
    assert sorted(numbers(DataLoader(ds, batch_sampler=batches, num_workers=2))) == expected
    seen = []
    for rank in range(2):
        sampler, loader = distributed(ds, root, index, rank, 2, 1)
        data = numbers(loader)
        state = sampler.state_dict(consumed_batches=1)
        _, resumed = distributed(ds, root, index, rank, 2, 1, state)
        assert numbers(resumed) == data[32:]
        seen.extend(data)
    assert len(set(seen)) == len(seen) == 128
    print("Sequential, stream, worker, two sampler ranks, drop + resume OK")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as work:
        check(Path(work))
