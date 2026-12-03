#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"

require_root
validate_inputs
check_host
if [[ -f "${state_dir}/installed.json" ]] && apache_service_active; then
  apache_require_owned_installation
  APACHE_ALLOW_OWN_PORT=true apache_check_web_server_conflicts
else
  apache_check_web_server_conflicts
fi
check_component_prerequisites

existing_port="$(apache_runtime_port 2>/dev/null || true)"
if [[ -n "${existing_port}" ]]; then
  [[ "${ONEINSTACK_PARAMETER_PORT_EXPLICIT:-false}" == true ]] || apache_port="${existing_port}"
  apache_validate_vhost_port_change "${existing_port}" "${apache_port}"
fi

if [[ -f "${state_dir}/installed.json" && -x "${install_dir}/bin/httpd" ]]; then
  if (verify_installed) >/dev/null 2>&1; then
    emit_progress 100 already_installed "${component_name} ${software_version} is already installed"
    exit 0
  fi
fi

apache_install_failure() {
  local status=$?
  [[ "${status}" -ne 0 ]] || return 0
  trap - EXIT INT TERM
  if [[ -z "${ONEINSTACK_TASK_ID:-}" ]]; then
    apache_restore_snapshot
  fi
  [[ -z "${work_dir:-}" ]] || rm -rf -- "${work_dir}"
  exit "${status}"
}
trap apache_install_failure EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

apache_snapshot_existing
install -d -m 0750 -- "${state_dir}"

emit_progress 15 install_dependencies "Installing Apache build dependencies"
apache_install_dependencies
# Build tools are installed above, including from offline dependency packages.
require_command make
require_command getfacl
require_command setfacl
apache_check_runtime_paths
emit_progress 25 fetch_sources "Fetching verified Apache source artifacts"
apache_prepare_sources
apache_build_sources

# A runtime upgrade replaces binaries and libraries; preserve the owned Apache
# configuration before rendering managed fields so ports, limits and custom
# directives are read from the previous installation rather than new defaults.
if [[ -f "${rollback_dir}/installed.json" && -d "${rollback_dir}/install/conf" ]]; then
  [[ ! -L "${rollback_dir}/install/conf" ]] ||
    die "APACHE_CONFIG_MIGRATION_REQUIRED: the previous Apache config directory is a symlink; restore it as a managed directory before upgrading."
  cp -a -- "${rollback_dir}/install/conf/." "${install_dir}/conf/"
fi

max_request_workers=256
keepalive_timeout=5
emit_progress 72 configure_runtime "Preparing Apache and Panel virtual-host paths"
apache_prepare_runtime
apache_ensure_phpmyadmin_route
apache_write_service_unit

emit_progress 84 start_service "Enabling and starting Apache"
systemctl enable --now "${service_name}.service"
apache_wait_service
emit_progress 92 verify_installation "Verifying Apache; phpMyAdmin integration is optional"
apache_verify_runtime
apache_service_enabled || die "${service_name}.service is not enabled."

apache_persist_install_parameters
apache_write_state
if [[ -z "${ONEINSTACK_TASK_ID:-}" ]]; then
  apache_commit_snapshot
fi
trap - EXIT INT TERM
rm -rf -- "${work_dir:-}"
emit_progress 100 install_completed "${component_name} ${software_version} installed and enabled"
