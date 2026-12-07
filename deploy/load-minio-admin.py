#!/usr/bin/env python3
"""Read the existing server secret privately; do not evaluate shell commands."""
import json
import hashlib
import os
from pathlib import Path
import sys
import tempfile

from prepare import dotenv


def server_environment(path):
    values = {}
    visited = set()
    for _ in range(8):
        path = Path(path)
        if not path.is_absolute() or path.resolve() in visited:
            raise ValueError("invalid or cyclic server environment reference")
        visited.add(path.resolve())
        current = dotenv(path)
        values.update(current)
        reference = current.get("MINIO_CONFIG_ENV_FILE")
        if not reference or Path(reference).resolve() == path.resolve():
            return values
        path = reference
    raise ValueError("too many server environment references")


def load(stage, source=None, env_path="/etc/default/minio"):
    path = Path(stage) / "minio-account.json"
    settings = json.loads(path.read_text())
    if source is not None:
        original = json.loads((Path(source) / "minio-account.json").read_text())
        fields = ("admin_access_key", "admin_secret_key")
        if all(settings.get(key) for key in fields) and any(settings.get(key) != original.get(key) for key in fields):
            print("Reusing administrator credentials already stored in the private stage")
            load_artifact_admin(stage, settings)
            return
    env = server_environment(env_path)
    for name, field in (("MINIO_ROOT_USER", "admin_access_key"), ("MINIO_ROOT_PASSWORD", "admin_secret_key")):
        if env.get(name):
            settings[field] = env[name]
        elif env.get(name + "_FILE"):
            settings[field] = Path(env[name + "_FILE"]).read_text().strip()
        else:
            raise ValueError("root credentials not in the standard environment file")
    previous = path.read_bytes()
    history = path.parent / ".stage-history"
    history.mkdir(mode=0o700, exist_ok=True)
    backup = history / ("admin-" + hashlib.sha256(previous).hexdigest() + ".json")
    if not backup.exists():
        with backup.open("xb") as handle:
            os.fchmod(handle.fileno(), 0o600)
            handle.write(previous)
            handle.flush()
            os.fsync(handle.fileno())
    descriptor, temporary = tempfile.mkstemp(prefix=".admin-", dir=path.parent)
    try:
        with os.fdopen(descriptor, "w") as handle:
            handle.write(json.dumps(settings, indent=2) + "\n")
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(temporary, path)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)  # Only our incomplete temporary write.
    print("Administrator credentials loaded privately from the existing MinIO service configuration")
    load_artifact_admin(stage, settings)


def load_artifact_admin(stage, source_settings):
    path = Path(stage) / "artifact-minio.json"
    if not path.exists():
        return
    artifact = json.loads(path.read_text())
    artifact["admin_access_key"] = source_settings["admin_access_key"]
    artifact["admin_secret_key"] = source_settings["admin_secret_key"]
    previous = path.read_bytes()
    history = path.parent / ".stage-history"
    history.mkdir(mode=0o700, exist_ok=True)
    backup = history / ("artifact-admin-" + hashlib.sha256(previous).hexdigest() + ".json")
    if not backup.exists():
        with backup.open("xb") as handle:
            os.fchmod(handle.fileno(), 0o600)
            handle.write(previous)
            handle.flush()
            os.fsync(handle.fileno())
    descriptor, temporary = tempfile.mkstemp(prefix=".artifact-admin-", dir=path.parent)
    try:
        with os.fdopen(descriptor, "w") as handle:
            handle.write(json.dumps(artifact, indent=2) + "\n")
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(temporary, path)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)


if __name__ == "__main__":
    if os.geteuid() != 0 or len(sys.argv) not in (2, 3):
        raise SystemExit("usage: sudo python3 load-minio-admin.py PRIVATE_BUNDLE [SOURCE_BUNDLE]")
    try:
        load(sys.argv[1], sys.argv[2] if len(sys.argv) == 3 else None)
    except (ValueError, OSError, KeyError):
        raise SystemExit("Cannot read the existing administrator credential source; no service configuration changed")
