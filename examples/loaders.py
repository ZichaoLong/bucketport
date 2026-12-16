"""Small adapters. Import frameworks only for examples that need them."""
from pathlib import Path
from bucketport import lookahead, prefetch, shard_batches


def existing_batches(dataset, batch_sampler, root, workers=4):
    """dataset.paths_for(i) returns the files for the exact selection."""
    from torch.utils.data import DataLoader

    def files(ids):
        return [p for i in ids for p in dataset.paths_for(i)]
    sampler = lookahead(batch_sampler, root, files, ahead=3)
    return DataLoader(dataset, batch_sampler=sampler, num_workers=workers)


def fetch_many(dataset, root, indices):
    """Use from __getitems__, when only the current batch is known."""
    prefetch(root, [p for i in indices for p in dataset.paths_for(i)])
    return [dataset[i] for i in indices]


def stream_worker(source, root, rank=0, world_size=1):
    """Inside IterableDataset.__iter__. Partition a deterministic stream before hinting."""
    from itertools import islice
    from torch.utils.data import get_worker_info
    worker = get_worker_info()
    num, slot = (worker.num_workers, worker.id) if worker else (1, 0)
    part = islice(source, rank*num + slot, None, world_size*num)
    yield from lookahead(part, root, lambda item: item["paths"])


def views(chosen_batches, dataset, root, paths_for):
    """A selection (scene, frame_ids) must be chosen only once by the caller."""
    for scene, frames in lookahead(chosen_batches, root, paths_for):
        yield dataset.load_sequence(scene, frames)


def distributed(dataset, root, index, rank, world_size, epoch, resume=None):
    """This example explicitly drops a final incomplete global batch."""
    from torch.utils.data import DataLoader
    sampler = shard_batches(dataset, root, index=index, rank=rank, world_size=world_size,
                            shards=4, batch_size=32, seed=7, epoch=epoch, tail="drop")
    if resume is not None:
        sampler.load_state_dict(resume)
    return sampler, DataLoader(dataset, batch_sampler=sampler, num_workers=4)


def corpus(file, groups):
    import pyarrow.parquet as pq
    with pq.ParquetFile(file) as pf:
        yield from pf.iter_batches(columns=["text"], row_groups=groups)


def webdataset(tars):
    import webdataset as wds
    return wds.WebDataset([str(Path(p)) for p in tars], shardshuffle=32).shuffle(1024)


def warm_batches(root, batches, files_for, folder_for, first_frame_for):
    """Include side inputs the loader uses while initializing each directory."""
    def hints(batch):
        return {"paths": [*files_for(batch), first_frame_for(batch)],
                "directories": [folder_for(batch)]}
    return lookahead(batches, root, hints, ahead=3)


def decode_in_order(batches, load):
    """For a thread-safe CPU loader with bounded outputs, including on NFS."""
    from bucketport import buffered
    return buffered(batches, load, ahead=3, workers=2)
