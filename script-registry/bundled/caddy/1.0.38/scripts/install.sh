#!/usr/bin/env bash
set -Eeuo pipefail
# shellcheck source=common.sh
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"

require_root
validate_inputs
validate_caddy_security_installation
require_no_caddy_pending_transaction
detect_platform
require_commands
systemd_available || die_code CADDY_SYSTEMD_REQUIRED "Caddy requires a running systemd service manager."
precheck_runtime_conflicts
emit_progress 5 resolve_artifact "Resolving the pinned Caddy project security runtime"
artifact="$(resolve_artifact)"
rollback_install() {
  local code="$1"
  trap - EXIT INT TERM
  if [[ "${code}" -ne 0 && "${caddy_install_transaction_owned}" == true ]]; then
    warn "CADDY_INSTALL_ROLLBACK: restoring the original managed Caddy installation."
    restore_rollback_snapshot || warn "CADDY_ROLLBACK_FAILED: preserve the recovery point and restore the original task."
  fi
  rm -f -- "${managed_candidate:-}"
  cleanup_caddy_candidate
  exit "${code}"
}
trap 'rollback_install $?' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
prepare_caddy_candidate "${artifact}"
begin_install_transaction
emit_progress 18 snapshot "Creating the Caddy rollback snapshot"
prepare_rollback

stop_managed_caddy
port_listening && die_code CADDY_PORT_IN_USE "TCP port ${caddy_port} remains occupied after stopping the managed Caddy service."
emit_progress 30 prepare_directories "Preparing the Caddy account and managed directories"
prepare_directories
restore_preserved_caddy_configuration
emit_progress 45 install_binary "Installing the verified Caddy ${software_version} binary"
install_binary_from_artifact "${artifact}"
ensure_low_port_capability
emit_progress 58 write_config "Writing Caddy-owned configuration and Panel vhost import"
managed_candidate="$(mktemp "${config_dir}/.oneinstack-default.caddy.XXXXXX")"
render_managed_config "${managed_candidate}" "${caddy_port}" "${php_fpm_socket}" "${web_root}" "${log_dir}"
[[ ! -f "${managed_config}" ]] || cp --attributes-only --preserve=all -- "${managed_config}" "${managed_candidate}"
mv -f -- "${managed_candidate}" "${managed_config}"
managed_candidate=""
[[ -f "${caddyfile}" ]] || render_main_config "${caddyfile}"
emit_progress 70 validate_config "Validating Caddy configuration as caddy:caddy"
validate_caddy_config "${caddyfile}"
emit_progress 78 write_service "Installing oneinstack-caddy.service"
write_service_unit
if legacy_caddy_service_matches; then systemctl disable caddy.service >/dev/null 2>&1 || true; fi
emit_progress 86 start_service "Starting Caddy"
start_managed_caddy
emit_progress 92 verify_runtime "Verifying version, configuration, service, listener, and HTTP"
verify_runtime
persist_install_parameters
write_installed_state
report_phpmyadmin_integration
cleanup_caddy_candidate
trap - EXIT INT TERM
emit_progress 100 install_complete "Caddy ${software_version} installation completed from ${install_mode} source."
