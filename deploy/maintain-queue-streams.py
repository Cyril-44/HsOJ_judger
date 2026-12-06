#!/usr/bin/env python3
"""Safely inspect or incrementally trim the configured HsOJ Redis streams."""
import argparse
import json
import math
import os
from pathlib import Path
import subprocess
import sys
import time

SCRIPT = Path(__file__).with_name('trim-acknowledged-stream.lua')
STREAMS = (
    ('jobs', 'oj:judge:jobs', 'judge-workers'),
    ('results', 'oj:judge:results', 'backend-results'),
)
MAX_TRIM_LIMIT = 10000
MAX_RUN_SECONDS = 60.0


def parser():
    result = argparse.ArgumentParser(description=__doc__)
    result.add_argument('--host', default='127.0.0.1')
    result.add_argument('--port', type=int, default=6379)
    result.add_argument('--user', default='hsoj-queue-maintenance')
    result.add_argument('--jobs-stream', default=STREAMS[0][1])
    result.add_argument('--results-stream', default=STREAMS[1][1])
    result.add_argument('--password-file', help='Read one Redis password line from this file')
    result.add_argument('--apply', action='store_true', help='Apply bounded MINID trims; default is dry run')
    result.add_argument('--limit', type=int, default=1000, help='Maximum entries examined per Redis trim call')
    result.add_argument('--max-seconds', type=float, default=5.0, help='Maximum apply time for the whole run')
    return result


def run_redis(args, env, *command):
    completed = subprocess.run(
        ['redis-cli', '--json', '-h', args.host, '-p', str(args.port), '--user', args.user,
         *command], check=True, capture_output=True, text=True, timeout=10, env=env,
    )
    try:
        return json.loads(completed.stdout)
    except json.JSONDecodeError as exc:
        raise ValueError(f'redis-cli returned non-JSON output: {completed.stdout[:180]!r}') from exc


def main(argv=None):
    args = parser().parse_args(argv)
    if (args.port < 1 or args.port > 65535 or args.limit < 1 or
            args.limit > MAX_TRIM_LIMIT or not math.isfinite(args.max_seconds) or
            args.max_seconds <= 0 or args.max_seconds > MAX_RUN_SECONDS):
        parser().error('port, limit (1–10000), and max-seconds (0–60) must be in range')
    env = os.environ.copy()
    if args.password_file:
        try:
            password = Path(args.password_file).read_text().rstrip('\r\n')
        except OSError as exc:
            raise SystemExit('Unable to read Redis password file') from exc
        if not password or '\n' in password or '\r' in password:
            raise SystemExit('Redis password file must contain one non-empty line')
        env['REDISCLI_AUTH'] = password
    started = time.monotonic()
    lua = SCRIPT.read_text()
    results = []
    for name, key, group in (
        ('jobs', args.jobs_stream, STREAMS[0][2]),
        ('results', args.results_stream, STREAMS[1][2]),
    ):
        try:
            exists = run_redis(args, env, 'EXISTS', key)
            if not exists:
                results.append({'stream': name, 'key': key, 'length': 0,
                                'status': 'skipped', 'reason': 'stream missing'})
                continue
            length = run_redis(args, env, 'XLEN', key)
            info = run_redis(args, env, 'XINFO', 'GROUPS', key)
        except (subprocess.SubprocessError, ValueError, OSError) as exc:
            detail = getattr(exc, 'stderr', '') or str(exc)
            secret = env.get('REDISCLI_AUTH', '')
            if secret:
                detail = detail.replace(secret, '[redacted]')
            detail = ' '.join(str(detail).split())[:240]
            raise SystemExit(f'Redis inspection failed; no trim was performed ({detail})')
        matching = [item for item in info if item.get('name') == group]
        group_metadata = [
            {'name': item.get('name'), 'pending': item.get('pending'),
             'lag': item.get('lag'), 'last_delivered_id': item.get('last-delivered-id')}
            for item in info
        ]
        if len(matching) != 1:
            results.append({'stream': name, 'key': key, 'length': length,
                            'groups': group_metadata,
                            'status': 'skipped', 'reason': 'stream or expected group missing'})
            continue

        total_trimmed = 0
        while True:
            apply = args.apply and time.monotonic() - started < args.max_seconds
            try:
                response = run_redis(args, env, 'EVAL', lua, '1', key, group,
                                     str(args.limit), '1' if apply else '0')
            except (subprocess.SubprocessError, ValueError, OSError) as exc:
                detail = getattr(exc, 'stderr', '') or str(exc)
                secret = env.get('REDISCLI_AUTH', '')
                if secret:
                    detail = detail.replace(secret, '[redacted]')
                detail = ' '.join(str(detail).split())[:240]
                raise SystemExit(f'Redis maintenance failed; rerun safely ({detail})')
            status, boundary, amount = response
            if args.apply and not apply and status == 'ready':
                status = 'time_limit'
            total_trimmed += int(amount)
            if not args.apply or status != 'trimmed' or int(amount) == 0:
                results.append({'stream': name, 'key': key, 'length_before': length,
                                'groups': group_metadata,
                                'expected_group': group, 'status': status,
                                'safe_minid': boundary, 'trimmed': total_trimmed})
                break
            if time.monotonic() - started >= args.max_seconds:
                results.append({'stream': name, 'key': key, 'length_before': length,
                                'groups': group_metadata,
                                'expected_group': group, 'status': 'time_limit',
                                'safe_minid': boundary, 'trimmed': total_trimmed})
                break
    print(json.dumps({'mode': 'apply' if args.apply else 'dry-run', 'streams': results},
                     sort_keys=True))
    return 0


if __name__ == '__main__':
    sys.exit(main())
