#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2154
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
validate_inputs
require_command systemctl
require_command jq
require_no_pending_transaction
[[ -f "${state_dir}/installed.json" ]] || die "DOCKER_OWNERSHIP_UNKNOWN: no managed installation; external runtime is untouched."
check_existing_installation
validate_task_id
# Reserve a task-owned control-plane recovery point before stopping services.
begin_install_transaction
uninstall_owned=true
finish_uninstall() {
  local status="$?"
  trap - EXIT
  if [[ "${status}" -ne 0 && "${uninstall_owned}" == true ]]; then
    if ! restore_existing; then printf 'ERROR: DOCKER_UNINSTALL_RECOVERY_FAILED: keep the owned recovery point and retry after correcting systemd.\n' >&2; fi
  fi
  exit "${status}"
}
trap finish_uninstall EXIT
snapshot_existing
stop_runtime_units || die "DOCKER_STOP_FAILED: managed files and data remain unchanged."
: >"${migration_dir}/mutations-started"
for unit in docker.service docker.socket containerd.service; do
  stop_and_disable_unit "${unit}" || die "DOCKER_DISABLE_FAILED: ${unit}."
done
remove_managed_links
rm -f -- /etc/systemd/system/containerd.service /etc/systemd/system/docker.service /etc/systemd/system/docker.socket
systemctl daemon-reload
# Preserve the current controlled unit/config identity for a later reinstall.
# Never reactivate previous/legacy binaries, services or vulnerable package snapshots.
if [[ -e "${state_dir}/preserved" ]]; then
  install -d -m 0700 "${state_dir}/history"
  mv -- "${state_dir}/preserved" "${state_dir}/history/preserved-$(date -u +%Y%m%dT%H%M%SZ)-${ONEINSTACK_TASK_ID}"
fi
install -d -m 0700 "${state_dir}/preserved"
cp -a "${migration_dir}/paths" "${state_dir}/preserved/paths"
cp -a "${state_dir}/installed.json" "${state_dir}/preserved/installed.json"
for unit in docker.service docker.socket containerd.service; do
  for flag in active enabled; do [[ ! -f "${migration_dir}/${unit}.${flag}" ]] || cp -a "${migration_dir}/${unit}.${flag}" "${state_dir}/preserved/"; done
done
[[ ! -f "${migration_dir}/running-containers" ]] || cp -a "${migration_dir}/running-containers" "${state_dir}/preserved/"
remove_state
commit_migration
uninstall_owned=false
emit_progress 100 uninstall_completed "Managed Docker activation removed; config/data/volumes/images and current unit metadata preserved; no old runtime was restored"
