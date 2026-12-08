#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2154
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
validate_inputs
check_host
check_host_prerequisites
require_no_pending_transaction
if [[ "${install_mode}" == offline ]]; then validate_offline_bundle; resolve_artifact; fi
if command -v jq >/dev/null 2>&1 || [[ ! -f "${state_dir}/installed.json" && ! -f "${state_dir}/preserved/installed.json" ]]; then
  check_existing_installation
else
  emit_progress 50 dependency.precheck.deferred "Managed runtime metadata will be rechecked after installing the declared jq prerequisite, before stopping any service"
fi
emit_progress 100 precheck_completed "Docker platform/capability and owned-installation precheck completed; no service or data changes"
