#!/usr/bin/env bash
# Keep the new accounts/releases and retain every queue entry and database row.
set -euo pipefail
umask 077
[[ $EUID == 0 && $# == 1 ]] || { echo 'usage: sudo bash rollback-host.sh PRIVATE_BACKUP' >&2; exit 2; }
task_backup=$(realpath -- "$1")
[[ $task_backup == /var/lib/hsoj-maintenance/* && -f $task_backup/redis.conf.before ]]
task_userctl() {
  runuser -u cyril -- env XDG_RUNTIME_DIR=/run/user/1000 DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus systemctl --user "$@"
}
task_phase=$(cat "$task_backup/phase")
if [[ $task_phase == rolled-back ]]; then echo 'Previous services already restored.'; exit 0; fi
# Before an installed deployment is rolled back, require an idle delivery window.
if [[ $task_phase == complete ]]; then
  REDISCLI_AUTH=$(python3 - /etc/hsoj/redis-admin.env <<'PY'
import json, pathlib, sys
print(json.loads(pathlib.Path(sys.argv[1]).read_text().strip().split('=',1)[1]))
PY
)
  export REDISCLI_AUTH
  python3 "$task_backup/check-queues.py" "$task_backup/bundle" hsoj-admin
fi
task_userctl stop hsoj-api.service
systemctl stop hsoj-judge.service 2>/dev/null || true
systemctl disable hsoj-judge.service 2>/dev/null || true
if [[ $task_phase == complete ]]; then
  if ! python3 "$task_backup/check-queues.py" "$task_backup/bundle" hsoj-admin; then
    task_userctl start hsoj-api.service
    systemctl start hsoj-judge.service
    echo 'A delivery arrived during the idle check; original hardened services resumed. Retry later.' >&2
    exit 1
  fi
  [[ $(redis-cli --user hsoj-admin --raw SAVE) == OK ]]
fi
if mountpoint -q /var/lib/isolate; then systemctl stop var-lib-isolate.mount; fi
if mountpoint -q /var/lib/hsoj-judge; then
  systemctl stop hsoj-judge-directories.service
  systemctl stop 'var-lib-hsoj\x2djudge.mount'
fi
task_changed_redis=no
[[ -e /etc/redis/hsoj.conf ]] && task_changed_redis=yes
install -m 600 "$task_backup/redis.conf.before" /etc/redis/redis.conf.hsoj-restore
chown --reference="$task_backup/redis.conf.before" /etc/redis/redis.conf.hsoj-restore
chmod --reference="$task_backup/redis.conf.before" /etc/redis/redis.conf.hsoj-restore
mv /etc/redis/redis.conf.hsoj-restore /etc/redis/redis.conf
task_archive="$task_backup/disabled-$(date -u +%Y%m%dT%H%M%S)"
install -d -m 700 "$task_archive"
for task_path in /etc/hsoj/judge.env /etc/hsoj/redis-admin.env /etc/redis/hsoj-users.acl /etc/redis/hsoj.conf /opt/hsoj-judge/current \
  /etc/systemd/system/hsoj-judge.service /etc/systemd/system/hsoj-judge-directories.service \
  '/etc/systemd/system/var-lib-hsoj\x2djudge.mount' /etc/systemd/system/var-lib-isolate.mount \
  /home/cyril/.config/hsoj/api-redis.env /home/cyril/.config/systemd/user/hsoj-api.service.d/70-redis.conf; do
  if [[ -e $task_path || -L $task_path ]]; then mv "$task_path" "$task_archive/$(basename -- "$task_path")"; fi
done
systemctl daemon-reload
if [[ $task_changed_redis == yes ]]; then systemctl restart redis-server.service; fi
unset REDISCLI_AUTH
task_userctl daemon-reload
task_userctl enable hsoj-judge-worker.service
task_userctl start hsoj-api.service hsoj-judge-worker.service
curl --fail --silent --show-error --retry 10 --retry-connrefused --retry-delay 1 http://127.0.0.1:8080/healthz >/dev/null
echo rolled-back >"$task_backup/phase"
printf '%s rolled_back\n' "$(date -u +%FT%TZ)" >>"$task_backup/operations.log"
echo "Previous services restored. New credentials and releases retained privately in $task_backup"
