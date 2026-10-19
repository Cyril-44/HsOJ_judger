#!/usr/bin/env bash
# Install the reviewed bundle on this host. No database/bucket/stream deletion.
set -euo pipefail
umask 077
[[ $EUID == 0 && $# == 1 ]] || { echo 'usage: sudo bash apply-host.sh PRIVATE_BUNDLE' >&2; exit 2; }
task_bundle=$(realpath -- "$1")
task_scripts=$(cd -- "$(dirname -- "$0")" && pwd)
[[ $task_bundle == /var/lib/hsoj-maintenance/staging/* && -d $task_bundle ]] || exit 2
[[ $(stat -c %u "$task_bundle") == 0 && $(stat -c %a "$task_bundle") == 700 ]]
[[ $(id -u cyril) == 1000 ]] || { echo 'This plan is for the current cyril host.' >&2; exit 2; }
task_userctl() {
  runuser -u cyril -- env XDG_RUNTIME_DIR=/run/user/1000 DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus systemctl --user "$@"
}
# Check narrow host assumptions before changing anything.
[[ $(redis-cli --raw ACL USERS) == default ]]
[[ -z $(redis-cli --raw CONFIG GET aclfile | tail -n 1) ]]
[[ $(redis-cli --raw CONFIG GET appendonly | tail -n 1) == no ]]
[[ $(redis-cli --raw CONFIG GET dir | tail -n 1) == /var/lib/redis ]]
[[ $(redis-cli --raw CONFIG GET dbfilename | tail -n 1) == dump.rdb ]]
if grep -Eq '^[[:space:]]*(user|aclfile|include)[[:space:]]+[^#]' /etc/redis/redis.conf; then
  echo 'Existing Redis ACL/include configuration needs a separate deployment plan.' >&2; exit 2
fi
grep -Eq '^box_root[[:space:]]*=[[:space:]]*/var/lib/isolate[[:space:]]*$' /etc/isolate
if mountpoint -q /var/lib/hsoj-judge || mountpoint -q /var/lib/isolate; then
  echo 'A target filesystem is already mounted; do not replace an active mount.' >&2; exit 2
fi
[[ -u /usr/bin/isolate && $(stat -c %U /usr/bin/isolate) == root ]]
getent group isolate >/dev/null
for task_service in hsoj-api.service hsoj-judge-worker.service; do
  task_userctl is-active --quiet "$task_service"
  task_userctl is-enabled --quiet "$task_service"
done
for task_path in /etc/hsoj/judge.env /etc/hsoj/redis-admin.env /etc/redis/hsoj-users.acl /etc/redis/hsoj.conf /opt/hsoj-judge/current \
  /etc/systemd/system/hsoj-judge.service /etc/systemd/system/hsoj-judge-directories.service \
  '/etc/systemd/system/var-lib-hsoj\x2djudge.mount' /etc/systemd/system/var-lib-isolate.mount \
  /home/cyril/.config/hsoj/api-redis.env /home/cyril/.config/systemd/user/hsoj-api.service.d/70-redis.conf; do
  [[ ! -e $task_path && ! -L $task_path ]] || { echo 'Existing deployment detected; use its backup/rollback record.' >&2; exit 2; }
done
python3 "$task_scripts/check-queues.py" "$task_bundle"
python3 "$task_scripts/check-redis-scope.py" "$task_bundle"
"$task_bundle/minio-account" verify "$task_bundle/minio-account.json"
python3 - "$task_bundle" <<'PY'
import hashlib, json, pathlib, sys
root = pathlib.Path(sys.argv[1])
for name, expected in json.loads((root/'release-sha256.json').read_text()).items():
    if hashlib.sha256((root/'release'/name).read_bytes()).hexdigest() != expected:
        raise SystemExit('Release checksum mismatch')
PY
task_backup=/var/lib/hsoj-maintenance/"$(basename -- "$task_bundle")"
[[ ! -e $task_backup ]]
install -d -o root -g root -m 700 /var/lib/hsoj-maintenance "$task_backup"
cp -a /etc/redis/redis.conf "$task_backup/redis.conf.before"
cp -a "$task_bundle" "$task_backup/bundle"
install -o root -g root -m 700 "$task_scripts/rollback-host.sh" "$task_backup/rollback-host.sh"
install -o root -g root -m 700 "$task_scripts/check-queues.py" "$task_backup/check-queues.py"
echo prepared >"$task_backup/phase"
printf '%s prepared\n' "$(date -u +%FT%TZ)" >>"$task_backup/operations.log"
task_fail() {
  local task_status=$?
  trap - ERR
  echo "Cutover stopped; restoring previous services. Backup: $task_backup" >&2
  printf '%s cutover_failed\n' "$(date -u +%FT%TZ)" >>"$task_backup/operations.log"
  if ! bash "$task_backup/rollback-host.sh" "$task_backup"; then
    echo "Automatic restoration incomplete; run the recorded rollback command. Backup: $task_backup" >&2
  fi
  exit "$task_status"
}
trap task_fail ERR
echo stopping >"$task_backup/phase"
task_userctl stop hsoj-api.service
task_userctl stop hsoj-judge-worker.service
python3 "$task_scripts/check-queues.py" "$task_bundle"
if pgrep -x isolate >/dev/null; then
  echo 'An isolate process is still running; stop the cutover.' >&2; false
fi
[[ $(redis-cli --raw SAVE) == OK ]]
cp -a /var/lib/redis/dump.rdb "$task_backup/dump.rdb.before"
if ! getent passwd hsoj-judge >/dev/null; then
  useradd --system --user-group --no-create-home --home-dir /var/lib/hsoj-judge --shell /usr/sbin/nologin hsoj-judge
else
  [[ $(id -u hsoj-judge) != 0 && $(getent passwd hsoj-judge | cut -d: -f6) == /var/lib/hsoj-judge && $(getent passwd hsoj-judge | cut -d: -f7) == /usr/sbin/nologin ]]
fi
usermod -a -G isolate hsoj-judge
task_release=/opt/hsoj-judge/releases/"$(basename -- "$task_bundle")"
install -d -o root -g root -m 755 /opt/hsoj-judge /opt/hsoj-judge/releases "$task_release" \
  "$task_release/bin" "$task_release/configs" "$task_release/configs/languages" "$task_release/assets" "$task_release/assets/testlib"
install -o root -g root -m 755 "$task_bundle/release/bin/judge-worker" "$task_release/bin/judge-worker"
install -o root -g root -m 644 "$task_bundle/release/configs/languages/languages.json" "$task_release/configs/languages/languages.json"
install -o root -g root -m 644 "$task_bundle/release/assets/testlib/testlib.h" "$task_release/assets/testlib/testlib.h"
runuser -u hsoj-judge -- test -x "$task_release/bin/judge-worker"
runuser -u hsoj-judge -- test -r "$task_release/configs/languages/languages.json"
runuser -u hsoj-judge -- test -r "$task_release/assets/testlib/testlib.h"
ln -s "$task_release" /opt/hsoj-judge/current
install -d -o root -g root -m 700 /etc/hsoj
install -o root -g root -m 600 "$task_bundle/judge.env" /etc/hsoj/judge.env
install -o root -g root -m 600 "$task_bundle/redis-admin.env" /etc/hsoj/redis-admin.env
install -o redis -g redis -m 600 "$task_bundle/redis-users.acl" /etc/redis/hsoj-users.acl
for task_unit in hsoj-judge.service hsoj-judge-directories.service 'var-lib-hsoj\x2djudge.mount' var-lib-isolate.mount; do
  install -o root -g root -m 644 "$task_bundle/$task_unit" "/etc/systemd/system/$task_unit"
done
install -d -o root -g root -m 755 /var/lib/hsoj-judge
systemctl daemon-reload
systemd-analyze verify /etc/systemd/system/hsoj-judge.service '/etc/systemd/system/var-lib-hsoj\x2djudge.mount' /etc/systemd/system/var-lib-isolate.mount 2>"$task_backup/unit-verification.log"
if grep -Eqi 'ordering cycle|not executable|Failed to load' "$task_backup/unit-verification.log"; then
  echo 'Service unit verification failed; stop the cutover.' >&2; false
fi
systemctl start var-lib-isolate.mount
# An ordinary guest exit proves the dedicated identity can use the installed helper.
runuser -u hsoj-judge -- /usr/bin/isolate --cg --box-id=900 --init >/dev/null
runuser -u hsoj-judge -- /usr/bin/isolate --cg --box-id=900 --cg-mem=65536 --time=2 --wall-time=5 --run -- /usr/bin/true
runuser -u hsoj-judge -- /usr/bin/isolate --cg --box-id=900 --cleanup
cat > /etc/redis/hsoj.conf <<'EOF'
bind 127.0.0.1 -::1
protected-mode yes
aclfile /etc/redis/hsoj-users.acl
EOF
chmod 640 /etc/redis/hsoj.conf
chown root:redis /etc/redis/hsoj.conf
printf '\n# HsOJ deployment account rules\ninclude /etc/redis/hsoj.conf\n' >> /etc/redis/redis.conf
install -o cyril -g cyril -m 600 "$task_bundle/api-redis.env" /home/cyril/.config/hsoj/api-redis.env
install -d -o cyril -g cyril -m 700 /home/cyril/.config/systemd/user/hsoj-api.service.d
install -o cyril -g cyril -m 600 "$task_bundle/api-redis.conf" /home/cyril/.config/systemd/user/hsoj-api.service.d/70-redis.conf
echo redis >"$task_backup/phase"
systemctl restart redis-server.service
REDISCLI_AUTH=$(python3 - /etc/hsoj/redis-admin.env <<'PY'
import json, pathlib, sys
print(json.loads(pathlib.Path(sys.argv[1]).read_text().strip().split('=',1)[1]))
PY
)
export REDISCLI_AUTH
[[ $(redis-cli --user hsoj-admin --raw PING) == PONG ]]
python3 "$task_scripts/check-queues.py" "$task_bundle" hsoj-admin
task_userctl daemon-reload
task_userctl disable hsoj-judge-worker.service
task_userctl start hsoj-api.service
systemctl enable --now hsoj-judge.service
curl --fail --silent --show-error --retry 10 --retry-connrefused --retry-delay 1 http://127.0.0.1:8080/healthz >/dev/null
sleep 2
systemctl is-active --quiet hsoj-judge.service
task_userctl is-active --quiet hsoj-api.service
[[ $(systemctl show hsoj-judge.service -p User --value) == hsoj-judge ]]
unset REDISCLI_AUTH
echo complete >"$task_backup/phase"
printf '%s complete\n' "$(date -u +%FT%TZ)" >>"$task_backup/operations.log"
trap - ERR
echo "Host hardening active. Private rollback record: $task_backup"
