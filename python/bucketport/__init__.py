"""Optional helpers for a path-based loader. Python standard library only."""
import contextlib
import json
import os
from pathlib import Path
import random
import socket
import subprocess

FORMAT = "bucketport-order-1"


def _virtual(root):
    """Translate a local FUSE path, including a non-default mount point."""
    root = Path(root).resolve()
    try:
        table = Path("/proc/self/mountinfo").read_text().splitlines()
    except OSError:
        return None
    for line in reversed(table):
        left, _, right = line.partition(" - ")
        if right.split()[:1] != ["fuse.bucketport"]:
            continue
        mount = Path(left.split()[4].replace(r"\040", " ").replace(r"\134", "\\"))
        try:
            return "/" + "/".join(root.relative_to(mount).parts)
        except ValueError:
            continue
    return None


def _hints(relative_paths, directories, ranges):
    from .layout import _safe
    def names(values):
        if isinstance(values, (str, os.PathLike)):
            values = [values]
        return list(dict.fromkeys(_safe(Path(p).as_posix()) for p in values))
    paths, dirs = names(relative_paths), names(directories)
    byte_ranges = {}
    for path, offset, length in ranges:
        if (type(offset) is not int or type(length) is not int or offset < 0
                or length <= 0 or offset + length >= 2**63):
            raise ValueError("expected a nonnegative byte offset and a positive length")
        path = _safe(Path(path).as_posix())
        byte_ranges[path, offset, length] = None
    if set(dirs).intersection(paths) or set(dirs).intersection(r[0] for r in byte_ranges):
        raise ValueError("choose either a directory or a file for each path")
    return paths, dirs, list(byte_ranges)


def prefetch(root, relative_paths=(), *, directories=(), ranges=(), wait=False):
    """Hint whole files, directory metadata or (path, byte offset, length)."""
    target = _virtual(root)
    if target is None:
        return 0
    paths, dirs, spans = _hints(relative_paths, directories, ranges)
    byte_ranges = [dict(path=p, offset=o, length=n) for p, o, n in spans]
    count = len(paths) + len(dirs) + len(spans)
    if not count:
        return 0
    address = os.environ.get("BUCKETPORT_PREFETCH_SOCKET", "/run/bucketport-mount/prefetch.sock")
    message = json.dumps(dict(root=target, paths=paths, directories=dirs, ranges=byte_ranges, wait=wait)).encode()
    if count > 4096 or len(message) >= 1 << 20:
        raise ValueError("prefetch accepts up to 4096 hints and 1 MiB per call")
    with socket.socket(socket.AF_UNIX) as conn:
        conn.settimeout(None if wait else 10)
        conn.connect(address)
        conn.sendall(message + b"\n")
        with conn.makefile("rb") as stream:
            reply = json.load(stream)
    if reply.get("error"):
        raise OSError(reply["error"])
    if reply.get("accepted") != count:
        raise OSError("the mount did not accept all prefetch hints")
    return reply["accepted"]


@contextlib.contextmanager
def _records(root, manifest, order):
    if manifest is not None:
        if order is not None:
            raise ValueError("choose a local manifest or a remote order")
        with open(manifest, encoding="utf-8") as file:
            yield file
        return
    target = _virtual(root)
    if target is None:
        raise ValueError("supply the exported JSONL manifest for a local or NFS directory")
    args = ["bucketport", "--profile", "system", "bundle", "samples", "obs:" + target]
    if order is not None:
        args += ["--order", order]
    with subprocess.Popen(args, stdout=subprocess.PIPE, text=True, encoding="utf-8") as proc:
        try:
            yield proc.stdout
            if proc.wait():
                raise OSError("bundle samples failed")
        finally:
            proc.stdout.close()
            if proc.poll() is None:
                proc.terminate()


def samples(root, *, manifest=None, order=None, seed=0, epoch=0, window=1, data_version=None):
    """Replay exact records at window=1. Shuffle consecutive windows at larger values."""
    if window < 1:
        raise ValueError("window must be positive")
    rng = random.Random(f"{seed}/{epoch}")
    with _records(root, manifest, order) as stream:
        header = json.loads(stream.readline())
        if header.get("format") != FORMAT or not header.get("data_version"):
            raise ValueError("invalid sampling manifest")
        if data_version is not None and header["data_version"] != data_version:
            raise ValueError("sampling manifest belongs to another data version")
        group = []
        for line in stream:
            group.append(json.loads(line))
            if len(group) == window:
                rng.shuffle(group)
                yield from group
                group.clear()
        rng.shuffle(group)
        yield from group


@contextlib.contextmanager
def record_order(filename, data_version):
    """Write observed sample dicts, including id, relative paths and optional meta."""
    with open(filename, "x", encoding="utf-8") as out:
        def write(row):
            out.write(json.dumps(row, ensure_ascii=False) + "\n")
        write({"format": FORMAT, "data_version": data_version})
        yield write


def trace(filename, data_version):
    """Return a context manager for writing actual selections with optional meta."""
    return record_order(filename, data_version)


from .training import analyze, buffered, cache_stats, lookahead, shard_batches

__version__ = "2.3.0"
