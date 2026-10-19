#!/usr/bin/env python3
"""Refuse to disable anonymous access on a Redis containing unrelated data."""
import json
from pathlib import Path
import subprocess
import sys

def command(*args):
    return json.loads(subprocess.check_output(["redis-cli", "--json", *args], timeout=5))

try:
    names = json.loads((Path(sys.argv[1]) / "streams.json").read_text())
    # redis-cli prints INFO as raw text even when --json is supplied.
    info = subprocess.check_output(["redis-cli", "--raw", "INFO", "keyspace"], timeout=5).decode()
    if any(line.startswith("db") and not line.startswith("db0:") for line in info.splitlines()):
        raise ValueError("other logical databases in use")
    cursor = "0"
    while True:
        cursor, keys = command("SCAN", cursor, "COUNT", "200")
        cursor = str(cursor)
        if any(key not in (names["JOBS"], names["RESULTS"], names["DEAD"]) and
               not key.startswith(names["IDEMPOTENCY"] + ":") for key in keys):
            raise ValueError("unrelated data present")
        if cursor == "0":
            break
    print("Redis contains only the configured HsOJ stream/idempotency keys")
except (OSError, ValueError, TypeError, KeyError, subprocess.SubprocessError, IndexError):
    raise SystemExit("Redis scope check failed; this plan requires a dedicated HsOJ Redis instance")
