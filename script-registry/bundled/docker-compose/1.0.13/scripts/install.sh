#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2154
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
validate_inputs
check_host
acquire_action_lock
check_engine
check_existing_installation
begin_install_transaction
finish_install() {
  local status="$?"
  trap - EXIT
  cleanup_artifact
  [[ -z "${candidate_root}" ]] || rm -rf -- "${candidate_root}"
  if [[ "${status}" != 0 && "${install_transaction_owned}" == true ]]; then
    restore_previous || printf 'ERROR: COMPOSE_RECOVERY_FAILED: owned point retained; retry the original task after diagnosing changes.\n' >&2
  fi
  exit "${status}"
}
trap finish_install EXIT
install_host_dependencies
resolve_artifact
prepare_candidate
snapshot_existing
: >"${migration_dir}/mutations-started"
atomic_plugin_link "${version_root}/docker-compose"
verify_runtime
write_state
install_transaction_owned=false
emit_progress 100 install_completed "Compose security SDK activated; separate verification commits the owned recovery point"
