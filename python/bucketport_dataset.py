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
            return "/" + root.relative_to(mount).as_posix().strip("/")
        except ValueError:
            continue
    return None


def prefetch(root, relative_paths, *, wait=False):
    """Submit hints and return the accepted count. Ordinary filesystems need no hints."""
    target = _virtual(root)
    if target is None:
        return 0
    paths = list(map(os.fspath, relative_paths))
    if not paths:
        return 0
    address = os.environ.get("BUCKETPORT_PREFETCH_SOCKET", "/run/bucketport-mount/prefetch.sock")
    message = json.dumps(dict(root=target, paths=paths, wait=wait)).encode()
    with socket.socket(socket.AF_UNIX) as conn:
        conn.connect(address)
        conn.sendall(message + b"\n")
        with conn.makefile("rb") as stream:
            reply = json.load(stream)
    if reply.get("error"):
        raise OSError(reply["error"])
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
    args = ["bucketport", "--profile", "system", "dataset", "samples", target]
    if order is not None:
        args += ["--order", order]
    with subprocess.Popen(args, stdout=subprocess.PIPE, text=True, encoding="utf-8") as proc:
        try:
            yield proc.stdout
            if proc.wait():
                raise OSError("dataset samples failed")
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
    """Write observed sample dicts, including actual scene, frame_ids and relative paths."""
    with open(filename, "x", encoding="utf-8") as out:
        def write(row):
            out.write(json.dumps(row, ensure_ascii=False) + "\n")
        write({"format": FORMAT, "data_version": data_version})
        yield write
