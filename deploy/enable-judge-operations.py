#!/usr/bin/env python3
"""Grant the API and Worker their narrow Redis judge-operations permissions."""
import argparse
import json
import os
import subprocess
from pathlib import Path


ACLFILE = '/etc/redis/hsoj-users.acl'
API = 'hsoj-api'
JUDGE = 'hsoj-judge'
WORKERS = 'oj:judge:workers'
TERMINATED = 'oj:judge:terminated'


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--apply', action='store_true', help='add missing selectors and persist ACLs')
    args = parser.parse_args()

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
        (API, f'(~{WORKERS} +zrevrangebyscore)',
         [('ZREVRANGEBYSCORE', WORKERS, '+inf', '-inf')]),
        (API, f'(~{TERMINATED} +sadd)', [('SADD', TERMINATED, 'acl-probe')]),
        (JUDGE, f'(~{WORKERS} +zadd +zremrangebyscore +expire)', [
            ('ZADD', WORKERS, '1', 'acl-probe'),
            ('ZREMRANGEBYSCORE', WORKERS, '-inf', '0'),
            ('EXPIRE', WORKERS, '120'),
        ]),
        (JUDGE, f'(~{TERMINATED} +sismember)', [('SISMEMBER', TERMINATED, 'acl-probe')]),
    ]
    missing = []
    for user, selector, commands in grants:
        if not all(redis('ACL', 'DRYRUN', user, *command, check=False) == 'OK'
                   for command in commands):
            missing.append((user, selector))

    denied_checks = [
        (API, ('ZADD', WORKERS, '1', 'acl-probe')),
        (API, ('ZREMRANGEBYSCORE', WORKERS, '-inf', '+inf')),
        (API, ('SISMEMBER', TERMINATED, 'acl-probe')),
        (JUDGE, ('ZREVRANGEBYSCORE', WORKERS, '+inf', '-inf')),
        (JUDGE, ('SADD', TERMINATED, 'acl-probe')),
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
        print(f'Would verify role, namespace, XDEL, and FLUSH denials; ACL file: {ACLFILE}.')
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
