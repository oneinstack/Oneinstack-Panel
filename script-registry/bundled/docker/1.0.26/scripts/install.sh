#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2154
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
validate_inputs
check_host
check_host_prerequisites
begin_install_transaction
finish_install() {
  local status="$?"
  trap - EXIT
  cleanup_artifact
  if [[ -n "${candidate_root}" && "${candidate_root}" == "${managed_root}/.candidate."* ]]; then rm -rf -- "${candidate_root}"; fi
  if [[ "${status}" -ne 0 && "${install_transaction_owned}" == true ]]; then
    if ! restore_existing; then printf 'ERROR: DOCKER_RECOVERY_FAILED: live runtime and the owned recovery point were preserved; restore the original task after diagnosing systemd.\n' >&2; fi
  fi
  exit "${status}"
}
trap finish_install EXIT
install_host_dependencies
check_systemd_and_networking
check_existing_installation
resolve_artifact
prepare_candidate
validate_daemon_configuration
snapshot_existing
stop_runtime_units || die "DOCKER_STOP_FAILED: no runtime files have been replaced."
: >"${migration_dir}/mutations-started"
install -d -m 0755 /usr/local/bin
install_versioned_binaries
getent group docker >/dev/null || groupadd --system docker
prepare_unit_files
systemctl daemon-reload
if [[ -z "${previous_bin_dir}" ]]; then
  systemctl enable containerd.service docker.socket docker.service
elif [[ "${previous_state_file}" == "${state_dir}/preserved/installed.json" ]]; then
  for unit in containerd.service docker.socket docker.service; do
    if [[ -f "${state_dir}/preserved/${unit}.enabled" ]]; then systemctl enable "${unit}"; else systemctl disable "${unit}"; fi
  done
fi
ensure_service_started containerd.service "containerd service"
ensure_service_started docker.socket "Docker socket"
ensure_service_started docker.service "Docker service"
verify_runtime
resume_recorded_containers "${migration_dir}"
if [[ "${previous_state_file}" == "${state_dir}/preserved/installed.json" ]]; then resume_recorded_containers "${state_dir}/preserved"; fi
write_state
# Keep the owned recovery point until the separate verify action succeeds.
install_transaction_owned=false
emit_progress 100 install_completed "Docker29.10.1 security SDK installed; verification will commit this task's recovery point"
