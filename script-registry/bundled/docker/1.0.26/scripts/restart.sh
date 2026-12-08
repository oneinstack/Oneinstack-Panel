#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2154
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
validate_inputs
require_no_pending_transaction
check_host
[[ -f "${state_dir}/installed.json" ]] || die "DOCKER_OWNERSHIP_UNKNOWN."
check_existing_installation
begin_install_transaction
owned=true
finish_restart() {
  local status="$?"; trap - EXIT
  if [[ "${status}" -ne 0 && "${owned}" == true ]]; then
    if ! restore_existing; then printf 'ERROR: DOCKER_RESTART_RECOVERY_FAILED: original task recovery point retained.\n' >&2; fi
  fi
  exit "${status}"
}
trap finish_restart EXIT
snapshot_existing
stop_runtime_units || die "DOCKER_STOP_FAILED."
systemctl start containerd.service docker.socket docker.service
verify_runtime
resume_recorded_containers "${migration_dir}"
commit_migration
owned=false
emit_progress 100 restart_completed "Managed Docker restarted and previously running containers resumed"
