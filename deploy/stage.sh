#!/usr/bin/env bash
# Copy a prepared bundle into root's private directory before adding admin secrets.
set -euo pipefail
umask 077
[[ $EUID == 0 && $# == 1 ]] || { echo 'usage: sudo bash stage.sh PRIVATE_BUNDLE' >&2; exit 2; }
task_source=$(realpath -- "$1")
task_scripts=$(cd -- "$(dirname -- "$0")" && pwd)
[[ $task_source == /home/cyril/.local/share/hsoj-maintenance/* && -d $task_source ]]
task_name=$(basename -- "$task_source")
[[ $task_name =~ ^[A-Za-z0-9._-]+$ ]]
task_stage=/var/lib/hsoj-maintenance/staging/"$task_name"
for task_parent in /var/lib/hsoj-maintenance /var/lib/hsoj-maintenance/staging; do
  [[ ! -L $task_parent ]] || { echo 'Private stage parent must not be a symbolic link.' >&2; exit 2; }
  install -d -o root -g root -m 700 "$task_parent"
done
exec {task_lock_fd}>"/var/lib/hsoj-maintenance/staging/.$task_name.lock"
flock -n "$task_lock_fd" || { echo 'This bundle is already being staged; wait for that run to finish.' >&2; exit 2; }
python3 "$task_scripts/stage-bundle.py" "$task_source" "$task_stage"
python3 "$task_scripts/load-minio-admin.py" "$task_stage" "$task_source"
"$task_stage/minio-account" provision "$task_stage/minio-account.json"
echo "Dedicated MinIO identity prepared. Reviewed bundle: $task_stage"
