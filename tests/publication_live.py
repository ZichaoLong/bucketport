#!/usr/bin/env python3
"""Check racing bundle publishers through two SSH sessions on an authorized test site."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True)
    parser.add_argument("--host", required=True)
    args = parser.parse_args()
    command = [str(args.binary.resolve()), "--host", args.host]
    root = "bp-publication-" + secrets.token_hex(10)
    with tempfile.TemporaryDirectory() as work:
        work = Path(work)
        (work / "ssh").symlink_to(Path(__file__).with_name("ssh_meter.py").resolve())
        base = dict(os.environ, PATH=str(work) + os.pathsep + os.environ["PATH"],
                    XDG_STATE_HOME=str(work / "state"), BUCKETPORT_TEST_METER=str(work / "meter"))
        def run(*cmd, expect=0, **env):
            result = subprocess.run([*command, *map(str, cmd), "--json"], env=dict(base, **env),
                                    capture_output=True, timeout=100)
            if expect is not None and result.returncode != expect:
                raise RuntimeError(f"{cmd[0]} rc={result.returncode} {result.stderr[:300]!r}")
            return result.returncode, json.loads(result.stdout if result.returncode == 0 else result.stderr)
        def race(key, name, overwrite):
            gate = work / (name + "-gate")
            gate.mkdir()
            sources = [work / (name + str(n)) for n in range(2)]
            for src in sources:
                src.mkdir(exist_ok=True)
                (src / "data").write_text(src.name)
            def publish(src):
                flags = [] if overwrite else ["--remove-source"]
                return run("bundle", "replace" if overwrite else "create", "local:"+str(src), "obs:"+key, *flags, expect=None,
                           BUCKETPORT_TEST_PUBLISH_GATE=str(gate))
            with ThreadPoolExecutor(2) as pool:
                results = list(pool.map(publish, sources))
            assert sorted(r[0] for r in results) == [0, 1], results
            winner = next(i for i, r in enumerate(results) if r[0] == 0)
            loser = 1 - winner
            assert results[loser][1]["error"]["code"] == "conflict", results
            assert (sources[winner]/"data").exists() == overwrite
            assert (sources[loser] / "data").read_text() == sources[loser].name
            flags = [] if overwrite else ["--remove-source"]
            assert run("bundle", "replace" if overwrite else "create", "local:"+str(sources[loser]), "obs:"+key, *flags, expect=1)[1]["error"]["code"] in ("exists", "conflict")
            run("bundle", "abort", "local:"+str(sources[loser]), "obs:"+key)
            assert (sources[loser] / "data").read_text() == sources[loser].name
            dest = work / (name + "-out")
            run("cp", "-r", "obs:"+key, "local:"+str(dest))
            assert (dest / "data").read_text() == sources[winner].name
            return results[winner][1]["generation"]

        try:
            key = root + "/bundle"
            first = race(key, "first", False)
            second = race(key, "replace", True)
            assert first != second
            run("bundle", "retire", key, "--generation", first, expect=1)
            rows = run("ls", key,"--shards")[1]["entries"]
            assert len(rows) == 1 and run("bundle","info",key)[1]["generation"] == second
            src = work / "retry"
            src.mkdir(exist_ok=True)
            (src / "payload").write_text("recover me")
            run("bundle", "replace", "local:"+str(src), "obs:"+key, expect=1,
                BUCKETPORT_TEST_PUBLICATION_FAILURE="after-put")
            gen = run("bundle","info",key)[1]["generation"]
            assert gen != second and (src / "payload").exists()
            result = run("bundle", "replace", "local:"+str(src), "obs:"+key)[1]
            assert result["generation"] == gen and (src / "payload").exists()
            for existing in (False, True):
                src = work / ("cancel-existing" if existing else "cancel-new")
                dst = key if existing else root + "/cancel"
                src.mkdir(exist_ok=True)
                (src / "data").write_text("retain")
                run("bundle", "replace" if existing else "create", "local:"+str(src), "obs:"+dst, expect=1, BUCKETPORT_TEST_PUBLICATION_FAILURE="before-put")
                run("bundle", "abort", "local:"+str(src), "obs:"+dst)
                assert (src / "data").read_text() == "retain"
                if existing:
                    assert run("bundle","info",key)[1]["generation"] == gen
                else:
                    run("bundle","info",dst,expect=1)
                run("bundle", "replace" if existing else "create", "local:"+str(src), "obs:"+dst)
                assert (src / "data").exists()
            # Compete for a single immutable append descriptor. A losing writer
            # must not accidentally retire or modify the winner's parent shards.
            gate = work / "append-gate"
            gate.mkdir()
            batches = [work / ("append" + str(i)) for i in range(2)]
            for batch in batches:
                batch.mkdir()
                (batch / batch.name).write_text(batch.name)
            def add(batch):
                return run("bundle", "append", "local:"+str(batch), "obs:"+key, expect=None,
                           BUCKETPORT_TEST_PUBLISH_GATE=str(gate))
            with ThreadPoolExecutor(2) as pool:
                results = list(pool.map(add, batches))
            assert sorted(x[0] for x in results) == [0, 1], results
            loser = next(batch for batch, state in zip(batches, results) if state[0])
            assert run("bundle","verify",key,"--checksum-data")[1]["verified_files"] == 2
            run("bundle", "abort", "local:"+str(loser), "obs:"+key)
            run("bundle","append","local:"+str(loser),"obs:"+key,expect=1,
                BUCKETPORT_TEST_PUBLICATION_FAILURE="after-put")
            gen = run("bundle","info",key)[1]["generation"]
            assert run("bundle","append","local:"+str(loser),"obs:"+key)[1]["generation"] == gen
            assert run("bundle","verify",key,"--checksum-data")[1]["verified_files"] == 3
            print(json.dumps({"append_race": True, "first_race": True, "overwrite_race": True, "loser_retained": True,
                              "retry_after_lost_ack": True, "abort_before_commit": True, "shared_objects_protected": True}))
        finally:
            for leaf in ("bundle", "cancel"):
                run("rm", "-r", root + "/" + leaf)
            run("rm", "-r", root)


if __name__ == "__main__":
    main()
