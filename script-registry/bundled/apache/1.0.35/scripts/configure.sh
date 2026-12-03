#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"

require_root
validate_inputs
check_host
apache_require_owned_installation
check_component_prerequisites
[[ -x "${install_dir}/bin/httpd" && -f "${config_file}" ]] || die "Managed Apache installation is missing."
APACHE_ALLOW_OWN_PORT=true apache_check_web_server_conflicts

max_request_workers="${ONEINSTACK_CONFIG_MAX_REQUEST_WORKERS:-$(apache_config_value MaxRequestWorkers 256)}"
keepalive_timeout="${ONEINSTACK_CONFIG_KEEPALIVE_TIMEOUT:-$(apache_config_value KeepAliveTimeout 5)}"
if [[ ! -f "${rollback_dir}/started" && ! -f "${rollback_dir}/owned" ]]; then
  apache_snapshot_configuration
fi
configure_failure() {
  local status=$?
  [[ "${status}" -ne 0 ]] || return 0
  trap - EXIT INT TERM
  if [[ -z "${ONEINSTACK_TASK_ID:-}" ]]; then
    if [[ -f "${rollback_dir}/configure-only" ]]; then
      apache_restore_configuration_snapshot && rm -rf -- "${rollback_dir}"
    else
      apache_restore_snapshot
    fi
  fi
  exit "${status}"
}
trap configure_failure EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
apache_prepare_runtime
systemctl enable --now "${service_name}.service"
apache_wait_service
apache_verify_runtime
apache_persist_install_parameters
apache_write_state
if [[ -z "${ONEINSTACK_TASK_ID:-}" ]]; then
  if [[ -f "${rollback_dir}/configure-only" ]]; then
    rm -rf -- "${rollback_dir}"
  else
    apache_commit_snapshot
  fi
fi
trap - EXIT INT TERM
emit_progress 100 configure_completed "${component_name} runtime configuration completed"
