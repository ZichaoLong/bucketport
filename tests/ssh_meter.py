#!/usr/bin/env python3
"""Test-only OpenSSH wrapper. Count control bytes and optionally drop one request.
Never record control frames: replies contain short-lived bearer URLs.
"""
import json
import os
import subprocess
import sys
import threading
import time
from pathlib import Path

proc = subprocess.Popen(["/usr/bin/ssh", *sys.argv[1:]], stdin=subprocess.PIPE, stdout=subprocess.PIPE)
totals = {"up": 0, "down": 0, "requests": []}
drop = os.environ.get("BUCKETPORT_TEST_DROP", "")
counts = {}
publish_requests = set()
publish_key = None
gate = os.environ.get("BUCKETPORT_TEST_PUBLISH_GATE")
failure = os.environ.get("BUCKETPORT_TEST_PUBLICATION_FAILURE", "")

def upload():
    global publish_key
    try:
        for line in sys.stdin.buffer:
            req = json.loads(line)
            op = req["op"]
            counts[op] = counts.get(op, 0) + 1
            key = req.get("path", "")
            if op == "put" and (key.endswith("/.bucketport-dataset.json") or "/.bucketport-data/revisions/" in key):
                publish_requests.add(req["seq"])
                publish_key = key
                if failure == "before-put":
                    proc.terminate()
                    break
            if failure == "after-put" and op == "stat" and publish_key == key:
                proc.terminate()
                break
            if drop == f"{op}:{counts[op]}":
                proc.terminate()
                break
            totals["requests"].append([op, req.get("number")])
            totals["up"] += len(line)
            proc.stdin.write(line)
            proc.stdin.flush()
    except (BrokenPipeError, OSError):
        pass
    finally:
        try:
            proc.stdin.close()
        except BrokenPipeError:
            pass

thread = threading.Thread(target=upload, daemon=True)
thread.start()
for line in proc.stdout:
    if gate:
        response = json.loads(line)
        if response.get("seq") in publish_requests and "ticket" in response:
            # Release both clients only after both create-only tickets exist.
            Path(gate, str(os.getpid())).touch()
            deadline = time.monotonic() + 40
            while len(list(Path(gate).iterdir())) < 2:
                if time.monotonic() > deadline:
                    proc.terminate()
                    raise RuntimeError("timed out waiting for both publication tickets")
                time.sleep(.025)
    totals["down"] += len(line)
    sys.stdout.buffer.write(line)
    sys.stdout.buffer.flush()
status = proc.wait()
with open(os.environ["BUCKETPORT_TEST_METER"], "a", encoding="utf-8") as f:
    f.write(json.dumps(totals) + "\n")
sys.exit(status if status >= 0 else 128 - status)
