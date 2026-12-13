"""Local fixtures for our deployment scripts; no root or live services needed."""
import hashlib
import importlib.util
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import Mock

DEPLOY = Path(__file__).resolve().parents[2] / "deploy"
sys.path.insert(0, str(DEPLOY))


def module(name, filename):
    spec = importlib.util.spec_from_file_location(name, DEPLOY / filename)
    result = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(result)
    return result


stage = module("stage_bundle", "stage-bundle.py")
admin = module("load_minio_admin", "load-minio-admin.py")
prepare = module("prepare_bundle", "prepare.py")
memory = module("memory_budget", "set-memory-budget.py")


class MemoryBudgetConfiguration(unittest.TestCase):
    def test_budget_above_worker_total_rejected_before_restart(self):
        with tempfile.TemporaryDirectory(prefix="hsoj-memory-") as directory:
            path = Path(directory) / "judge.env"
            restart = Mock()
            for original in (b"", b'JUDGE_TOTAL_MEMORY_BUDGET_BYTES="8589934592"\n'):
                path.write_bytes(original)
                with self.assertRaisesRegex(ValueError, "JUDGE_TOTAL_MEMORY_BUDGET_BYTES"):
                    memory.apply(path, 9 << 30, restart)
                self.assertEqual(path.read_bytes(), original)
                restart.assert_not_called()
            path.write_bytes(b'JUDGE_TOTAL_MEMORY_BUDGET_BYTES="10737418240"\n')
            memory.apply(path, 9 << 30, restart)
            restart.assert_called_once_with()

    def test_updates_only_budget_and_retains_private_backup(self):
        with tempfile.TemporaryDirectory(prefix="hsoj-memory-") as directory:
            path = Path(directory) / "judge.env"
            original = b'# existing settings\nREDIS_URL="fixture-only"\nJUDGE_CPUS=2,4\nJUDGE_MAX_MEMORY_BYTES=1073741824\n'
            path.write_bytes(original)
            restart = Mock()
            backup = memory.apply(path, 6 << 30, restart)
            self.assertEqual(path.read_bytes(), original.replace(b"1073741824", b"6442450944"))
            self.assertEqual(backup.read_bytes(), original)
            self.assertEqual(backup.stat().st_mode & 0o777, 0o600)
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
            restart.assert_called_once_with()

    def test_failed_restart_restores_original_configuration(self):
        with tempfile.TemporaryDirectory(prefix="hsoj-memory-") as directory:
            path = Path(directory) / "judge.env"
            original = b'JUDGE_CPUS=2\nJUDGE_MAX_MEMORY_BYTES=1073741824\n'
            path.write_bytes(original)
            restart = Mock(side_effect=[RuntimeError("fixture startup failure"), None])
            with self.assertRaises(RuntimeError):
                memory.apply(path, 6 << 30, restart)
            self.assertEqual(path.read_bytes(), original)
            self.assertEqual(restart.call_count, 2)
            self.assertEqual(len(list(Path(directory).glob("*.bak"))), 1)

    def test_missing_and_duplicate_settings(self):
        self.assertEqual(memory.updated_environment(b"JUDGE_CPUS=2", 6 << 30), b"JUDGE_CPUS=2\nJUDGE_MAX_MEMORY_BYTES=6442450944\n")
        duplicate = b"JUDGE_MAX_MEMORY_BYTES=1\nexport JUDGE_MAX_MEMORY_BYTES=2\n"
        self.assertEqual(memory.updated_environment(duplicate, 6 << 30), b"JUDGE_MAX_MEMORY_BYTES=6442450944\n" * 2)


class ParallelConfiguration(unittest.TestCase):
    def test_preserves_explicit_parallelism_and_cpu_ranges(self):
        self.assertEqual(prepare.parallelism({"JUDGE_CPUS": "2,4-6", "JUDGE_MAX_CONCURRENT_CASES": "4"}), "4")
        self.assertEqual(prepare.parallelism({"JUDGE_CPUS": "2,4-6"}), "1")

    def test_rejects_invalid_or_overcommitted_cpu_settings(self):
        for cpus, count in [("", "1"), ("1,,2", "1"), ("2-1", "1"), ("1024", "1"), ("1,1", "2"), ("1,2", "3"), ("1", "0")]:
            with self.subTest(cpus=cpus, count=count), self.assertRaises(ValueError):
                prepare.parallelism({"JUDGE_CPUS": cpus, "JUDGE_MAX_CONCURRENT_CASES": count})


class StageResume(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="hsoj-stage-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.source = self.root / "source"
        self.target = self.root / "stage"
        self.source.mkdir(mode=0o700)
        self.settings = dict(endpoint="127.0.0.1:9000", tls=False, bucket="fixture",
                             worker_access_key="fixture-worker", worker_secret_key="fixture-worker-secret",
                             policy="fixture-policy", admin_access_key="original-admin", admin_secret_key="original-secret")
        (self.source / "minio-account.json").write_text(json.dumps(self.settings))
        (self.source / "minio-account").write_bytes(b"fixture utility v1")
        (self.source / "minio-account").chmod(0o700)
        (self.source / "judge.env").write_text('JUDGE_S3_SECRET_KEY="fixture-worker-secret"\n')
        (self.source / "release").mkdir()
        (self.source / "release/worker").write_bytes(b"fixture release")
        self.env = self.root / "minio.env"
        self.env.write_text('MINIO_ROOT_USER="loaded-admin"\nMINIO_ROOT_PASSWORD="loaded-secret"\n')

    def test_repeat_preserves_credentials_journal_and_old_utility(self):
        stage.stage_bundle(self.source, self.target)
        admin.load(self.target, self.source, self.env)
        credentials = (self.target / "minio-account.json").read_bytes()
        log = self.target / "minio-account.json.operations.jsonl"
        log.write_text('{"action":"identity_created"}\n')
        (self.source / "minio-account").write_bytes(b"fixture utility v2")
        for _ in range(2):
            stage.stage_bundle(self.source, self.target)
            admin.load(self.target, self.source, self.root / "unavailable.env")
        self.assertEqual((self.target / "minio-account.json").read_bytes(), credentials)
        self.assertEqual(log.read_text(), '{"action":"identity_created"}\n')
        self.assertEqual((self.target / "minio-account").read_bytes(), b"fixture utility v2")
        old_hash = hashlib.sha256(b"fixture utility v1").hexdigest()
        self.assertEqual((self.target / ".stage-history" / old_hash / "minio-account").read_bytes(), b"fixture utility v1")
        self.assertEqual((self.target / "minio-account.json").stat().st_mode & 0o777, 0o600)
        self.assertEqual((self.target / "minio-account").stat().st_mode & 0o777, 0o700)

    def test_interrupted_copy_and_admin_write_can_resume(self):
        self.target.mkdir(mode=0o700)
        (self.target / "minio-account.json").write_text(json.dumps(self.settings))
        (self.target / "minio-account.next").write_text("previous incomplete write")
        stage.stage_bundle(self.source, self.target)
        admin.load(self.target, self.source, self.env)
        self.assertEqual((self.target / "release/worker").read_bytes(), b"fixture release")
        self.assertEqual(json.loads((self.target / "minio-account.json").read_text())["admin_access_key"], "loaded-admin")
        self.assertEqual((self.target / "minio-account.next").read_text(), "previous incomplete write")

    def test_aistor_referenced_configuration_and_secret_files(self):
        credentials = self.root / "config.env"
        secret = self.root / "password"
        secret.write_text("fixture-file-secret\n")
        credentials.write_text('export MINIO_ROOT_USER="fixture-file-admin"\nMINIO_ROOT_PASSWORD_FILE="' + str(secret) + '"\n')
        self.env.write_text('MINIO_CONFIG_ENV_FILE="' + str(credentials) + '"\n')
        stage.stage_bundle(self.source, self.target)
        admin.load(self.target, self.source, self.env)
        settings = json.loads((self.target / "minio-account.json").read_text())
        self.assertEqual(settings["admin_access_key"], "fixture-file-admin")
        self.assertEqual(settings["admin_secret_key"], "fixture-file-secret")
        self.assertEqual(settings["worker_secret_key"], self.settings["worker_secret_key"])

    def test_cyclic_server_configuration_is_rejected_without_changes(self):
        other = self.root / "other.env"
        self.env.write_text('MINIO_CONFIG_ENV_FILE="' + str(other) + '"\n')
        other.write_text('MINIO_CONFIG_ENV_FILE="' + str(self.env) + '"\n')
        stage.stage_bundle(self.source, self.target)
        original = (self.target / "minio-account.json").read_bytes()
        with self.assertRaises(ValueError):
            admin.load(self.target, self.source, self.env)
        self.assertEqual((self.target / "minio-account.json").read_bytes(), original)

    def test_conflicts_fail_before_replacing_any_files(self):
        stage.stage_bundle(self.source, self.target)
        (self.source / "minio-account").write_bytes(b"fixture utility v2")
        for field in ("worker_secret_key", "worker_access_key", "bucket", "policy"):
            changed = self.settings | {field: "different"}
            (self.target / "minio-account.json").write_text(json.dumps(changed))
            with self.assertRaises(stage.StageError):
                stage.stage_bundle(self.source, self.target)
            self.assertEqual((self.target / "minio-account").read_bytes(), b"fixture utility v1")
            self.assertEqual(json.loads((self.target / "minio-account.json").read_text()), changed)
        (self.target / "minio-account.json").write_text(json.dumps(self.settings))
        (self.target / "judge.env").write_text("different Redis credentials")
        with self.assertRaises(stage.StageError):
            stage.stage_bundle(self.source, self.target)
        self.assertEqual((self.target / "minio-account").read_bytes(), b"fixture utility v1")

    def test_rejects_symbolic_links_and_public_stage(self):
        self.target.symlink_to(self.source, target_is_directory=True)
        with self.assertRaises(stage.StageError):
            stage.stage_bundle(self.source, self.target)
        self.target.unlink()  # Temporary fixture only.
        self.target.mkdir(mode=0o755)
        self.target.chmod(0o755)
        with self.assertRaises(stage.StageError):
            stage.stage_bundle(self.source, self.target)
        self.target.chmod(0o700)
        (self.target / "minio-account.json").symlink_to(self.source / "minio-account.json")
        with self.assertRaises(stage.StageError):
            stage.stage_bundle(self.source, self.target)


if __name__ == "__main__":
    unittest.main()
