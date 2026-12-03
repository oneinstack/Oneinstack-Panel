#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"

require_root
validate_inputs
check_host
apache_require_owned_installation
[[ -x "${install_dir}/bin/httpd" ]] || die "Managed Apache installation is missing."
apache_stop_target_processes
emit_progress 100 service_action_completed "${component_name} service stopped"
