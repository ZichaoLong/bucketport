"""Optional helpers for a path-based loader. Python standard library only."""
import contextlib
import json
import os
from pathlib import Path
import random
import socket
import subprocess

FORMAT = "bucketport-order-1"


def _mount(root):
    """Use only the current UID's private record matching this visible FUSE instance."""
    root = Path(root).resolve()
    try:
        table = Path("/proc/self/mountinfo").read_text().splitlines()
    except OSError:
        return None
    best = None
    for line in table:
        left, _, right = line.partition(" - ")
        fields = right.split()
        if len(fields) < 2 or fields[0] != "fuse.bucketport":
            continue
        mount = Path(left.split()[4].replace(r"\040", " ").replace(r"\134", "\\"))
        if not root.is_relative_to(mount) or best and len(mount.parts) <= best[0]:
            continue
        record = {"root": "/", "target": {"profile": "system"},
                  "socket": os.environ.get("BUCKETPORT_PREFETCH_SOCKET", "/run/bucketport-mount/prefetch.sock")}
        name = fields[1]
        if name != "bucketport":
            base = os.environ.get("XDG_RUNTIME_DIR", "")
            directory = Path(base if os.path.isabs(base) else "/tmp") / f"bucketport-mounts-{os.getuid()}"
            if not name.startswith("bucketport-") or "/" in name:
                continue
            stat = directory.lstat()
            if stat.st_uid != os.getuid() or stat.st_mode & 0o777 != 0o700 or directory.is_symlink():
                raise OSError("untrusted mount directory")
            record = json.loads((directory / (name + ".json")).read_text())
            if (record["name"] != name or record["dir"] != str(mount)
                    or record["socket"] != str(directory / (name + ".sock"))):
                raise OSError("mount identity changed")
        virtual = str(Path(record["root"]) / root.relative_to(mount))
        best = len(mount.parts), virtual, record
    return best


def _virtual(root):
    match = _mount(root)
    return match[1] if match else None


def _socket(root):
    match = _mount(root)
    return match[2]["socket"] if match else os.environ.get("BUCKETPORT_PREFETCH_SOCKET", "/run/bucketport-mount/prefetch.sock")


def _entry(root):
    match = _mount(root)
    target = match[2]["target"] if match else {"profile": "system"}
    return ["--host", target["host"]] if target.get("host") else ["--profile", target["profile"]]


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
    address = _socket(root)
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
    args = ["bucketport", *_entry(root), "bundle", "samples", "obs:" + target]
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

__version__ = "6.0.0"
