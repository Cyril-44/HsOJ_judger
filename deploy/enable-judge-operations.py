#!/usr/bin/env python3
"""Grant the API and Worker their narrow Redis judge-operations permissions."""
import argparse
import json
import os
import re
import subprocess
from pathlib import Path


ACLFILE = '/etc/redis/hsoj-users.acl'
API = 'hsoj-api'
JUDGE = 'hsoj-judge'
QUEUE_MAINT = 'hsoj-queue-maintenance'
WORKERS = 'oj:judge:workers'
TERMINATED = 'oj:judge:terminated'
FROZEN = 'oj:judge:frozen-workers'


def leased_terminal_grant(jobs, idempotency):
    """Return the narrow selector and DRYRUN calls for leased publication."""
    selector = f'(~{jobs} ~{idempotency}:* +eval +evalsha)'
    keys = (idempotency + ':acl-probe', jobs)
    return {'selector': selector, 'commands': [
        ('EVAL', 'return 1', '2', *keys),
        ('EVALSHA', '0123456789abcdef0123456789abcdef01234567', '2', *keys),
    ]}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--apply', action='store_true', help='add missing selectors and persist ACLs')
    parser.add_argument('--jobs-stream', default='oj:judge:jobs',
                        help='exact selected jobs stream (default: oj:judge:jobs)')
    parser.add_argument('--result-idempotency-prefix',
                        default=os.environ.get('JUDGE_RESULT_IDEMPOTENCY_PREFIX',
                                               'oj:idempotency:judge-result'),
                        help='exact Worker result idempotency prefix')
    args = parser.parse_args()
    if not args.jobs_stream or len(args.jobs_stream) > 119 or any(
            not (c.isalnum() or c in ':_-') for c in args.jobs_stream):
        raise SystemExit('Jobs stream must be a literal ACL-safe key of at most 119 characters.')
    jobs = args.jobs_stream
    idempotency = args.result_idempotency_prefix
    if not re.fullmatch(r'[A-Za-z0-9:_-]{1,119}', idempotency):
        raise SystemExit('Result idempotency prefix must be a literal ACL-safe key prefix.')
    ready, payloads, sequence, admitted = (jobs + ':ready', jobs + ':payloads',
                                            jobs + ':sequence', jobs + ':admitted:*')
    terminal_grant = leased_terminal_grant(jobs, idempotency)

    if os.geteuid() != 0:
        raise SystemExit('Run with sudo; this maintenance command requires root.')
    try:
        fields = Path('/etc/hsoj/redis-admin.env').read_text().strip().split('=', 1)
    except OSError:
        raise SystemExit('Cannot read /etc/hsoj/redis-admin.env.')
    if len(fields) != 2 or fields[0] != 'REDISCLI_AUTH':
        raise SystemExit('Unexpected /etc/hsoj/redis-admin.env format.')
    try:
        password = json.loads(fields[1])
    except (ValueError, TypeError):
        raise SystemExit('Invalid Redis administrator credential.')
    if not isinstance(password, str) or not password:
        raise SystemExit('Invalid Redis administrator credential.')
    env = dict(os.environ, REDISCLI_AUTH=password)

    def redis(*argv, check=True):
        try:
            result = subprocess.run(
                ['redis-cli', '-e', '--user', 'hsoj-admin', '--raw', *argv],
                text=True, capture_output=True, env=env, timeout=5, check=False)
        except (OSError, subprocess.TimeoutExpired):
            raise SystemExit('Redis CLI preflight failed.')
        output = result.stdout.strip()
        if check and result.returncode != 0:
            raise SystemExit('Redis ACL operation failed; no credential was displayed.')
        return output if result.returncode == 0 else result.stderr.strip()

    aclfile = redis('CONFIG', 'GET', 'aclfile').splitlines()
    if len(aclfile) != 2 or aclfile[0].lower() != 'aclfile' or aclfile[1] != ACLFILE:
        raise SystemExit('Redis ACL file configuration is not the expected host path.')

    # Each selector is added only when its representative command is not
    # currently permitted. ACL DRYRUN checks permission without touching keys.
    grants = [
        (QUEUE_MAINT, f'(~{jobs} +eval +exists +xlen +xinfo|groups +xpending +xtrim)', [
            ('EXISTS', jobs), ('XLEN', jobs), ('XINFO', 'GROUPS', jobs),
            ('XPENDING', jobs, 'judge-workers'),
            ('XTRIM', jobs, 'MINID', '~', '0-0', 'LIMIT', '1'),
            ('EVAL', 'return 1', '1', jobs),
        ]),
        (API, f'(~{WORKERS} +zrevrangebyscore)',
         [('ZREVRANGEBYSCORE', WORKERS, '+inf', '-inf')]),
        (API, f'(~{TERMINATED} +sadd)', [('SADD', TERMINATED, 'acl-probe')]),
        (JUDGE, f'(~{WORKERS} +zadd +zremrangebyscore +expire)', [
            ('ZADD', WORKERS, '1', 'acl-probe'),
            ('ZREMRANGEBYSCORE', WORKERS, '-inf', '0'),
            ('EXPIRE', WORKERS, '120'),
        ]),
        (JUDGE, f'(~{TERMINATED} +sismember)', [('SISMEMBER', TERMINATED, 'acl-probe')]),
        (JUDGE, f'(~{jobs} +xadd +xgroup|create +xreadgroup +xpending +xclaim +xautoclaim +xack)', [
            ('XADD', jobs, '*', 'payload', '{}'),
            ('XREADGROUP', 'GROUP', 'acl-probe', 'acl-probe', 'COUNT', '1', 'STREAMS', jobs, '>'),
        ]),
        (API, f'(~{ready} ~{payloads} ~{sequence} ~{admitted} +eval +evalsha +exists +zrange +zscore +zadd +zrem +hget +hset +hdel +hsetnx +incr +set)', [
            ('ZRANGE', ready, '0', '0'), ('ZSCORE', ready, 'probe'),
            ('ZADD', ready, '1', 'probe'), ('ZREM', ready, 'probe'),
            ('HGET', payloads, 'probe'), ('HSET', payloads, 'probe', 'x'),
            ('HDEL', payloads, 'probe'), ('HSETNX', payloads, 'probe', 'x'),
            ('INCR', sequence), ('EXISTS', jobs + ':admitted:acl-probe'),
            ('SET', jobs + ':admitted:acl-probe', 'x', 'NX', 'EX', '60'),
            ('EVAL', 'return 1', '4', ready, payloads, sequence, jobs + ':admitted:acl-probe'),
        ]),
        (API, f'(~{FROZEN} +sadd +srem +sismember +smismember)', [
            ('SADD', FROZEN, 'acl-probe'), ('SREM', FROZEN, 'acl-probe'),
            ('SISMEMBER', FROZEN, 'acl-probe'),
            ('SMISMEMBER', FROZEN, 'acl-probe'),
        ]),
        (JUDGE, f'(~{jobs} ~{ready} ~{payloads} ~{FROZEN} +eval +evalsha +zrange +zrem +hget +hdel +xadd +xreadgroup +sismember)', [
            ('ZRANGE', ready, '0', '0'), ('ZREM', ready, 'probe'),
            ('HGET', payloads, 'probe'), ('HDEL', payloads, 'probe'),
            ('XADD', jobs, '*', 'payload', '{}'),
            ('SISMEMBER', FROZEN, 'acl-probe'),
            ('EVAL', 'return 1', '4', jobs, ready, payloads, FROZEN),
        ]),
        # Leased terminal publication declares both the result idempotency key
        # and selected jobs stream. Redis requires every declared key to match
        # one selector for EVAL/EVALSHA; script internals are granted above.
        (JUDGE, terminal_grant['selector'], terminal_grant['commands']),
        (JUDGE, f'(~{FROZEN} +sismember)', [('SISMEMBER', FROZEN, 'acl-probe')]),
    ]
    missing = []
    for user, selector, commands in grants:
        if not all(redis('ACL', 'DRYRUN', user, *command, check=False) == 'OK'
                   for command in commands):
            missing.append((user, selector))

    denied_checks = [
        (QUEUE_MAINT, ('XADD', jobs, '*', 'payload', '{}')),
        (QUEUE_MAINT, ('XDEL', jobs, '0-1')),
        (QUEUE_MAINT, ('XTRIM', jobs + ':other', 'MAXLEN', '0')),
        (API, ('ZADD', WORKERS, '1', 'acl-probe')),
        (API, ('ZREMRANGEBYSCORE', WORKERS, '-inf', '+inf')),
        (API, ('SISMEMBER', TERMINATED, 'acl-probe')),
        (JUDGE, ('ZREVRANGEBYSCORE', WORKERS, '+inf', '-inf')),
        (JUDGE, ('SADD', TERMINATED, 'acl-probe')),
        (API, ('ZADD', ready + ':other', '1', 'acl-probe')),
        (JUDGE, ('ZADD', ready, '1', 'acl-probe')),
        (API, ('HGET', payloads + ':other', 'probe')),
        (JUDGE, ('SADD', FROZEN, 'acl-probe')),
        (API, ('ZREVRANGEBYSCORE', 'other:judge:workers', '+inf', '-inf')),
        (JUDGE, ('ZADD', 'other:judge:workers', '1', 'acl-probe')),
        (API, ('XDEL', WORKERS, '0-1')),
        (JUDGE, ('XDEL', TERMINATED, '0-1')),
        (API, ('FLUSHDB',)),
        (JUDGE, ('FLUSHALL',)),
    ]

    for user, command in denied_checks:
        result = redis('ACL', 'DRYRUN', user, *command, check=False).lower()
        if 'no permissions' not in result:
            raise SystemExit(f'Expected denial preflight failed for {user} on {command[0]}; no changes made.')

    if not args.apply:
        if missing:
            print('Would add selectors:')
            for user, selector in missing:
                print(f'  {user} {selector}')
        else:
            print('All expected judge-operation permissions are already present.')
        print(f'Would verify ranked queue permissions for {jobs}, plus role, namespace, XDEL, and FLUSH denials; ACL file: {ACLFILE}.')
        print('No ACL changes made. Pass --apply to add missing selectors and run verification.')
        return

    for user, selector in missing:
        if redis('ACL', 'SETUSER', user, selector) != 'OK':
            raise SystemExit('Redis rejected an expected judge-operation selector.')

    for user, selector, commands in grants:
        for command in commands:
            if redis('ACL', 'DRYRUN', user, *command, check=False) != 'OK':
                raise SystemExit(f'Permission verification failed for {user} on {command[0]}.')
    if redis('ACL', 'SAVE') != 'OK':
        raise SystemExit('Redis ACL SAVE failed.')
    print(f'Judge operations ACL permissions verified and saved to {ACLFILE}.')


if __name__ == '__main__':
    main()
