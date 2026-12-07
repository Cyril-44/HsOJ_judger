"""Filesystem-only release fixtures; no privileged installation or live service."""
import hashlib
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
import subprocess

path = Path(__file__).resolve().parents[2] / "deploy/install-release.py"
spec = importlib.util.spec_from_file_location("install_release", path)
release = importlib.util.module_from_spec(spec)
spec.loader.exec_module(release)


class ReleaseStaging(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="hsoj-release-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.bundle = self.root / "bundle"
        self.bundle.mkdir()
        self.destination = self.root / "new-release"
        self.manifest = {}
        for relative in release.FILES:
            source = self.bundle / relative
            source.parent.mkdir(parents=True, exist_ok=True)
            source.write_bytes(relative.encode())
            self.manifest[relative] = hashlib.sha256(source.read_bytes()).hexdigest()
        (self.bundle / "sha256.json").write_text(json.dumps(self.manifest))

    def test_retains_existing_versions_and_verifies_the_copied_binary(self):
        old = self.root / "old-release"
        old.mkdir()
        (old / "worker").write_bytes(b"previous binary")
        release.stage_release(self.bundle, self.destination)
        self.assertEqual((old / "worker").read_bytes(), b"previous binary")
        self.assertEqual((self.destination / "bin/judge-worker").stat().st_mode & 0o777, 0o755)
        with self.assertRaises(FileExistsError):
            release.stage_release(self.bundle, self.destination)

    def test_verified_stage_can_be_reused_after_rollback(self):
        release.stage_release(self.bundle, self.destination)
        self.assertTrue(release.release_matches(self.bundle, self.destination))
        (self.destination / "bin/judge-worker").write_bytes(b"interrupted copy")
        self.assertFalse(release.release_matches(self.bundle, self.destination))

    def test_changed_payload_symlinks_and_manifest_paths_are_rejected(self):
        (self.bundle / "bin/judge-worker").write_bytes(b"incomplete upload")
        with self.assertRaises(ValueError):
            release.stage_release(self.bundle, self.destination)
        target = self.bundle / "assets/testlib/testlib.h"
        target.unlink()
        target.symlink_to(self.root / "outside")
        with self.assertRaises(ValueError):
            release.stage_release(self.bundle, self.root / "second-release")
        self.manifest["../../outside"] = "0" * 64
        (self.bundle / "sha256.json").write_text(json.dumps(self.manifest))
        with self.assertRaises(ValueError):
            release.stage_release(self.bundle, self.root / "third-release")
        self.assertFalse((self.root / "third-release").exists())


class ReleaseActivation(unittest.TestCase):
    def test_failed_start_restores_previous_pointer_and_retains_both_releases(self):
        with tempfile.TemporaryDirectory(prefix="hsoj-activation-") as temporary:
            root = Path(temporary)
            old, new = root / "old", root / "new"
            old.mkdir()
            new.mkdir()
            (root / "current").symlink_to(old)
            calls = []
            def systemctl(command, check):
                calls.append(command)
                if command[1] == "start" and (root / "current").resolve() == new:
                    raise subprocess.CalledProcessError(1, command)
            with patch.object(release, "ROOT", root), patch.object(release.subprocess, "run", systemctl):
                with self.assertRaises(subprocess.CalledProcessError):
                    release.activate(old, new)
            self.assertEqual((root / "current").resolve(), old)
            self.assertTrue(new.is_dir())
            event = json.loads((root / "release-history.jsonl").read_text())
            self.assertEqual(event["status"], "rolled_back")
            self.assertEqual(calls[-1], ["systemctl", "start", release.UNIT])

    def test_stopped_cutover_failure_restores_pointer_without_starting_old_worker(self):
        with tempfile.TemporaryDirectory(prefix="hsoj-stopped-activation-") as temporary:
            root = Path(temporary)
            old, new = root / "old", root / "new"
            old.mkdir()
            new.mkdir()
            (root / "current").symlink_to(old)
            calls = []
            def systemctl(command, check, **kwargs):
                calls.append(command)
                if command[1] == "show":
                    return subprocess.CompletedProcess(command, 0, "inactive\n" if any("ActiveState" in item for item in command) else "0\n", "")
                if command[1] == "start":
                    raise subprocess.CalledProcessError(1, command)
                return subprocess.CompletedProcess(command, 0, "", "")
            with patch.object(release, "ROOT", root), patch.object(release.subprocess, "run", systemctl):
                with self.assertRaises(subprocess.CalledProcessError):
                    release.activate_stopped(old, new)
            self.assertEqual((root / "current").resolve(), old)
            self.assertTrue(new.is_dir())
            self.assertFalse(any(call[1:] == ["start", release.UNIT] and index > 2 for index, call in enumerate(calls)))
            event = json.loads((root / "release-history.jsonl").read_text())
            self.assertEqual(event["status"], "rolled_back_stopped")
