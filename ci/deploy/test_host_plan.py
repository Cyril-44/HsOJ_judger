"""Local fixtures for deployment checks; never invoke privileged installation."""
import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import tempfile
import time
import unittest

PROJECT = Path(__file__).resolve().parents[2]


class HostPlan(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix="hsoj-deploy-", dir="/tmp")
        self.root = Path(self.temporary.name)
        self.socket = self.root / "redis.sock"
        self.server = subprocess.Popen(["redis-server", "--port", "0", "--unixsocket", str(self.socket),
                                        "--unixsocketperm", "700", "--save", "", "--appendonly", "no"],
                                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        self.addCleanup(self.cleanup)
        self.cli = shutil.which("redis-cli")
        deadline = time.monotonic() + 5
        while self.run_cli("PING").returncode:
            if time.monotonic() > deadline:
                self.fail("temporary Redis did not start")
            time.sleep(0.02)
        wrapper = self.root / "redis-cli"
        wrapper.write_text("#!/bin/sh\nexec " + shlex.quote(self.cli) + " -s " + shlex.quote(str(self.socket)) + ' "$@"\n')
        wrapper.chmod(0o700)
        self.env = os.environ.copy()
        self.env.pop("REDISCLI_AUTH", None)
        self.env["PATH"] = str(self.root) + os.pathsep + self.env["PATH"]
        (self.root / "streams.json").write_text(json.dumps({"JOBS":"oj:judge:jobs", "RESULTS":"oj:judge:results", "DEAD":"oj:judge:dead", "IDEMPOTENCY":"oj:idempotency:judge-result"}))

    def cleanup(self):
        self.server.terminate()
        self.server.wait(timeout=5)
        self.temporary.cleanup()

    def run_cli(self, *args):
        env = os.environ.copy()
        env.pop("REDISCLI_AUTH", None)
        return subprocess.run([shutil.which("redis-cli"), "-s", str(self.socket), *args], env=env, capture_output=True, timeout=5)

    def check(self, script):
        return subprocess.run(["python3", str(PROJECT / "deploy" / script), str(self.root)], env=self.env, capture_output=True, timeout=5)

    def test_scope_rejects_unrelated_keys_and_databases(self):
        self.run_cli("SET", "oj:idempotency:judge-result:fixture", "1")
        self.assertEqual(self.check("check-redis-scope.py").returncode, 0)
        self.run_cli("SET", "unrelated:private", "fixture")
        self.assertNotEqual(self.check("check-redis-scope.py").returncode, 0)
        self.run_cli("DEL", "unrelated:private")  # Temporary fixture only.
        self.run_cli("-n", "1", "SET", "unrelated:private", "fixture")
        self.assertNotEqual(self.check("check-redis-scope.py").returncode, 0)

    def test_idle_check_rejects_unread_and_pending_deliveries(self):
        for stream, group in (("oj:judge:jobs", "judge-workers"), ("oj:judge:results", "backend-results")):
            self.run_cli("XGROUP", "CREATE", stream, group, "0-0", "MKSTREAM")
        self.assertEqual(self.check("check-queues.py").returncode, 0)
        self.run_cli("XADD", "oj:judge:jobs", "*", "payload", "{}")
        self.assertNotEqual(self.check("check-queues.py").returncode, 0)
        self.run_cli("XREADGROUP", "GROUP", "judge-workers", "fixture", "COUNT", "1", "STREAMS", "oj:judge:jobs", ">")
        self.assertNotEqual(self.check("check-queues.py").returncode, 0)

    def test_unit_dependencies_have_no_boot_cycle(self):
        for path in (PROJECT / "deploy").iterdir():
            if path.suffix in (".service", ".mount"):
                (self.root / path.name).write_text(path.read_text().replace("ExecStart=/opt/hsoj-judge/current/bin/judge-worker", "ExecStart=/usr/bin/true"))
        self.env["SYSTEMD_UNIT_PATH"] = str(self.root) + ":/usr/lib/systemd/system"
        result = subprocess.run(["systemd-analyze", "verify", "--man=no", str(self.root / "hsoj-judge.service"),
                                 str(self.root / "var-lib-isolate.mount"), str(self.root / "var-lib-hsoj\\x2djudge.mount")],
                                env=self.env, capture_output=True, text=True, timeout=15)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotIn("ordering cycle", result.stderr.lower())


if __name__ == "__main__":
    unittest.main()
