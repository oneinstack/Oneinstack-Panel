#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2154
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
validate_inputs
check_host
acquire_action_lock
validate_task_id
require_command jq
if [[ -e "${migration_dir}" || -L "${migration_dir}" ]]; then
  validate_recovery_owner "${migration_dir}"
  [[ -f "${migration_dir}/metadata-ready" && -f "${migration_dir}/new-state-sha256" ]] || die "COMPOSE_RECOVERY_INCOMPLETE: installation has not finished."
  [[ "$(artifact_checksum "${state_dir}/installed.json")" == "$(cat "${migration_dir}/new-state-sha256")" ]] || die "Managed state changed before verification."
elif [[ -e "${pending_file}" ]]; then die "COMPOSE_RECOVERY_INCOMPLETE: original task is still preparing."
else check_existing_installation; fi
verify_runtime
if [[ -d "${migration_dir}" ]]; then clear_owned_recovery; fi
emit_progress 100 verify_completed "Pinned Compose verified; task recovery point consumed"
