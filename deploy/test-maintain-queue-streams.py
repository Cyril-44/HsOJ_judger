#!/usr/bin/env python3
"""Integration tests against a disposable local Redis 8.0.5 instance."""
import json
from pathlib import Path
import socket
import subprocess
import tempfile
import time
import unittest

DEPLOY = Path(__file__).resolve().parent
CLI = DEPLOY / 'maintain-queue-streams.py'
JOBS = 'oj:judge:jobs'
RESULTS = 'oj:judge:results'


class StreamMaintenanceTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        if not all(shutil_which(x) for x in ('redis-server', 'redis-cli')):
            raise unittest.SkipTest('redis-server and redis-cli are required')
        cls.temp = tempfile.TemporaryDirectory(prefix='hsoj-stream-maintenance-')
        sock = socket.socket()
        sock.bind(('127.0.0.1', 0))
        cls.port = sock.getsockname()[1]
        sock.close()
        cls.server = subprocess.Popen([
            'redis-server', '--bind', '127.0.0.1', '--port', str(cls.port),
            '--save', '', '--appendonly', 'no', '--dir', cls.temp.name,
            '--protected-mode', 'yes', '--loglevel', 'warning',
        ], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        cls.base = ['redis-cli', '--json', '-h', '127.0.0.1', '-p', str(cls.port)]
        deadline = time.monotonic() + 5
        while time.monotonic() < deadline:
            try:
                cls.redis('PING')
                break
            except (subprocess.SubprocessError, ValueError):
                time.sleep(.05)
        else:
            raise RuntimeError('disposable Redis did not start')
        version = cls.redis('INFO', 'server')
        if 'redis_version:8.0.5' not in version:
            raise unittest.SkipTest('these integration tests require Redis 8.0.5')

    @classmethod
    def tearDownClass(cls):
        if hasattr(cls, 'server'):
            cls.call('SHUTDOWN', 'NOSAVE', check=False)
            try:
                cls.server.wait(timeout=2)
            except subprocess.TimeoutExpired:
                cls.server.terminate()
                cls.server.wait(timeout=2)
            cls.temp.cleanup()

    @classmethod
    def call(cls, *args, check=True):
        proc = subprocess.run(cls.base + list(args), text=True, capture_output=True,
                              timeout=10, check=check)
        return proc.stdout.strip()

    @classmethod
    def redis(cls, *args):
        out = cls.call(*args)
        try:
            return json.loads(out)
        except json.JSONDecodeError:
            return out

    def setUp(self):
        self.call('FLUSHDB')

    def append_many(self, key, count, payload_size=0):
        # Pipelining keeps setup fast without depending on a global redis.conf.
        payload = b'x' * payload_size
        with socket.create_connection(('127.0.0.1', self.port), timeout=3) as sock:
            sock_file = sock.makefile('rwb')
            for index in range(1, count + 1):
                if payload_size:
                    sock_file.write(f'*5\r\n$4\r\nXADD\r\n${len(key)}\r\n{key}\r\n${len(str(index)) + 2}\r\n{index}-0\r\n$7\r\npayload\r\n${payload_size}\r\n'.encode())
                    sock_file.write(payload + b'\r\n')
                else:
                    sock_file.write(f'*5\r\n$4\r\nXADD\r\n${len(key)}\r\n{key}\r\n${len(str(index)) + 2}\r\n{index}-0\r\n$5\r\nvalue\r\n${len(str(index))}\r\n{index}\r\n'.encode())
            sock_file.flush()
            for _ in range(count):
                line = sock_file.readline()
                if not line.startswith(b'$'):
                    self.fail('XADD failed while building test stream')
                length = int(line[1:])
                sock_file.read(length + 2)

    def create_group(self, key, group, start='0-0'):
        self.call('XGROUP', 'CREATE', key, group, start)

    def run_cli(self, *args):
        proc = subprocess.run(['python3', str(CLI), '--port', str(self.port), *args],
                              text=True, capture_output=True, timeout=20)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        return json.loads(proc.stdout)

    def test_pending_and_unread_entries_are_preserved_for_every_group(self):
        self.append_many(JOBS, 5000)
        self.create_group(JOBS, 'judge-workers')
        self.create_group(JOBS, 'audit-reader')
        self.call('XREADGROUP', 'GROUP', 'judge-workers', 'worker-a', 'COUNT', '1',
                  'STREAMS', JOBS, '>')
        self.call('XGROUP', 'SETID', JOBS, 'judge-workers', '4000-0')
        self.call('XGROUP', 'SETID', JOBS, 'audit-reader', '4500-0')

        result = self.run_cli('--jobs-stream', JOBS, '--results-stream', 'missing-results')
        self.assertEqual(result['mode'], 'dry-run')
        self.assertEqual(self.redis('XLEN', JOBS), 5000)
        self.assertEqual(result['streams'][0]['safe_minid'], '1-0')
        self.assertEqual(result['streams'][1]['status'], 'skipped')

        self.run_cli('--jobs-stream', JOBS, '--results-stream', 'missing-results', '--apply',
                     '--limit', '500')
        self.assertEqual(self.redis('XPENDING', JOBS, 'judge-workers')[0], 1)
        self.assertEqual(self.redis('XRANGE', JOBS, '1-0', '1-0')[0][0], '1-0')
        # The slow second group has not received entries after its last-delivered ID.
        self.assertEqual(self.redis('XRANGE', JOBS, '4501-0', '4501-0')[0][0], '4501-0')

    def test_trim_releases_old_acknowledged_entries_and_leaves_other_streams(self):
        self.append_many(RESULTS, 12000, payload_size=4096)
        self.append_many('untouched:stream', 100)
        self.create_group(RESULTS, 'backend-results')
        self.call('XGROUP', 'SETID', RESULTS, 'backend-results', '11000-0')
        before_other = self.redis('XLEN', 'untouched:stream')
        memory_before = self.memory_used()

        first = self.run_cli('--jobs-stream', 'missing-jobs', '--results-stream', RESULTS,
                             '--apply', '--limit', '1000', '--max-seconds', '10')
        self.assertGreater(first['streams'][1]['trimmed'], 5000)
        self.assertLess(self.redis('XLEN', RESULTS), 7000)
        self.assertGreater(memory_before - self.memory_used(), 20 * 1024 * 1024)
        self.assertEqual(self.redis('XLEN', 'untouched:stream'), before_other)

    def memory_used(self):
        info = self.redis('INFO', 'memory')
        for line in info.splitlines():
            if line.startswith('used_memory:'):
                return int(line.split(':', 1)[1])
        self.fail('Redis INFO memory did not include used_memory')
        # A second run is safe and idempotent; concurrent retries are also safe.
        self.run_cli('--jobs-stream', 'missing-jobs', '--results-stream', RESULTS,
                     '--apply', '--limit', '1000', '--max-seconds', '10')
        commands = [
            ['python3', str(CLI), '--port', str(self.port), '--jobs-stream', 'missing-jobs',
             '--results-stream', RESULTS, '--apply', '--limit', '1000', '--max-seconds', '10'],
            ['python3', str(CLI), '--port', str(self.port), '--jobs-stream', 'missing-jobs',
             '--results-stream', RESULTS, '--apply', '--limit', '1000', '--max-seconds', '10'],
        ]
        procs = [subprocess.Popen(cmd, text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
                 for cmd in commands]
        for proc in procs:
            stdout, stderr = proc.communicate(timeout=20)
            self.assertEqual(proc.returncode, 0, stderr)
            json.loads(stdout)
        self.assertEqual(self.redis('XLEN', 'untouched:stream'), before_other)

    def test_missing_expected_group_is_skipped(self):
        self.append_many(JOBS, 10)
        self.create_group(JOBS, 'unexpected-group')
        result = self.run_cli('--jobs-stream', JOBS, '--results-stream', 'missing-results', '--apply')
        self.assertEqual(result['streams'][0]['status'], 'skipped')
        self.assertEqual(self.redis('XLEN', JOBS), 10)

    def test_trim_acknowledged_tail_to_zero_but_preserve_sole_pending_and_unread(self):
        acked = 'acked:stream'
        pending = 'pending:stream'
        unread = 'unread:stream'
        for key in (acked, pending, unread):
            self.append_many(key, 1)
            self.create_group(key, 'backend-results')
        # Deliver and acknowledge the only entry in the first stream.
        self.call('XREADGROUP', 'GROUP', 'backend-results', 'worker-a', 'COUNT', '1',
                  'STREAMS', acked, '>')
        self.call('XACK', acked, 'backend-results', '1-0')
        # Leave the only entry pending in the second stream. The third remains
        # unread because its group's last-delivered ID stays at 0-0.
        self.call('XREADGROUP', 'GROUP', 'backend-results', 'worker-a', 'COUNT', '1',
                  'STREAMS', pending, '>')

        result = self.run_cli('--jobs-stream', 'missing-jobs', '--results-stream', acked,
                              '--apply', '--limit', '10')
        self.assertEqual(result['streams'][1]['trimmed'], 1)
        self.assertEqual(self.redis('XLEN', acked), 0)

        for key in (pending, unread):
            result = self.run_cli('--jobs-stream', 'missing-jobs', '--results-stream', key,
                                  '--apply', '--limit', '10')
            self.assertEqual(result['streams'][1]['trimmed'], 0)
            self.assertEqual(self.redis('XLEN', key), 1)
        self.assertEqual(self.redis('XPENDING', pending, 'backend-results')[0], 1)
        self.assertTrue(self.redis('XREADGROUP', 'GROUP', 'backend-results', 'worker-b',
                                   'COUNT', '1', 'STREAMS', unread, '>'))

    def test_credential_file_and_minimal_maintenance_acl(self):
        self.append_many(JOBS, 10)
        self.append_many(RESULTS, 10)
        self.create_group(JOBS, 'judge-workers')
        self.create_group(RESULTS, 'backend-results')
        self.call('XGROUP', 'SETID', JOBS, 'judge-workers', '5-0')
        self.call('XGROUP', 'SETID', RESULTS, 'backend-results', '5-0')
        password = 'temporary-test-secret'
        self.call('ACL', 'SETUSER', 'hsoj-queue-maintenance', 'on', f'>{password}',
                  f'~{JOBS}', '~oj:judge:results', '+exists', '+xlen',
                  '+xinfo|groups', '+xpending', '+xtrim', '+eval', '+hello',
                  '+client|setinfo')
        credential = Path(self.temp.name) / 'redis-password'
        credential.write_text(password + '\n')
        for mode in ([], ['--apply', '--limit', '4']):
            proc = subprocess.run([
                'python3', str(CLI), '--port', str(self.port), '--user', 'hsoj-queue-maintenance',
                '--password-file', str(credential), *mode,
            ], text=True, capture_output=True, timeout=10)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertNotIn(password, proc.stdout + proc.stderr)
        self.assertEqual(self.redis('XLEN', JOBS), 10)


def shutil_which(name):
    from shutil import which
    return which(name)


if __name__ == '__main__':
    unittest.main()
