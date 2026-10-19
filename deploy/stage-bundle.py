#!/usr/bin/env python3
"""Resume a private bundle without replacing its credentials or operation history."""
import hashlib
import json
import os
from pathlib import Path
import shutil
import stat
import sys
import tempfile


class StageError(ValueError):
    pass


def tree(root):
    if not stat.S_ISDIR(root.lstat().st_mode):
        raise StageError("Bundle must be a real directory")
    for path in root.rglob("*"):
        mode = path.lstat().st_mode
        if not stat.S_ISDIR(mode) and not stat.S_ISREG(mode):
            raise StageError("Bundle must contain only real directories and regular files")


def atomic_copy(source, destination):
    descriptor, temporary = tempfile.mkstemp(prefix=".stage-", dir=destination.parent)
    try:
        with os.fdopen(descriptor, "wb") as handle, source.open("rb") as reader:
            shutil.copyfileobj(reader, handle)
            os.fchmod(handle.fileno(), 0o700 if source.stat().st_mode & 0o100 else 0o600)
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(temporary, destination)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)  # Only our incomplete temporary copy.


def digest(path):
    with path.open("rb") as handle:
        return hashlib.file_digest(handle, "sha256").digest()


def stage_bundle(source, target):
    source, target = Path(source), Path(target)
    tree(source)
    if source == target or source in target.parents or target in source.parents:
        raise StageError("Source and private stage must be separate directories")
    account = source / "minio-account.json"
    original = json.loads(account.read_text())
    required = ("endpoint", "tls", "bucket", "worker_access_key", "worker_secret_key", "policy")
    if any(key not in original for key in required) or not (source / "minio-account").is_file():
        raise StageError("Prepared bundle is incomplete")
    resumed = target.exists() or target.is_symlink()
    if resumed:
        tree(target)
        info = target.stat()
        if info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != 0o700:
            raise StageError("Existing stage must be owned by the current user with mode 0700")
    # Validate everything before writing. Administrator credentials may have been
    # loaded or edited in the private stage; they are deliberately not compared.
    for path in source.rglob("*"):
        relative = path.relative_to(source)
        destination = target / relative
        if not destination.exists():
            continue
        if path.is_dir() != destination.is_dir():
            raise StageError("Existing stage has a conflicting file type: " + str(relative))
        if path.is_dir() or relative == Path("minio-account"):
            continue
        if relative == Path("minio-account.json"):
            current = json.loads(destination.read_text())
            equal = all(current.get(key) == original[key] for key in required)
        else:
            equal = digest(path) == digest(destination)
        if not equal:
            raise StageError("Existing stage belongs to a different or modified bundle; preserved: " + str(relative))
    target.mkdir(mode=0o700, exist_ok=True)
    for path in sorted(source.rglob("*")):
        destination = target / path.relative_to(source)
        if path.is_dir():
            destination.mkdir(mode=0o700, exist_ok=True)
        elif not destination.exists():
            atomic_copy(path, destination)
    # Refresh only the maintenance executable. Keep the old executable by digest
    # so a stage made with a previous utility can resume without losing history.
    tool = target / "minio-account"
    if digest(tool) != digest(source / "minio-account"):
        history = target / ".stage-history" / digest(tool).hex()
        history.mkdir(mode=0o700, parents=True, exist_ok=True)
        previous = history / "minio-account"
        if not previous.exists():
            atomic_copy(tool, previous)
        atomic_copy(source / "minio-account", tool)
    # Also finish ownership/permission setup if the old copy was interrupted
    # between cp and chown. Everything is beneath the checked private directory.
    for path in target.rglob("*"):
        info = path.stat()
        if info.st_uid != os.geteuid() or info.st_gid != os.getegid():
            os.chown(path, os.geteuid(), os.getegid())
        path.chmod(0o700 if path.is_dir() or info.st_mode & 0o100 else 0o600)
    print(("Resuming existing private stage: " if resumed else "Private stage prepared: ") + str(target))


if __name__ == "__main__":
    if os.geteuid() != 0 or len(sys.argv) != 3:
        raise SystemExit("usage: sudo python3 stage-bundle.py PRIVATE_BUNDLE PRIVATE_STAGE")
    try:
        stage_bundle(sys.argv[1], sys.argv[2])
    except StageError as error:
        raise SystemExit(str(error))
    except (OSError, ValueError, KeyError):
        # Never include file contents or credential values in diagnostics.
        raise SystemExit("Private stage validation failed; existing files preserved. Check bundle identity, file types and permissions.")
