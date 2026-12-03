#!/usr/bin/env bash
set -Eeuo pipefail
# shellcheck source-path=SCRIPTDIR
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
transaction_started=false
on_exit() {
  local rc=$?
  trap - EXIT
  [[ "${rc}" -ne 0 ]] || return 0
  log_error "Adminer install/upgrade failed at line ${BASH_LINENO[0]:-unknown}; exit=${rc}."
  if [[ "${transaction_started}" == true ]]; then
    restore_transaction || log_error "Adminer transaction recovery failed; preserve the recovery records for manual inspection."
  fi
  exit "${rc}"
}
trap on_exit EXIT
require_root
load_saved_install_configuration
validate_common
validate_runtime_prerequisites
emit_progress 15 adminer.prerequisites.ready "Adminer package ${package_version}: managed PHP-FPM and ${web_component} prerequisites passed"
artifact="$(obtain_artifact)"
emit_progress 40 adminer.artifact.ready "Pinned Adminer artifact verified"
transaction_started=true
prepare_install_transaction
create_managed_installation "${artifact}"
ensure_php_fpm_route_access
reload_managed_php || die_code PHP_FPM_RELOAD_FAILED "Managed PHP-FPM could not reload the new Adminer code; transaction recovery is required."
emit_progress 70 adminer.route.ready "Transactional public route created"
verify_managed_installation
write_runtime_state
write_installed_state
cleanup_transaction
transaction_started=false
if [[ "${access_policy}" == public ]]; then
  log "SECURITY WARNING: Adminer is publicly reachable at ${public_path}; change the policy to local or allowlist for production."
fi
emit_progress 100 install_completed "Adminer 6.3.1 installed and HTTP verified"
