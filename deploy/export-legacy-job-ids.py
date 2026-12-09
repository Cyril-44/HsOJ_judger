#!/usr/bin/env python3
"""Read-only bounded inventory of unread and pending job stream identities.

No stream payloads are returned or written. The output contains IDs and PEL
consumer/delivery metadata only; Redis credentials are read from a root-only
environment file and are never included in command arguments or diagnostics.
"""
import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys


DEFAULT_CREDENTIAL = Path('/etc/hsoj/redis-admin.env')
MAX_LIMIT = 10000


def credential(path):
    try:
        line = path.read_text().strip()
        key, sep, value = line.partition('=')
        password = json.loads(value) if sep and key == 'REDISCLI_AUTH' else None
    except (OSError, ValueError, TypeError):
        raise SystemExit('Cannot read the configured Redis credential file.')
    if not isinstance(password, str) or not password:
        raise SystemExit('Invalid Redis credential file.')
    return password


def call(password, user, host, port, *args):
    env = dict(os.environ, REDISCLI_AUTH=password)
    try:
        result = subprocess.run(
            ['redis-cli', '-e', '--json', '--user', user, '-h', host, '-p', str(port), *args],
            capture_output=True, text=True, env=env, timeout=15, check=False)
    except (OSError, subprocess.TimeoutExpired):
        raise SystemExit('Redis read-only inventory command failed.')
    if result.returncode:
        raise SystemExit('Redis read-only inventory command failed; no credential was displayed.')
    try:
        return json.loads(result.stdout)
    except ValueError:
        raise SystemExit('Redis returned an unexpected inventory response.')


def pairs(value):
    if isinstance(value, dict):
        return value
    if isinstance(value, list) and all(isinstance(item, dict) for item in value):
        return value
    if isinstance(value, list) and len(value) % 2 == 0:
        return dict(zip(value[::2], value[1::2]))
    raise SystemExit('Redis returned an unexpected group inventory response.')


def rows(value):
    if value is None:
        return []
    if not isinstance(value, list):
        raise SystemExit('Redis returned an unexpected pending inventory response.')
    result = []
    for row in value:
        if isinstance(row, dict):
            result.append(row)
        elif isinstance(row, list) and len(row) >= 4:
            result.append(dict(zip(('id', 'consumer', 'idle_ms', 'deliveries'), row)))
        else:
            raise SystemExit('Redis returned an unexpected pending inventory row.')
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--stream', default='oj:judge:jobs', help='legacy jobs stream')
    parser.add_argument('--credential-file', type=Path, default=DEFAULT_CREDENTIAL)
    parser.add_argument('--user', default='hsoj-admin')
    parser.add_argument('--host', default='127.0.0.1')
    parser.add_argument('--port', type=int, default=6379)
    parser.add_argument('--max-per-group', type=int, default=1000,
                        help='maximum unread and pending IDs per group (1..10000)')
    args = parser.parse_args()
    if not re.fullmatch(r'[A-Za-z0-9:_-]{1,128}', args.stream):
        raise SystemExit('Stream name must be a literal ACL-safe key.')
    if not re.fullmatch(r'[A-Za-z0-9_-]{1,64}', args.user):
        raise SystemExit('Redis user name is invalid.')
    if not 1 <= args.max_per_group <= MAX_LIMIT:
        raise SystemExit(f'--max-per-group must be between 1 and {MAX_LIMIT}.')
    password = credential(args.credential_file)
    group_reply = call(password, args.user, args.host, args.port, 'XINFO', 'GROUPS', args.stream)
    if not group_reply:
        raise SystemExit('The legacy stream has no consumer groups; inventory stopped.')
    groups = [pairs(group) for group in group_reply]
    export = {'stream': args.stream, 'groups': []}
    for group in groups:
        name, last_id = group.get('name'), group.get('last-delivered-id')
        if not isinstance(name, str) or not isinstance(last_id, str):
            raise SystemExit('Redis returned incomplete consumer group metadata.')
        pending_summary = call(password, args.user, args.host, args.port,
                               'XPENDING', args.stream, name)
        if not isinstance(pending_summary, list) or not pending_summary:
            raise SystemExit('Redis returned an unexpected pending summary.')
        pending_count = int(pending_summary[0])
        if pending_count > args.max_per_group:
            raise SystemExit(f'Group {name!r} exceeds the bound; rerun with a reviewed larger --max-per-group.')
        pending = rows(call(password, args.user, args.host, args.port,
                            'XPENDING', args.stream, name,
                            '-', '+', str(args.max_per_group)))
        if len(pending) != pending_count:
            raise SystemExit(f'Pending inventory changed during read for group {name!r}; rerun while writers are stopped.')
        # Return only entry IDs from Redis; do not transport payload fields to this process.
        id_script = "local rows=redis.call('XRANGE',KEYS[1],'('..ARGV[1],'+','COUNT',ARGV[2]); local ids={}; for i=1,#rows do ids[i]=rows[i][1] end; return ids"
        unread = call(password, args.user, args.host, args.port,
                      'EVAL', id_script, '1', args.stream,
                      last_id, str(args.max_per_group + 1))
        if not isinstance(unread, list):
            raise SystemExit('Redis returned an unexpected unread ID inventory.')
        if len(unread) > args.max_per_group:
            raise SystemExit(f'Group {name!r} exceeds the unread bound; rerun with a reviewed larger --max-per-group.')
        ids = list(dict.fromkeys(unread + [item['id'] for item in pending]))
        jobs_script = "local out={}; for i=2,#ARGV do local rows=redis.call('XRANGE',KEYS[1],ARGV[i],ARGV[i]); if #rows~=1 then return redis.error_reply('missing stream entry') end; local fields=rows[1][2]; local payload=nil; for j=1,#fields,2 do if fields[j]=='payload' then payload=fields[j+1] end end; if not payload then return redis.error_reply('missing payload') end; local ok, job=pcall(cjson.decode,payload); if not ok or type(job)~='table' or type(job.job_id)~='string' then return redis.error_reply('invalid payload') end; table.insert(out,ARGV[i]); table.insert(out,job.job_id) end; return out"
        identity = call(password, args.user, args.host, args.port,
                         'EVAL', jobs_script, '1', args.stream,
                         str(len(ids)), *ids)
        if not isinstance(identity, list) or len(identity) != len(ids) * 2:
            raise SystemExit(f'Group {name!r} returned incomplete message identities.')
        job_ids = []
        for index in range(1, len(identity), 2):
            job_id = identity[index]
            if not isinstance(job_id, str) or not re.fullmatch(
                    r'[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-8][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}', job_id):
                raise SystemExit(f'Group {name!r} contains a missing or invalid job UUID.')
            job_ids.append(job_id)
        export['groups'].append({
            'name': name,
            'last_delivered_id': last_id,
            'unread_ids': unread,
            'pending': pending,
            'job_ids': list(dict.fromkeys(job_ids)),
        })
    json.dump(export, sys.stdout, indent=2)
    sys.stdout.write('\n')


if __name__ == '__main__':
    main()
