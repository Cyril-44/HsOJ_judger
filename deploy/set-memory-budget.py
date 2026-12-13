#!/usr/bin/env python3
"""Update the installed Worker sandbox memory budget, retaining configuration history."""
import argparse
import os
from pathlib import Path
import re
import shlex
import stat
import subprocess
import tempfile
import time
import uuid

ENV = Path("/etc/hsoj/judge.env")
UNIT = "hsoj-judge.service"
SETTING = re.compile(rb"(?m)^[ \t]*(?:export[ \t]+)?JUDGE_MAX_MEMORY_BYTES[ \t]*=.*$")


def updated_environment(original, budget):
    totals = re.findall(rb"(?m)^[ \t]*(?:export[ \t]+)?JUDGE_TOTAL_MEMORY_BUDGET_BYTES[ \t]*=(.*)$", original)
    total = 8 << 30
    if totals:
        words = shlex.split(totals[-1].decode(), comments=True)
        if len(words) != 1 or not words[0].isdecimal():
            raise ValueError("Invalid JUDGE_TOTAL_MEMORY_BUDGET_BYTES")
        total = int(words[0])
    if budget > total:
        raise ValueError("Increase JUDGE_TOTAL_MEMORY_BUDGET_BYTES before raising the per-sandbox limit")
    setting = b"JUDGE_MAX_MEMORY_BYTES=" + str(budget).encode()
    if SETTING.search(original):
        return SETTING.sub(setting, original)
    return original + (b"\n" if original and not original.endswith(b"\n") else b"") + setting + b"\n"


def write_private(path, content, owner):
    descriptor, temporary = tempfile.mkstemp(prefix=".judge-memory-", dir=path.parent)
    try:
        with os.fdopen(descriptor, "wb") as output:
            os.fchown(output.fileno(), owner.st_uid, owner.st_gid)
            output.write(content)
            output.flush()
            os.fsync(output.fileno())
        os.replace(temporary, path)
    finally:
        Path(temporary).unlink(missing_ok=True)


def restart_worker():
    subprocess.run(["systemctl", "restart", UNIT], check=True)
    for _ in range(3):
        time.sleep(1)
        subprocess.run(["systemctl", "is-active", "--quiet", UNIT], check=True)


def apply(path, budget, restart=restart_worker):
    owner = path.lstat()
    if not stat.S_ISREG(owner.st_mode):
        raise ValueError("Worker environment must be a regular file")
    original = path.read_bytes()
    updated = updated_environment(original, budget)
    if updated == original:
        restart()
        return None
    backup = path.with_name(path.name + ".memory-" + time.strftime("%Y%m%dT%H%M%SZ", time.gmtime()) + "-" + uuid.uuid4().hex[:8] + ".bak")
    descriptor = os.open(backup, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    with os.fdopen(descriptor, "wb") as output:
        output.write(original)
        output.flush()
        os.fsync(output.fileno())
    try:
        write_private(path, updated, owner)
        restart()
    except BaseException:
        write_private(path, original, owner)
        restart()
        raise
    return backup


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--gib", type=int, default=6, choices=range(6, 17))
    parser.add_argument("--apply", action="store_true")
    args = parser.parse_args()
    budget = args.gib << 30
    if not args.apply:
        print(f"Would set JUDGE_MAX_MEMORY_BYTES={budget} ({args.gib} GiB) in {ENV} and restart {UNIT}. Use --apply with sudo.")
        return
    if os.geteuid() != 0:
        raise SystemExit("Run --apply with sudo; the installed environment is root-private.")
    backup = apply(ENV, budget)
    print(f"Worker sandbox memory budget: {args.gib} GiB ({budget} bytes).")
    if backup:
        print(f"Previous environment retained at {backup} (0600).")
        print(f"Rollback: sudo install -o root -g root -m 600 {backup} {ENV} && sudo systemctl restart {UNIT}")


if __name__ == "__main__":
    main()
