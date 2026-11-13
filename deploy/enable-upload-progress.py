#!/usr/bin/env python3
"""Add the upload progress channel selector to the existing Redis API user."""
import json
import os
import subprocess
from pathlib import Path


def main():
    if os.geteuid() != 0:
        raise SystemExit('Run with sudo; this maintenance command requires root.')
    env_file = Path('/etc/hsoj/redis-admin.env')
    fields = env_file.read_text().strip().split('=', 1)
    if len(fields) != 2 or fields[0] != 'REDISCLI_AUTH':
        raise SystemExit('Unexpected /etc/hsoj/redis-admin.env format.')
    password = json.loads(fields[1])
    if not isinstance(password, str) or not password:
        raise SystemExit('Invalid Redis administrator credential.')
    env = dict(os.environ, REDISCLI_AUTH=password)

    def redis(*args):
        return subprocess.run(['redis-cli', '-e', '--user', 'hsoj-admin', '--raw', *args],
                              check=True, text=True, capture_output=True, env=env, timeout=5).stdout.strip()

    # Refuse to operate unless the running server is configured to persist ACLs
    # to the known host ACL file. Query CONFIG without disclosing its contents.
    aclfile = redis('CONFIG', 'GET', 'aclfile').splitlines()
    if len(aclfile) != 2 or aclfile[0].lower() != 'aclfile' or aclfile[1] != '/etc/redis/hsoj-users.acl':
        raise SystemExit('Redis ACL file configuration is not the expected host path.')
    selector = '(&hsoj:upload:* +publish +subscribe +unsubscribe)'
    checks = [('PUBLISH', 'hsoj:upload:probe', 'x'), ('SUBSCRIBE', 'hsoj:upload:probe'),
              ('UNSUBSCRIBE', 'hsoj:upload:probe')]
    if not all(redis('ACL', 'DRYRUN', 'hsoj-api', *command) == 'OK' for command in checks):
        if redis('ACL', 'SETUSER', 'hsoj-api', selector) != 'OK':
            raise SystemExit('Redis rejected the upload channel selector.')
    for command in checks:
        if redis('ACL', 'DRYRUN', 'hsoj-api', *command) != 'OK':
            raise SystemExit('Redis upload permission verification failed.')
    for command in [('PUBLISH', 'other:upload:probe', 'x'), ('PUBLISH', 'hsoj:other:upload:probe', 'x')]:
        denied = redis('ACL', 'DRYRUN', 'hsoj-api', *command)
        if 'no permissions to access' not in denied.lower():
            raise SystemExit('Redis did not report the expected channel permission denial.')
    if redis('ACL', 'DRYRUN', 'hsoj-judge', 'PUBLISH', 'hsoj:upload:probe', 'x') == 'OK':
        raise SystemExit('Worker unexpectedly has upload channel access.')
    if redis('ACL', 'SAVE') != 'OK':
        raise SystemExit('Redis ACL SAVE failed.')
    print('Upload progress channel permissions enabled and saved.')


if __name__ == '__main__':
    main()
