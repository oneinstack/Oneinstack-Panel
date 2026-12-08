#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2154
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
validate_inputs
check_host
acquire_action_lock
require_no_pending_transaction
require_command jq
[[ -f "${state_dir}/installed.json" ]] || die "COMPOSE_OWNERSHIP_UNKNOWN: refusing external plugin removal."
check_existing_installation
rm -f -- "${plugin_path}" "${state_dir}/installed.json"
# Never restore a previously vulnerable plugin or operate on Engine/containers/data.
emit_progress 100 uninstall_completed "Managed plugin removed; Engine, projects, containers and volumes preserved"
