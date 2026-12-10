#!/usr/bin/env python3
"""Test-only OpenSSH wrapper. Count control bytes and optionally drop one request.
Never record control frames: replies contain short-lived bearer URLs.
"""
import json
import os
import subprocess
import sys
import threading

proc = subprocess.Popen(["/usr/bin/ssh", *sys.argv[1:]], stdin=subprocess.PIPE, stdout=subprocess.PIPE)
totals = {"up": 0, "down": 0, "requests": []}
drop = os.environ.get("BUCKETPORT_TEST_DROP", "")
counts = {}

def upload():
    try:
        for line in sys.stdin.buffer:
            req = json.loads(line)
            op = req["op"]
            counts[op] = counts.get(op, 0) + 1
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
    totals["down"] += len(line)
    sys.stdout.buffer.write(line)
    sys.stdout.buffer.flush()
status = proc.wait()
with open(os.environ["BUCKETPORT_TEST_METER"], "a", encoding="utf-8") as f:
    f.write(json.dumps(totals) + "\n")
sys.exit(status if status >= 0 else 128 - status)
