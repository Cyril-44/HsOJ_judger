#!/usr/bin/env python3
"""Install a reviewed Worker release; retain old versions and rollback on failure."""
import argparse
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import time
import uuid

FILES = {"bin/judge-worker", "configs/languages/languages.json", "assets/testlib/testlib.h"}
ROOT = Path("/opt/hsoj-judge")
UNIT = "hsoj-judge.service"


def stage_release(bundle, destination):
    manifest_path = bundle / "sha256.json"
    if manifest_path.is_symlink():
        raise ValueError("manifest must be a regular file")
    manifest = json.loads(manifest_path.read_text())
    if set(manifest) != FILES or any(not isinstance(value, str) or not re.fullmatch(r"[0-9a-f]{64}", value) for value in manifest.values()):
        raise ValueError("unexpected release files or checksums")
    destination.mkdir(mode=0o755, parents=False, exist_ok=False)
    for relative in sorted(FILES):
        source = bundle / relative
        # No source symlinks, including parent directories.
        if any((bundle / parent).is_symlink() for parent in Path(relative).parents) or source.is_symlink():
            raise ValueError("release paths cannot be symlinks")
        descriptor = os.open(source, os.O_RDONLY | os.O_NOFOLLOW)
        with os.fdopen(descriptor, "rb") as handle:
            if not stat.S_ISREG(os.fstat(handle.fileno()).st_mode):
                raise ValueError("release files must be regular")
            target = destination / relative
            target.parent.mkdir(parents=True, exist_ok=True, mode=0o755)
            with target.open("xb") as output:
                shutil.copyfileobj(handle, output)
                output.flush()
                os.fsync(output.fileno())
        if hashlib.sha256(target.read_bytes()).hexdigest() != manifest[relative]:
            raise ValueError("release checksum mismatch")
        target.chmod(0o755 if relative.startswith("bin/") else 0o644)
    (destination / "sha256.json").write_text(json.dumps(manifest, indent=2) + "\n")
    return manifest


def release_matches(bundle, release):
    try:
        expected = json.loads((bundle / "sha256.json").read_text())
        if set(expected) != FILES or json.loads((release / "sha256.json").read_text()) != expected:
            return False
        for relative in FILES:
            path = release / relative
            if any((release / parent).is_symlink() for parent in Path(relative).parents) or path.is_symlink() or not path.is_file():
                return False
            if hashlib.sha256(path.read_bytes()).hexdigest() != expected[relative]:
                return False
        return True
    except (OSError, ValueError, TypeError):
        return False


def point_current(release):
    temporary = ROOT / ("current.next-" + uuid.uuid4().hex)
    temporary.symlink_to(release)
    temporary.replace(ROOT / "current")


def record(previous, release, status):
    event = {"at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "previous": str(previous), "release": str(release), "status": status}
    fd = os.open(ROOT / "release-history.jsonl", os.O_WRONLY | os.O_APPEND | os.O_CREAT | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, "a") as handle:
        handle.write(json.dumps(event) + "\n")
        handle.flush()
        os.fsync(handle.fileno())


def activate(previous, release):
    try:
        subprocess.run(["systemctl", "stop", UNIT], check=True)
        point_current(release)
        subprocess.run(["systemctl", "start", UNIT], check=True)
        # Startup/configuration failures must not leave a restart loop live.
        for _ in range(5):
            time.sleep(1)
            subprocess.run(["systemctl", "is-active", "--quiet", UNIT], check=True)
        record(previous, release, "active")
    except BaseException:
        subprocess.run(["systemctl", "stop", UNIT], check=False)
        point_current(previous)
        subprocess.run(["systemctl", "start", UNIT], check=True)
        record(previous, release, "rolled_back")
        raise


def install(bundle):
    if os.geteuid() != 0:
        raise ValueError("run this reviewed installer with sudo")
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]{0,100}", bundle.name):
        raise ValueError("invalid release name")
    lock = os.open("/run/lock/hsoj-judge-release.lock", os.O_WRONLY | os.O_CREAT | os.O_NOFOLLOW, 0o600)
    with os.fdopen(lock, "w") as handle:
        fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
        previous = (ROOT / "current").resolve(strict=True)
        releases = ROOT / "releases"
        if previous.parent != releases or previous.stat().st_uid != 0:
            raise ValueError("current release must be root-owned under /opt/hsoj-judge/releases")
        subprocess.run(["systemctl", "is-active", "--quiet", UNIT], check=True)
        release = releases / bundle.name
        if release.exists() and not release_matches(bundle, release):
            # Preserve an interrupted or different stage and create a fresh one.
            release = releases / (bundle.name + "-retry-" + uuid.uuid4().hex[:8])
        if not release.exists():
            stage_release(bundle, release)
        if previous == release:
            print("Worker release is already installed and active: " + str(release))
            return
        record(previous, release, "staged")
        activate(previous, release)
        print("Worker updated: " + str(release))
        print("Previous release retained: " + str(previous))
        print("CPU and parallelism settings retained in /etc/hsoj/judge.env")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("bundle", type=Path)
    args = parser.parse_args()
    try:
        install(args.bundle.absolute())
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        raise SystemExit("Release installation stopped: " + str(error))
