"""Read-only local Linux installation receipt check. No client or service calls."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import stat
import sys


def xdg(key, fallback):
    p = Path(os.environ.get(key, ""))
    return p if p.is_absolute() else Path.home() / fallback


def verify(system):
    home = Path.home()
    data = xdg("XDG_DATA_HOME", ".local/share")
    config = xdg("XDG_CONFIG_HOME", ".config")
    base = Path("/var/lib/bucketport-installer") if system else data / "bucketport/installer"
    binary = Path("/usr/local/bin/bucketport") if system else home / ".local/bin/bucketport"
    units = Path("/etc/systemd/system") if system else config / "systemd/user"
    unit = units / "bucketport.service"
    roots = [Path("/usr/local/share/bucketport"), Path("/usr/local/share/man/man1"),
             Path("/usr/share/bash-completion/completions"), Path("/usr/share/zsh/vendor-completions")
             ] if system else [data / "bucketport", data / "man/man1", data / "bash-completion/completions"]
    receipt = base / "install.json"
    owner = 0 if system else os.geteuid()
    if not system and not owner:
        raise ValueError("use the account owning the client, or --system")
    def check(p):
        s = p.lstat()
        if (p.resolve(strict=True) != p or s.st_uid != owner or not stat.S_ISREG(s.st_mode)
                or s.st_mode & 0o022):
            raise ValueError("review path and owner " + str(p))
    check(receipt)
    raw = receipt.read_bytes()
    record = json.loads(raw)
    if record.get("pending"):
        raise ValueError("pending install, verify the original package before retrying")
    files = {binary: record["binary_sha256"], unit: record["unit_sha256"]}
    for kind in ("assets_sha256", "completion_sha256"):
        for name, digest in record[kind].items():
            p = Path(name)
            if (not any(root in p.parents for root in roots) and
                    not (system and p == units / "bucketport-mount.service")) or p in files:
                raise ValueError("unrecognized asset")
            files[p] = digest
    for p, expected in files.items():
        check(p)
        h = hashlib.sha256()
        with p.open("rb") as stream:
            for chunk in iter(lambda: stream.read(1024 * 1024), b""):
                h.update(chunk)
        if h.hexdigest() != expected:
            raise ValueError("file changed " + str(p))
    if raw != receipt.read_bytes() or not os.access(binary, os.X_OK):
        raise ValueError("receipt changed or executable unavailable")
    return dict(schema=1, system=system, checked=len(files), binary_sha256=files[binary])


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("--system", action="store_true")
    try:
        print(json.dumps(verify(cli.parse_args().system)))
    except (OSError, KeyError, TypeError, ValueError) as e:
        sys.exit(str(e))
