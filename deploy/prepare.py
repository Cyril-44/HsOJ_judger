#!/usr/bin/env python3
"""Prepare a private, reviewable deployment bundle; never change live services."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shlex
import shutil
from urllib.parse import urlsplit


def dotenv(path):
    values = {}
    for line in Path(path).read_text().splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        key, separator, raw = line.removeprefix("export ").partition("=")
        if not separator or not re.fullmatch(r"[A-Z][A-Z0-9_]*", key.strip()):
            raise ValueError("invalid environment file")
        words = shlex.split(raw, comments=True)
        if len(words) > 1:
            raise ValueError("quote environment values containing spaces")
        values[key.strip()] = words[0] if words else ""
    return values


def write_private(path, text):
    with path.open("x") as handle:
        handle.write(text)
    path.chmod(0o600)


def environment(values):
    # systemd EnvironmentFile syntax: quoted values, no shell evaluation.
    if any("\n" in value or "\r" in value or "\0" in value for value in values.values()):
        raise ValueError("multiline environment values are unsupported")
    return "".join(key + "=" + json.dumps(value, ensure_ascii=False) + "\n" for key, value in sorted(values.items()))


def parallelism(values):
    selected = set()
    for token in values.get("JUDGE_CPUS", "").split(","):
        match = re.fullmatch(r"(\d+)(?:-(\d+))?", token.strip())
        if not match:
            raise ValueError("explicit CPU IDs or ranges are required")
        first, last = int(match[1]), int(match[2] or match[1])
        if first > last or last > 1023:
            raise ValueError("invalid CPU range")
        selected.update(range(first, last + 1))
    raw = values.get("JUDGE_MAX_CONCURRENT_CASES", "1")
    if not re.fullmatch(r"[0-9]+", raw) or not 1 <= int(raw) <= len(selected):
        raise ValueError("parallelism must be within the configured CPU count")
    return str(int(raw))


def prepare(output, project):
    import yaml

    api = yaml.safe_load((project.parent / "api/config.yaml").read_text())
    worker = dotenv(project / ".env")
    concurrent = parallelism(worker)
    source_redis = worker["REDIS_URL"]
    target = urlsplit(source_redis)
    api_redis = str(api.get("redis_url", "redis://localhost:6379/0"))
    if "://" not in api_redis:
        api_redis = "redis://" + api_redis + "/0"
    api_target = urlsplit(api_redis)
    if (target.hostname not in ("localhost", "127.0.0.1") or target.port != 6379 or
            target.scheme != "redis" or target.path not in ("", "/0") or target.username or target.password or target.query or
            api_target.hostname not in ("localhost", "127.0.0.1") or api_target.port != 6379 or
            api_target.scheme != "redis" or api_target.path not in ("", "/0") or api_target.username or api_target.password or api_target.query):
        raise ValueError("this host plan requires the current anonymous local Redis on port 6379, DB 0")
    minio = api["minio"]
    ssl_value = (worker.get("JUDGE_S3_USE_SSL", "") or "true").lower()
    if ssl_value not in ("true", "1", "t", "false", "0", "f"):
        raise ValueError("invalid worker TLS setting")
    if (worker["JUDGE_S3_ENDPOINT"] != minio["endpoint"] or worker["JUDGE_S3_BUCKET"] != minio["bucket"] or
            (ssl_value in ("true", "1", "t")) != bool(minio.get("use_ssl", False))):
        raise ValueError("API and worker storage targets differ")
    streams = api.get("judge", {})
    names = {"JOBS": streams.get("jobs_stream", "oj:judge:jobs"),
             "RESULTS": streams.get("results_stream", "oj:judge:results"),
             "DEAD": worker.get("JUDGE_DEAD_STREAM", "oj:judge:dead"),
             "IDEMPOTENCY": worker.get("JUDGE_RESULT_IDEMPOTENCY_PREFIX", "oj:idempotency:judge-result")}
    names.update({"READY": names["JOBS"] + ":ready",
                  "PAYLOADS": names["JOBS"] + ":payloads",
                  "SEQUENCE": names["JOBS"] + ":sequence",
                  "ADMITTED": names["JOBS"] + ":admitted:*"})
    for key, value in names.items():
        allowed = r"[A-Za-z0-9:_-]{1,128}" if key != "ADMITTED" else r"[A-Za-z0-9:_-]{1,128}:\*"
        if not re.fullmatch(allowed, value):
            raise ValueError("stream names must be literal ACL-safe keys")
        if key in ("JOBS", "RESULTS") and worker.get("JUDGE_" + key + "_STREAM", value) != value:
            raise ValueError("API and worker stream names differ")
    os.umask(0o077)
    output.mkdir(mode=0o700)  # Refuse overwriting a previous bundle/its credentials.
    passwords = {name: secrets.token_hex(32) for name in ("ADMIN", "API", "JUDGE")}
    acl = (project / "deploy/redis-users.acl.in").read_text()
    for key, value in names.items():
        acl = acl.replace("@" + key + "@", value)
    for key, value in passwords.items():
        acl = acl.replace("@" + key + "_HASH@", hashlib.sha256(value.encode()).hexdigest())
    write_private(output / "redis-users.acl", acl)
    write_private(output / "redis-admin.env", environment({"REDISCLI_AUTH": passwords["ADMIN"]}))
    write_private(output / "api-redis.env", environment({"REDIS_URL": "redis://hsoj-api:" + passwords["API"] + "@127.0.0.1:6379/0"}))
    suffix = secrets.token_hex(6)
    account = "hsoj-judge-" + suffix
    secret = secrets.token_hex(32)
    artifact_api_secret = secrets.token_hex(32)
    write_private(output / "minio-account.json", json.dumps({
        "endpoint": minio["endpoint"], "tls": bool(minio.get("use_ssl", False)), "bucket": minio["bucket"],
        "admin_access_key": minio["access_key"], "admin_secret_key": minio["secret_key"],
        "worker_access_key": account, "worker_secret_key": secret, "policy": account + "-readonly",
    }, indent=2) + "\n")
    write_private(output / "artifact-minio.json", json.dumps({
        "endpoint": minio["endpoint"], "tls": bool(minio.get("use_ssl", False)),
        "bucket": "hsoj-judge-artifacts", "main_bucket": minio["bucket"],
        "admin_access_key": "", "admin_secret_key": "",
        "worker_access_key": account, "worker_secret_key": secret,
        "worker_artifact_policy": account + "-artifact-write",
        "api_access_key": "hsoj-judge-artifact-api",
        "api_secret_key": artifact_api_secret,
        "api_artifact_policy": "hsoj-judge-artifact-api-read",
    }, indent=2) + "\n")
    env = {key: value for key, value in worker.items() if key.startswith("JUDGE_") and value}
    env.update({"REDIS_URL": "redis://hsoj-judge:" + passwords["JUDGE"] + "@127.0.0.1:6379/0",
                "JUDGE_ARTIFACT_BUCKET": "hsoj-judge-artifacts",
                "JUDGE_S3_ACCESS_KEY": account, "JUDGE_S3_SECRET_KEY": secret,
                "JUDGE_S3_USE_SSL": "true" if minio.get("use_ssl", False) else "false",
                "JUDGE_WORK_ROOT": "/var/lib/hsoj-judge-work/worker",
                "JUDGE_OBJECT_CACHE": "/var/lib/hsoj-judge-work/worker/object-cache",
                "JUDGE_COMPILE_CACHE": "/var/lib/hsoj-judge/work/compile-cache",
                "JUDGE_LANGUAGES": "/opt/hsoj-judge/current/configs/languages/languages.json",
                "JUDGE_TESTLIB_DIR": "/opt/hsoj-judge/current/assets/testlib",
                "JUDGE_SANDBOX": "isolate", "JUDGE_ISOLATE": "/usr/bin/isolate",
                "JUDGE_ISOLATE_BOX_BASE": "900", "JUDGE_MAX_CONCURRENT_CASES": concurrent,
                "JUDGE_COMPILE_CACHE_MAX_BYTES": str(256 << 20), "JUDGE_COMPILE_CACHE_MAX_ITEMS": "4096"})
    env.pop("JUDGE_ALLOW_INSECURE_SANDBOX", None)
    env.pop("JUDGE_CONSUMER", None)  # hostname + PID identifies each service instance.
    env.setdefault("JUDGE_MAX_MEMORY_BYTES", str(6 << 30))
    env.setdefault("JUDGE_TOTAL_MEMORY_BUDGET_BYTES", str(8 << 30))
    env.setdefault("JUDGE_OBJECT_CACHE_MAX_BYTES", str(4 << 30))
    env.setdefault("JUDGE_OBJECT_CACHE_MAX_ITEMS", "8192")
    write_private(output / "judge.env", environment(env))
    write_private(output / "streams.json", json.dumps(names) + "\n")
    for name in ("hsoj-judge.service", "hsoj-judge-directories.service", "var-lib-hsoj\\x2djudge.mount", "var-lib-isolate.mount", "api-redis.conf"):
        shutil.copyfile(project / "deploy" / name, output / name)
        (output / name).chmod(0o600)
    release = output / "release"
    (release / "bin").mkdir(parents=True)
    shutil.copyfile(project / "bin/judge-worker", release / "bin/judge-worker")
    (release / "bin/judge-worker").chmod(0o700)
    for relative in ("configs/languages/languages.json", "assets/testlib/testlib.h"):
        destination = release / relative
        destination.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(project / relative, destination)
        destination.chmod(0o600)
    manifest = {str(path.relative_to(release)): hashlib.sha256(path.read_bytes()).hexdigest()
                for path in release.rglob("*") if path.is_file()}
    write_private(output / "release-sha256.json", json.dumps(manifest, indent=2) + "\n")
    print("Private deployment bundle prepared at " + str(output))
    print("No live services or accounts changed. Follow deploy/README.zh-CN.md.")


if __name__ == "__main__":
    import yaml

    parser = argparse.ArgumentParser()
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    try:
        prepare(args.output.absolute(), Path(__file__).resolve().parent.parent)
    except (ValueError, KeyError, OSError, yaml.YAMLError):
        raise SystemExit("Bundle preparation failed; check private config syntax, matching endpoints and a fresh output directory")
