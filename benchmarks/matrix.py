"""Deterministic directory fixture, read-only adapters and a portable result table."""
import argparse
import concurrent.futures
import csv
import hashlib
import html
import json
import os
from pathlib import Path
import shutil
import statistics
import subprocess
import tempfile
import time
from urllib.parse import urlsplit


def positive(value):
    n = int(value)
    if n < 1:
        raise argparse.ArgumentTypeError("expected a positive integer")
    return n


def fixture(a):
    root = Path(a.directory)
    root.mkdir()
    with (root / "manifest.jsonl").open("x", encoding="utf-8") as index:
        for i in range(a.count):
            rel = f"{i // 500:05d}/{i:08d}.bin"
            file = root / "data" / rel
            file.parent.mkdir(parents=True, exist_ok=True)
            size = a.size if a.size is not None else (0, 256, 4096, 8192, 32768)[i % 5]
            if size < 0:
                raise ValueError("negative size")
            h = hashlib.sha256()
            with file.open("xb") as f:
                for start in range(0, size, 1 << 20):
                    seed = f"bucketport.v1.{i}.{start}".encode()
                    b = hashlib.shake_128(seed).digest(min(size - start, 1 << 20))
                    h.update(b)
                    f.write(b)
            print(json.dumps([rel, size, h.hexdigest()]), file=index)


def sha(file):
    h = hashlib.sha256()
    with file.open("rb") as f:
        while True:
            data = f.read(1 << 20)
            if not data:
                break
            h.update(data)
    return h.hexdigest()


def run_cmd(*args):
    p = subprocess.run(args, stdin=subprocess.DEVNULL, capture_output=True)
    if p.returncode:
        # Some storage tools include signed URLs in diagnostic output.
        raise RuntimeError(f"transfer program exited with {p.returncode}")


def check(tree, rows):
    expected = {p for p, _, _ in rows}
    actual = set()
    for f in tree.rglob("*"):
        if f.is_symlink():
            raise ValueError("unexpected symbolic link")
        if f.is_file():
            actual.add(f.relative_to(tree).as_posix())
    if actual != expected:
        raise ValueError("directory membership mismatch")
    for p, size, digest in rows:
        f = tree / p
        if f.stat().st_size != size or sha(f) != digest:
            raise ValueError(f"wrong size or SHA-256 at {p}")


def adapter(a, rows):
    root = a.source
    if a.tool == "path":
        return lambda dst: shutil.copytree(root, dst)
    if a.tool in ("bucketport", "shell"):
        if not root.startswith("obs:"):
            raise ValueError("specify an obs: directory")
        args = [a.binary or "bucketport"]
        if a.profile:
            args.extend(["--profile", a.profile])
        if a.host:
            args.extend(["--host", a.host])
        if a.tool == "bucketport":
            return lambda dst: run_cmd(*args, "get", "-r", root,
                                       "local:" + str(dst), "--jobs", str(a.jobs))
        def shell(dst):
            # One shell session per restore. Never interpolate shell control input.
            import shlex
            line = shlex.join(["get", "-r", root, "local:" + str(dst), "--jobs", str(a.jobs), "--json"])
            if "\n" in line or "\r" in line:
                raise ValueError("invalid input")
            p = subprocess.run([*args, "shell"], capture_output=True, text=True,
                               input=line + "\nexit\n")
            if p.returncode or not p.stdout.strip():
                raise RuntimeError("shell restore failed")
            json.loads(p.stdout)
        return shell
    url = urlsplit(root)
    if (url.scheme != "obs" or not url.netloc or not url.path.strip("/")
            or url.username or url.query or url.fragment):
        raise ValueError("specify a dedicated obs://bucket/fixture/ prefix")
    root = root.rstrip("/") + "/"
    if a.tool == "obsutil":
        opts = ["-config=" + a.config] if a.config else []
        return lambda dst: run_cmd(a.binary or "obsutil", "cp", root, str(dst),
                                   "-r", "-flat", "-f", "-j=" + str(a.jobs), "-p=1", *opts)
    if a.tool == "moxing":
        import moxing as mox
        return lambda dst: mox.file.copy_parallel(root, str(dst), threads=a.jobs)
    if a.tool == "sdk":
        # Load the caller's initialized client without accepting credentials as flags.
        import importlib
        if not a.factory:
            raise ValueError("sdk requires --factory module:function")
        mod, fn = a.factory.split(":")
        client = getattr(importlib.import_module(mod), fn)()

        def sdk_copy(dst):
            def get(row):
                name = row[0]
                out = dst / name
                out.parent.mkdir(parents=True, exist_ok=True)
                resp = client.getObject(url.netloc, url.path.strip("/") + "/" + name,
                                        downloadPath=str(out))
                if resp.status >= 300:
                    raise RuntimeError(f"OBS returned HTTP {resp.status}")
            with concurrent.futures.ThreadPoolExecutor(a.jobs) as pool:
                for _ in pool.map(get, rows):
                    pass
        return sdk_copy
    raise ValueError("unknown tool")


def run(a):
    index = Path(a.directory) / "manifest.jsonl"
    digest = sha(index)
    rows = [json.loads(s) for s in index.read_text(encoding="utf-8").splitlines()]
    if not rows:
        raise ValueError("empty fixture")
    for i, (name, size, _) in enumerate(rows):
        if name != f"{i // 500:05d}/{i:08d}.bin" or size < 0:
            raise ValueError("invalid fixture entry")
    copy = adapter(a, rows)
    size = sum(v[1] for v in rows)
    with open(a.results, "a", encoding="utf-8") as records:
        for i in range(a.repeat):
            data = dict(tool=a.tool, label=a.label, fixture=digest, count=len(rows),
                        size=size, jobs=a.jobs if a.tool != "path" else 1, trial=i,
                        verified=False)
            try:
                with tempfile.TemporaryDirectory(dir=a.work) as tmp:
                    dest = Path(tmp) / "restored"
                    t = time.perf_counter()
                    copy(dest)
                    end = time.perf_counter()
                    data["seconds"] = end - t
                    if a.fsync:
                        for rel, _, _ in rows:
                            with (dest / rel).open("rb") as f:
                                os.fsync(f.fileno())
                        data["file_sync_seconds"] = time.perf_counter() - t
                    check(dest, rows)
                    data["verified"] = True
                    data["files_s"] = len(rows) / (end - t)
                    data["MiB_s"] = size / (1 << 20) / (end - t)
            except Exception as exc:
                data["failure"] = type(exc).__name__
                raise
            finally:
                print(json.dumps(data, sort_keys=True), file=records, flush=True)


def report(a):
    rows = [json.loads(s) for f in a.results for s in Path(f).read_text().splitlines()]
    columns = sorted(set().union(*(row.keys() for row in rows)))
    with open(a.output + ".csv", "x", newline="", encoding="utf-8-sig") as f:
        w = csv.DictWriter(f, fieldnames=columns)
        w.writeheader()
        for row in rows:
            w.writerow({k: "'" + v if isinstance(v, str) and v.lstrip().startswith(
                ("=", "+", "-", "@")) else v for k, v in row.items()})
    groups = {}
    for row in rows:
        key = tuple(row[k] for k in ("tool", "label", "count", "fixture", "jobs"))
        groups.setdefault(key, []).append(row)
    with open(a.output + ".html", "x", encoding="utf-8") as f:
        print('<!doctype html><meta charset="utf-8"><title>Bucketport</title>'
              '<style>body{font:16px system-ui;margin:5%}td,th{padding:.65rem;'
              'text-align:right;border-bottom:1px solid #ccc}</style>'
              '<h1>目录恢复</h1><p>仅统计通过逐项 SHA-256 校验的轮次。吞吐和耗时取中位数。</p>'
              '<table><tr><th>工具<th>分组<th>文件数<th>样本<th>并发参数<th>通过'
              '<th>耗时（秒）<th>逐文件同步（秒）<th>文件/秒<th>MiB/s</tr>', file=f)
        for (tool, label, n, sig, jobs), group in sorted(groups.items()):
            valid = [r for r in group if r["verified"]]
            def median(k):
                values = [r[k] for r in valid if k in r]
                return f"{statistics.median(values):.3f}" if values else "—"
            cells = (tool, label, n, sig[:10], jobs, f"{len(valid)}/{len(group)}",
                     *map(median, ("seconds", "file_sync_seconds", "files_s", "MiB_s")))
            print("<tr>" + "".join("<td>" + html.escape(str(x)) + "</td>" for x in cells)
                  + "</tr>", file=f)
        print("</table>", file=f)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    subs = parser.add_subparsers(required=True)
    p = subs.add_parser("prepare")
    p.add_argument("directory")
    p.add_argument("--count", type=positive, default=1000)
    p.add_argument("--size", type=int)
    p.set_defaults(fn=fixture)
    p = subs.add_parser("restore")
    p.add_argument("directory")
    p.add_argument("--tool", choices=("path", "bucketport", "shell", "obsutil", "moxing", "sdk"), required=True)
    p.add_argument("--source", required=True)
    p.add_argument("--results", required=True)
    p.add_argument("--label", default="")
    p.add_argument("--repeat", type=positive, default=3)
    p.add_argument("--jobs", type=positive, default=4)
    p.add_argument("--work")
    p.add_argument("--binary")
    p.add_argument("--config")
    p.add_argument("--factory")
    group = p.add_mutually_exclusive_group()
    group.add_argument("--profile")
    group.add_argument("--host")
    p.add_argument("--fsync", action="store_true")
    p.set_defaults(fn=run)
    p = subs.add_parser("report")
    p.add_argument("results", nargs="+")
    p.add_argument("--output", required=True)
    p.set_defaults(fn=report)
    args = parser.parse_args()
    args.fn(args)


if __name__ == "__main__":
    main()
