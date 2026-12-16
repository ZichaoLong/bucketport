"""Path-only training helpers. No imports from a training framework."""
import collections
from concurrent.futures import ThreadPoolExecutor
import contextlib
import gzip
import hashlib
import itertools
import json
import os
from pathlib import Path
import random
import socket
import subprocess
import warnings
import time

from . import _virtual, _hints, prefetch
from .layout import _safe


def _paths(names):
    if isinstance(names, (str, os.PathLike)):
        names = [names]
    return tuple(dict.fromkeys(_safe(Path(p).as_posix()) for p in names))


def _batch_hints(value):
    if not isinstance(value, dict):
        return _paths(value)
    if set(value) - {"paths", "directories", "ranges"}:
        raise ValueError("expected paths, directories and/or ranges")
    files, dirs, spans = _hints(value.get("paths", ()), value.get("directories", ()),
                                 value.get("ranges", ()))
    return tuple(files) + tuple((d,) for d in dirs) + tuple(spans)


def _send(root, paths, errors):
    if errors not in ("warn", "raise", "ignore"):
        raise ValueError("choose warn, raise or ignore")
    def submit(chunk):
        try:
            for attempt in range(7):
                try:
                    files = [p for p in chunk if isinstance(p, str)]
                    dirs = [p[0] for p in chunk if isinstance(p, tuple) and len(p) == 1]
                    spans = [p for p in chunk if isinstance(p, tuple) and len(p) == 3]
                    if dirs or spans:
                        prefetch(root, files, directories=dirs, ranges=spans)
                    else:
                        prefetch(root, files)
                    break
                except OSError as err:
                    if "queue full" not in str(err) or attempt == 6:
                        raise
                    time.sleep(0.005 * 2**attempt)
        except OSError as err:
            if errors == "raise":
                raise
            if errors == "warn":
                warnings.warn(f"prefetch skipped: {err}", RuntimeWarning, stacklevel=3)
    chunk, size = [], 0
    for name in paths:
        n = len(json.dumps(name)) + 48
        if chunk and (len(chunk) >= 4096 or size + n > 900000):
            submit(chunk)
            chunk, size = [], 0
        chunk.append(name)
        size += n
    if chunk:
        submit(chunk)


class _Ahead:
    def __init__(self, iterable, root, paths_for, ahead, errors):
        if type(ahead) is not int or ahead < 0:
            raise ValueError("ahead must be a nonnegative integer")
        self.source, self.root, self.resolve = iterable, root, paths_for
        self.ahead, self.errors = ahead, errors

    def __len__(self):
        return len(self.source)

    def set_epoch(self, epoch):
        if hasattr(self.source, "set_epoch"):
            self.source.set_epoch(epoch)

    def __iter__(self):
        if self.ahead == 0 or _virtual(self.root) is None:
            yield from self.source
            return
        queue, pending = collections.deque(), collections.Counter()
        initial = True
        for item in self.source:
            names = _batch_hints(self.resolve(item))
            if not initial:
                _send(self.root, (p for p in names if not pending[p]), self.errors)
            pending.update(names)
            queue.append((item, names))
            if len(queue) > self.ahead:
                if initial:
                    _send(self.root, pending, self.errors)
                    initial = False
                current, used = queue.popleft()
                yield current
                for p in used:
                    pending[p] -= 1
                    if not pending[p]:
                        del pending[p]
        if initial and pending:
            _send(self.root, pending, self.errors)
        for item, _ in queue:
            yield item


def lookahead(batches, root, paths_for, ahead=3, *, errors="warn"):
    """Evaluate the producer once, hint future batches and preserve its order."""
    return _Ahead(batches, root, paths_for, ahead, errors)


def buffered(batches, load, *, ahead=3, workers=1):
    """Map a thread-safe CPU loader in input order. At most ahead batches are pending."""
    if type(ahead) is not int or type(workers) is not int or ahead < 1 or workers < 1:
        raise ValueError("ahead and workers must be positive integers")
    source = iter(batches)
    with ThreadPoolExecutor(max_workers=min(ahead, workers)) as pool:
        pending = collections.deque()
        try:
            for item in itertools.islice(source, ahead):
                pending.append(pool.submit(load, item))
            while pending:
                value = pending.popleft().result()
                for item in source:
                    pending.append(pool.submit(load, item))
                    break
                yield value
                del value
        finally:
            for future in pending:
                future.cancel()


def cache_stats(root):
    """Mount-wide counters, including unrelated readers, or None off the mount."""
    virtual = _virtual(root)
    if virtual is None:
        return None
    address = os.environ.get("BUCKETPORT_PREFETCH_SOCKET", "/run/bucketport-mount/prefetch.sock")
    with socket.socket(socket.AF_UNIX) as s:
        s.settimeout(10)
        s.connect(address)
        s.sendall(json.dumps({"root": virtual, "stats": True}).encode()+b"\n")
        with s.makefile("rb") as f:
            reply = json.load(f)
    if reply.get("error"):
        raise OSError(reply["error"])
    return reply["cache"]


@contextlib.contextmanager
def _index(root, index):
    if index is not None:
        opener = gzip.open if str(index).endswith(".gz") else open
        with opener(index, "rt", encoding="utf-8") as f:
            yield f
        return
    target = _virtual(root)
    if target is None:
        raise ValueError("supply an exported bundle index for local or NFS data")
    with subprocess.Popen(["bucketport","--profile","system","bundle","index","obs:"+target],
                          stdout=subprocess.PIPE, text=True, encoding="utf-8") as proc:
        try:
            yield proc.stdout
            if proc.wait():
                raise OSError("bundle index failed")
        finally:
            proc.stdout.close()
            if proc.poll() is None:
                proc.terminate()


def _mapping(root, index, wanted, version, layout_hash):
    found, sizes = {}, {}
    with _index(root, index) as f:
        header = json.loads(f.readline())
        if header.get("format") != "bucketport-index-2":
            raise ValueError("expected bundle index v2")
        if ((version and header["data_version"] != version)
                or (layout_hash and header["layout_sha256"] != layout_hash)):
            raise ValueError("wrong data or layout version")
        for line in f:
            row = json.loads(line)
            name = row["path"]
            if name not in wanted:
                continue
            if name in found:
                raise ValueError("duplicate index record")
            spans = []
            for shard, start, n, size in row["extents"]:
                if start < 0 or n <= 0 or start+n > size or sizes.setdefault(shard, size) != size:
                    raise ValueError("invalid physical interval")
                spans.append((shard, start, n, size))
            if sum(s[2] for s in spans) != row["bytes"]:
                raise ValueError("invalid byte total")
            found[name] = spans
    if len(found) != len(wanted):
        raise ValueError("missing index entry: "+next(k for k in wanted if k not in found))
    return header, found


def analyze(root, paths, *, index=None, gap=131072, data_version=None, layout_sha256=None):
    """Estimate cold payload reads for one set of hints at a fixed merge gap."""
    paths = _paths(paths)
    header, data = _mapping(root, index, paths, data_version, layout_sha256)
    spans = collections.defaultdict(list)
    for name in paths:
        for obj, start, n, total in data[name]:
            spans[obj].append((start, start+n, total))
    effective = requests = downloaded = 0
    for intervals in spans.values():
        size = intervals[0][2]
        merged = []
        for lo, hi, _ in sorted(intervals):
            if merged and merged[-1][1] >= lo:
                merged[-1][1] = max(merged[-1][1], hi)
            else:
                merged.append([lo,hi])
        used = sum(hi-lo for lo,hi in merged)
        effective += used
        windows = []
        for lo,hi in merged:
            for a in range(lo,hi,8<<20):
                b = min(hi, a+(8<<20))
                if windows:
                    x,y,u = windows[-1]
                    if a-y <= gap and b-x <= min(16<<20, max(4096,2*(u+b-a))):
                        windows[-1] = x,b,u+b-a
                        continue
                windows.append((a,b,b-a))
        full = (size + (16<<20) - 1) // (16<<20)
        if used*5 >= size*4 and size <= 512<<20 and full < len(windows):
            requests += full
            downloaded += size
            continue
        requests += len(windows)
        downloaded += sum(b-a for a,b,_ in windows)
    return dict(files=len(paths), shards=len(spans), data_version=header["data_version"],
                layout_sha256=header["layout_sha256"], useful_bytes=effective, estimated_gets=requests,
                estimated_bytes=downloaded, amplification=downloaded/effective if effective else 1.0)


class _Batches:
    def __init__(self, dataset, root, shards, batch_size, seed, epoch, paths_for,
                 index, rank, world_size, tail, errors, data_version, layout_sha256):
        if min(shards, batch_size, world_size)<1 or not 0<=rank<world_size:
            raise ValueError("invalid shards, batch size or rank")
        if tail not in ("keep","drop","pad"):
            raise ValueError("tail must be keep, drop or pad")
        self.root, self.shards, self.batch_size = root, shards, batch_size
        self.seed, self.epoch, self.offset = seed, epoch, 0
        self.rank, self.world_size, self.tail = rank, world_size, tail
        self.errors = errors
        count = len(dataset)
        if paths_for is None:
            paths_for = getattr(dataset, "paths_for", None)
        if paths_for is None:
            if not isinstance(dataset,(list,tuple)):
                raise ValueError("supply paths_for(i) or a list of sample records")
            paths_for = lambda i: dataset[i]["paths"]
        self.paths = [_paths(paths_for(i)) for i in range(count)]
        if any(not names for names in self.paths):
            raise ValueError("empty sample")
        wanted = collections.Counter(itertools.chain.from_iterable(self.paths))
        # A saved index may still describe a previous publication at this mount.
        target = _virtual(root)
        if index is not None and target is not None:
            live = json.loads(subprocess.check_output(
                ["bucketport","--profile","system","--json","bundle","info","obs:"+target]))
            if ((data_version and data_version != live["data_version"]) or
                    (layout_sha256 and layout_sha256 != live["layout_sha256"])):
                raise ValueError("wrong live bundle version")
            data_version, layout_sha256 = live["data_version"], live["layout_sha256"]
        self.header, mapping = _mapping(root, index, wanted, data_version, layout_sha256)
        if self.header.get("preview"):
            raise ValueError("use a published index for sampling, not a layout preview")
        self.groups = collections.defaultdict(list)
        fingerprint = hashlib.sha256()
        for i, paths in enumerate(self.paths):
            # Weight by bytes amortized over references. A shared calibration
            # file should not force all the samples into a single group.
            weights = collections.Counter()
            for p in paths:
                for shard, _, length, _ in mapping[p]:
                    weights[shard] += length / wanted[p]
            owner = max(sorted(weights), key=weights.get) if weights else ""
            self.groups[owner].append(i)
            fingerprint.update(json.dumps(paths).encode()+b"\n")
        # Sort the hints, never the chosen samples. Avoid cutting a dense
        # shard into unrelated 4096-path requests in shuffled order.
        self.order = {p: (ranges[0][:2] if ranges else ("", 0))
                      for p, ranges in mapping.items()}
        self.identity = [self.header["data_version"],self.header["layout_sha256"],
                         fingerprint.hexdigest(),seed,shards,batch_size,rank,world_size,tail]

    def set_epoch(self, epoch):
        self.epoch, self.offset = epoch, 0

    def state_dict(self, consumed_batches):
        """Use completed optimizer batches, not speculative worker dispatch."""
        if not 0 <= consumed_batches <= len(self):
            raise ValueError("out of range")
        return {"identity":self.identity, "epoch":self.epoch, "offset":self.offset+consumed_batches}

    def load_state_dict(self, state):
        if self.identity != state["identity"] or not 0<=state["offset"]<=self._total():
            raise ValueError("incompatible sampler checkpoint")
        self.epoch, self.offset = state["epoch"], state["offset"]

    def _total(self):
        full, extra = divmod(len(self.paths), self.batch_size*self.world_size)
        if self.tail == "drop" or not extra:
            return full
        return full+int(self.tail=="pad" or extra>self.rank)

    def __len__(self):
        return self._total()-self.offset

    def _plans(self):
        rng = random.Random(f"bp2/{self.seed}/{self.epoch}")
        keys = sorted(self.groups)
        rng.shuffle(keys)
        for pos in range(0,len(keys),self.shards):
            ids = [i for k in keys[pos:pos+self.shards] for i in self.groups[k]]
            rng.shuffle(ids)
            yield ids

    def __iter__(self):
        plans = self._plans()
        current = next(plans, None)
        pos, done, batch = 0, 0, []
        limit = self._total() * self.batch_size
        last = None
        def hint(group, start):
            if not group or self.errors=="off":
                return
            ids = (v for k,v in enumerate(group,start)
                   if k%self.world_size==self.rank and self.offset*self.batch_size<=k//self.world_size<limit)
            names = dict.fromkeys(p for i in ids for p in self.paths[i])
            _send(self.root, sorted(names, key=self.order.get), self.errors)
        hint(current, 0)
        while current is not None:
            following = next(plans, None)
            hint(following, pos+len(current))
            for i in current:
                if pos%self.world_size==self.rank and pos//self.world_size<limit:
                    batch.append(i)
                pos+=1
                last=i
                if len(batch)==self.batch_size:
                    done+=1
                    if done>self.offset:
                        yield batch
                    batch=[]
            current = following
        if done < self._total() and done >= self.offset:
            if self.tail == "pad":
                batch.extend([last]*(self.batch_size-len(batch)))
            if batch:
                yield batch


def shard_batches(dataset, root, *, shards=4, batch_size=32, seed=0, epoch=0,
                  paths_for=None, index=None, rank=0, world_size=1, tail="keep",
                  errors="warn", data_version=None, layout_sha256=None):
    """Map-style batch sampler. Opt in to a new order. Use pad/drop for synchronous DDP."""
    return _Batches(dataset, root, shards, batch_size, seed, epoch, paths_for, index,
                    rank, world_size, tail, errors, data_version, layout_sha256)
