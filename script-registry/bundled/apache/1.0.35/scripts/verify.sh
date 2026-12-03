#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"

require_root
validate_inputs
check_host
apache_require_owned_installation
[[ -x "${install_dir}/bin/httpd" && -f "${config_file}" ]] || die "Managed Apache installation is missing."
apache_verify_runtime
apache_service_enabled || die "${service_name}.service is not enabled."
apache_persist_install_parameters
apache_write_state
if [[ -f "${rollback_dir}/configure-only" ]]; then
  rm -rf -- "${rollback_dir}"
elif [[ -f "${rollback_dir}/started" || -f "${rollback_dir}/owned" ]]; then
  apache_commit_snapshot
fi
emit_progress 100 verify_completed "${component_name} verification completed"
