"""Portable layouts. Sort on disk, keep one inventory and one record in memory."""
import contextlib
import gzip
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import sqlite3
import struct
import tempfile

_MAGIC = b"BPLAY2\r\n"
_HEADER = struct.Struct("<8sQ32sQ")
_ID = struct.Struct("<I")


def _safe(p):
    if (not isinstance(p, str) or not p or len(p.encode()) > 4096
            or any(t in ("", ".", "..") for t in p.split("/"))
            or "\\" in p or any(ord(c) < 32 or ord(c) == 127 for c in p)):
        raise ValueError(f"invalid relative path {p!r}")
    return p


def _natural(value):
    def number(m):
        raw = m.group()
        d = raw.lstrip("0")
        return f"\x02{len(d):04x}{d}{len(raw):04x}"
    return re.sub("[0-9]+", number, value)


def _key(items):
    if not isinstance(items, (list, tuple)) or not items:
        raise ValueError("expected a nonempty tuple of strings or signed integers")
    result = []
    for x in items:
        if type(x) is int and -(2**63) <= x < 2**63:
            result.append(f"I{x + 2**63:016x}")
        elif (isinstance(x, str) and len(x.encode()) <= 4096 and "\\" not in x
              and not any(ord(c) < 32 or ord(c) == 127 for c in x)):
            result.append("S" + _natural(x) + "\x01")
        else:
            raise ValueError("invalid layout key component")
    data = "".join(result).encode()
    if len(data) > 12000:
        raise ValueError("layout key too long")
    return data


def _walk(root):
    root = Path(root)
    if not root.is_dir():
        raise NotADirectoryError(root)
    def failed(err):
        raise err
    for base, dirs, names in os.walk(root, onerror=failed):
        dirs.sort()
        for d in dirs:
            if (Path(base) / d).is_symlink():
                raise ValueError("directory link in source")
        for name in sorted(names):
            p = Path(base) / name
            if p.is_symlink() or not p.is_file():
                raise ValueError(f"unsupported file {p}")
            yield _safe(p.relative_to(root).as_posix())


def _check_destination(root, dst):
    if Path(root).resolve() in Path(dst).resolve().parents:
        raise ValueError("write the layout outside the input tree")


def _text(p, mode):
    opener = gzip.open if str(p).endswith(".gz") else open
    return opener(p, mode+"t", encoding="utf-8", newline="\n")


def records(filename):
    """Stream validated JSONL or JSONL.gz records."""
    with _text(filename, "r") as f:
        for i, line in enumerate(f, 1):
            row = json.loads(line)
            if set(row) != {"path", "key"}:
                raise ValueError(f"invalid layout line {i}")
            _safe(row["path"])
            _key(row["key"])
            yield row


def _write(rows, output):
    with _text(output, "x") as f:
        try:
            for row in rows:
                _safe(row["path"])
                _key(row["key"])
                f.write(json.dumps(row, ensure_ascii=False, separators=(",", ":"))+"\n")
        except BaseException:
            f.close()
            Path(output).unlink()
            raise


def build(root, key, output):
    """key(PurePosixPath) returns a tuple or None to keep default placement."""
    _check_destination(root, output)
    def rows():
        for path in _walk(root):
            value = key(PurePosixPath(path))
            if value is not None:
                yield {"path": path, "key": value}
    _write(rows(), output)


def convert(source, output):
    _write(records(source), output)


@contextlib.contextmanager
def _catalog(root):
    with tempfile.TemporaryDirectory(prefix="bp-layout-") as tmp:
        with contextlib.closing(sqlite3.connect(os.path.join(tmp, "files"))) as db:
            db.execute("pragma temp_store=FILE")
            db.execute("create table src (p text, parent text, name text)")
            db.executemany("insert into src values(?,?,?)",
                           ((p, p.rpartition("/")[0], p.rpartition("/")[2]) for p in _walk(root)))
            db.execute("create table files (id integer primary key, p text unique, k blob)")
            db.execute("insert into files(p) select p from src order by parent,name")
            h = hashlib.sha256()
            count = 0
            for count, (name,) in enumerate(db.execute("select p from files order by id"), 1):
                h.update(name.encode() + b"\x00")
            if count > 0x7fffffff:
                raise ValueError("use JSONL for more than 2147483647 files")
            yield db, count, h.digest()


def compile(source, root, output):
    """Compile the arrangement only. The caller retains its original recipe."""
    _check_destination(root, output)
    with _catalog(root) as (db, count, digest):
        n = 0
        for row in records(source):
            q = db.execute("update files set k=? where p=? and k is null",
                           (_key(row["key"]), row["path"]))
            if q.rowcount != 1:
                raise ValueError("unknown or repeated file: " + row["path"])
            n += 1
        h = hashlib.sha256()
        with open(output, "xb") as f:
            def emit(data):
                f.write(data)
                h.update(data)
            emit(_HEADER.pack(_MAGIC, count, digest, n))
            prev = None
            for num, key in db.execute("select id,k from files where k is not null order by k,id"):
                emit(_ID.pack(num | (0x80000000 if key != prev else 0)))
                prev = key
            f.write(h.digest())


def export(source, root, output):
    """Recover the equivalent explicit groups, including the default fallback."""
    _check_destination(root, output)
    def rows():
        with _catalog(root) as (db, count, digest), open(source, "rb") as f:
            def read(n):
                b = f.read(n)
                if len(b) != n:
                    raise ValueError("truncated binary layout")
                return b
            head = read(_HEADER.size)
            magic, n, names, size = _HEADER.unpack(head)
            if magic != _MAGIC or n != count or names != digest or size > n:
                raise ValueError("layout inventory differs")
            h = hashlib.sha256(head)
            group = 0
            for _ in range(size):
                data = read(4)
                h.update(data)
                v, = _ID.unpack(data)
                group += v >> 31
                i = v & 0x7fffffff
                if not group or db.execute("update files set k=1 where id=? and k is null", (i,)).rowcount != 1:
                    raise ValueError("duplicate or invalid file number")
                name, = db.execute("select p from files where id=?", (i,)).fetchone()
                yield {"path": name, "key": [group]}
            if read(32) != h.digest() or f.read(1):
                raise ValueError("binary layout checksum failed")
    _write(rows(), output)
