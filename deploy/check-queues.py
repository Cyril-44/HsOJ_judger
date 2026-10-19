#!/usr/bin/env python3
"""Check delivery metadata only. Never read job payloads or modify queues."""
import json
from pathlib import Path
import subprocess
import sys

try:
    names = json.loads((Path(sys.argv[1]) / "streams.json").read_text())
    options = ["--user", sys.argv[2]] if len(sys.argv) == 3 else []
    for key, group in (("JOBS", "judge-workers"), ("RESULTS", "backend-results")):
        output = subprocess.check_output(["redis-cli", "--json", *options, "XINFO", "GROUPS", names[key]], timeout=5)
        groups = json.loads(output)
        matching = [entry for entry in groups if entry["name"] == group]
        if len(matching) != 1 or matching[0].get("pending") != 0 or matching[0].get("lag") != 0:
            raise ValueError("queues are busy")
    print("Both HsOJ delivery groups are idle")
except (OSError, ValueError, TypeError, KeyError, subprocess.SubprocessError, IndexError):
    raise SystemExit("Queue check failed or unfinished deliveries remain; do not switch services")
